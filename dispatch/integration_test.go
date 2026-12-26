//go:build integration

package dispatch

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/bot-loop/bot-runtime/event"
	"github.com/bot-loop/bot-runtime/inbox"
	"github.com/bot-loop/bot-runtime/internal/testenv"
	"github.com/bot-loop/bot-runtime/task"
)

const (
	processEnv = "DISPATCH_TEST_PROCESS"
	queue      = "itest"
	patience   = 30 * time.Second
)

func itestQueue(string) (string, error) { return queue, nil }

// TestMain은 processEnv가 있으면 테스트 대신 디스패처 프로세스가 된다. 죽여도 되는 프로세스가 필요해서다.
func TestMain(m *testing.M) {
	if text := os.Getenv(processEnv); text != "" {
		var p process
		err := json.Unmarshal([]byte(text), &p)
		if err == nil {
			err = p.run(context.Background())
		}
		fmt.Fprintln(os.Stderr, "디스패처 프로세스가 끝남:", err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// process는 디스패처 프로세스 하나의 설정이다.
type process struct {
	DB, Address, Namespace string
	Bots, Settings         string
	Starts                 int // 이만큼 시작한 뒤 다음 호출에서 멈춘다. 음수면 멈추지 않는다
}

func (p process) run(ctx context.Context) error {
	defs, err := OpenDefinitions(p.Bots, p.Settings)
	if err != nil {
		return err
	}
	db, err := inbox.Open(ctx, p.DB)
	if err != nil {
		return err
	}
	defer db.Close()
	c, err := client.Dial(client.Options{HostPort: p.Address, Namespace: p.Namespace})
	if err != nil {
		return err
	}
	defer c.Close()
	stop := &stopping{store: db, starter: c, left: p.Starts}
	return (&Dispatcher{
		Index: defs.Index, Queue: itestQueue,
		Inbox: stop, Temporal: stop, Blocked: noBlocks, Log: slog.New(slog.NewTextHandler(os.Stderr, nil)),
	}).Run(ctx)
}

// stopping은 시작을 left번 넘긴 뒤 다음 시작이나 커서 옮기기에서 "멈춤"을 출력하고 돌아오지 않는다.
type stopping struct {
	store
	starter
	left int
}

func (s *stopping) step() {
	if s.left == 0 {
		fmt.Println("멈춤")
		select {}
	}
	s.left--
}

func (s *stopping) ExecuteWorkflow(ctx context.Context, o client.StartWorkflowOptions, workflow any, args ...any) (client.WorkflowRun, error) {
	s.step()
	return s.starter.ExecuteWorkflow(ctx, o, workflow, args...)
}

func (s *stopping) Advance(ctx context.Context, consumer string, page inbox.Page) error {
	s.step()
	return s.store.Advance(ctx, consumer, page)
}

// start는 이 테스트 실행 파일을 디스패처 프로세스로 띄운다.
func (p process) start(t *testing.T) (cmd *exec.Cmd, stdout io.Reader) {
	t.Helper()
	config, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), processEnv+"="+string(config))
	cmd.Stderr = t.Output()
	if stdout, err = cmd.StdoutPipe(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return cmd, stdout
}

// kill은 SIGKILL로 죽인다. 정리 코드가 돌지 않는다.
func kill(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	var exit *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exit) || exit.Exited() {
		t.Fatalf("죽이기 전에 스스로 끝남: %v", err)
	}
}

// server는 빈 DB와 네임스페이스, 정의 300개다.
type server struct {
	process
	inbox    *inbox.Store
	temporal client.Client
	blocked  func(context.Context, string) bool
}

func newServer(t *testing.T) server {
	t.Helper()
	defs := open300(t)
	s := server{process: process{
		DB: testenv.Postgres(t, "../migrations"), Address: os.Getenv("ITEST_TEMPORAL_ADDRESS"),
		Bots: defs.dir, Settings: defs.settings, Starts: -1,
	}, blocked: noBlocks}
	var err error
	if s.inbox, err = inbox.Open(t.Context(), s.DB); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.inbox.Close)

	// 다른 프로세스도 연결하므로 이름을 알아야 한다. 테스트마다 다른 DB 이름을 함께 쓴다.
	u, err := url.Parse(s.DB)
	if err != nil {
		t.Fatal(err)
	}
	s.Namespace = strings.TrimPrefix(u.Path, "/")
	_, err = testenv.Temporal(t).WorkflowService().RegisterNamespace(t.Context(), &workflowservice.RegisterNamespaceRequest{
		Namespace: s.Namespace, WorkflowExecutionRetentionPeriod: durationpb.New(24 * time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	if s.temporal, err = client.Dial(client.Options{HostPort: s.Address, Namespace: s.Namespace}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.temporal.Close)
	return s
}

func (s server) put(t *testing.T, key string, r event.Received) {
	t.Helper()
	r.DedupeKey = key
	if got, err := s.inbox.Put(t.Context(), r); err != nil || got != inbox.Stored {
		t.Fatalf("Put = %q, %v", got, err)
	}
}

func (s server) cursor(t *testing.T) int64 {
	t.Helper()
	last, err := s.inbox.Cursor(t.Context(), inbox.ConsumerDispatcher)
	if err != nil {
		t.Fatal(err)
	}
	return last
}

// end는 모두 처리했을 때의 커서다.
func (s server) end(t *testing.T) int64 {
	t.Helper()
	page, err := s.inbox.Read(t.Context(), 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	return page.Next
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(patience); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%v 안에 끝나지 않음: %s", patience, what)
		}
	}
}

// runs는 시작된 작업의 가장 최근 실행 id다. 다시 시작하면 값이 바뀐다.
func (s server) runs(t *testing.T, ids []string) map[string]string {
	t.Helper()
	runs := map[string]string{}
	for _, id := range ids {
		d, err := s.temporal.DescribeWorkflow(t.Context(), id, "")
		var missing *serviceerror.NotFound
		if errors.As(err, &missing) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		runs[id] = d.WorkflowExecution.RunID
	}
	return runs
}

// counter는 작업마다 실행된 수를 센다.
type counter struct {
	mu   sync.Mutex
	runs map[string]int
}

func (s server) work(t *testing.T) *counter {
	t.Helper()
	n := &counter{runs: map[string]int{}}
	w := worker.New(s.temporal, queue, worker.Options{})
	w.RegisterWorkflowWithOptions(func(ctx workflow.Context, v task.Task) error {
		if id := workflow.GetInfo(ctx).WorkflowExecution.ID; id != v.TaskID {
			return fmt.Errorf("워크플로 ID %s, 작업 %s", id, v.TaskID)
		}
		if !workflow.IsReplaying(ctx) {
			n.mu.Lock()
			defer n.mu.Unlock()
			n.runs[v.TaskID]++
		}
		return nil
	}, workflow.RegisterOptions{Name: WorkflowType})
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Stop)
	return n
}

func (s server) finish(t *testing.T, ids []string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	for _, id := range ids {
		if err := s.temporal.GetWorkflow(ctx, id, "").Get(ctx, nil); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
	}
}

func (n *counter) check(t *testing.T, ids []string) {
	t.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	want := map[string]int{}
	for _, id := range ids {
		want[id] = 1
	}
	if !maps.Equal(n.runs, want) {
		t.Errorf("작업별 실행 수 %v, 기대값 %v", n.runs, want)
	}
}

func TestRestart_StartsEachTaskOnce(t *testing.T) {
	ids := []string{
		"bot-001:slack:shared", "bot-002:slack:shared", "bot-003:slack:shared", "bot-004:slack:shared",
		"bot-001:slack:one",
	}
	for _, c := range []struct {
		name     string
		starts   int
		finished bool // 죽은 사이 이미 시작한 실행이 끝남
	}{
		{"봇 넷 중 둘에게 나누고 죽음, 실행 중", 2, false},
		{"봇 넷 중 둘에게 나누고 죽음, 실행이 끝남", 2, true},
		{"모두 시작하고 커서를 옮기기 전에 죽음, 실행 중", len(ids), false},
		{"모두 시작하고 커서를 옮기기 전에 죽음, 실행이 끝남", len(ids), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newServer(t)
			s.put(t, "shared", mention("C0SHARED", ""))
			s.put(t, "one", mention("C001", ""))

			first := s.process
			first.Starts = c.starts
			cmd, stdout := first.start(t)
			line, err := bufio.NewReader(stdout).ReadString('\n')
			if err != nil || line != "멈춤\n" {
				t.Fatalf("첫 프로세스의 출력 %q, %v", line, err)
			}
			kill(t, cmd)
			before := s.runs(t, ids)
			if started := slices.Sorted(maps.Keys(before)); !slices.Equal(started, slices.Sorted(slices.Values(ids[:c.starts]))) {
				t.Fatalf("죽기 전에 시작한 작업 %v", started)
			}
			if got := s.cursor(t); got != 0 {
				t.Fatalf("죽기 전 커서 %d, 기대값 0", got)
			}

			var n *counter
			if c.finished {
				n = s.work(t)
				s.finish(t, ids[:c.starts])
			}
			end := s.end(t)
			cmd, _ = s.start(t)
			waitFor(t, "되살린 프로세스가 커서를 옮김", func() bool { return s.cursor(t) == end })
			kill(t, cmd)
			after := s.runs(t, ids)
			for id, run := range before {
				if after[id] != run {
					t.Errorf("%s를 다시 시작함", id)
				}
			}
			if len(after) != len(ids) {
				t.Errorf("시작한 작업 %v, 기대값 %v", slices.Sorted(maps.Keys(after)), ids)
			}
			if n == nil {
				n = s.work(t)
			}
			s.finish(t, ids)
			n.check(t, ids)
		})
	}
}

// inProcess는 이 프로세스에서 디스패처를 띄우고 로그 파일 경로를 돌려준다.
func (s server) inProcess(t *testing.T, temporal client.Client) (logFile string) {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "log"))
	if err != nil {
		t.Fatal(err)
	}
	x := openDefinitions(t, s.Bots, s.Settings).Index()
	d := &Dispatcher{
		Index: func() *Index { return x }, Queue: itestQueue,
		Inbox: s.inbox, Temporal: temporal, Blocked: s.blocked, Log: slog.New(slog.NewTextHandler(f, nil)),
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := errors.Join(<-done, f.Close()); err != nil {
			t.Error(err)
		}
	})
	return f.Name()
}

func count(t *testing.T, file, text string) int {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), text)
}

func TestDispatcher_TwoProcessesShareCursor(t *testing.T) {
	s := newServer(t)
	var ids []string
	for i := range 3 * pageSize {
		key := fmt.Sprintf("k%02d", i)
		s.put(t, key, mention("C001", ""))
		ids = append(ids, "bot-001:slack:"+key)
	}
	n := s.work(t)
	first, second := s.inProcess(t, s.temporal), s.inProcess(t, s.temporal)
	end := s.end(t)
	waitFor(t, "커서가 끝까지 감", func() bool { return s.cursor(t) == end })
	s.finish(t, ids)
	n.check(t, ids)
	if got := count(t, first, "msg=started ") + count(t, second, "msg=started "); got != len(ids) {
		t.Errorf("시작한 수 %d, 기대값 %d", got, len(ids))
	}
	if got := count(t, first, "level=ERROR") + count(t, second, "level=ERROR"); got != 0 {
		t.Errorf("오류 로그 %d줄", got)
	}
}

func TestDispatcher_WaitsWhileTemporalIsDown(t *testing.T) {
	s := newServer(t)
	s.put(t, "waiting", mention("C001", ""))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	c, err := client.NewLazyClient(client.Options{HostPort: address, Namespace: s.Namespace})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	log := s.inProcess(t, c)
	waitFor(t, "두 번 실패함", func() bool { return count(t, log, "level=ERROR") == 2 })
	if got := s.cursor(t); got != 0 {
		t.Fatalf("Temporal이 없는데 커서를 %d로 옮김", got)
	}

	if listener, err = net.Listen("tcp", address); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	go forward(listener, s.Address)
	end := s.end(t)
	waitFor(t, "되살아난 뒤 커서를 옮김", func() bool { return s.cursor(t) == end })
	if got := s.runs(t, []string{"bot-001:slack:waiting"}); len(got) != 1 {
		t.Error("커서를 옮겼는데 시작한 실행이 없음")
	}
}

// forward는 listener로 온 연결을 address로 잇는다. listener를 닫으면 끝난다.
func forward(listener net.Listener, address string) {
	for {
		in, err := listener.Accept()
		if err != nil {
			return
		}
		out, err := net.Dial("tcp", address)
		if err != nil {
			_ = in.Close()
			continue
		}
		go func() { _, _ = io.Copy(out, in); _ = out.Close() }()
		go func() { _, _ = io.Copy(in, out); _ = in.Close() }()
	}
}
