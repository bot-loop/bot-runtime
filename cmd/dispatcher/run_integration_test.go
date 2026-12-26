//go:build integration

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/bot-loop/bot-runtime/budget"
	"github.com/bot-loop/bot-runtime/codec"
	"github.com/bot-loop/bot-runtime/dispatch"
	"github.com/bot-loop/bot-runtime/inbox"
	"github.com/bot-loop/bot-runtime/internal/sdkmetrics/metricstest"
	"github.com/bot-loop/bot-runtime/internal/testenv"
	"github.com/bot-loop/bot-runtime/schedule"
	"github.com/bot-loop/bot-runtime/task"
)

const (
	processEnv = "DISPATCHER_TEST_PROCESS"
	weekly     = "deploy-verify:schedule:weekly-report"
	patience   = 30 * time.Second
)

// TestMain은 processEnv가 있으면 테스트 대신 dispatcher 명령이 된다.
func TestMain(m *testing.M) {
	if os.Getenv(processEnv) != "" {
		main()
	}
	os.Exit(m.Run())
}

// process는 dispatcher run으로 띄운 프로세스다.
type process struct {
	*exec.Cmd
	stderr lockedBuffer
	exited chan struct{}
}

// startRun은 새 DB와 네임스페이스에 dispatcher run을 띄운다. env는 환경 변수를 덮어쓴다. c는 같은 키로 연결한 클라이언트다.
func startRun(t *testing.T, env ...string) (p *process, db, bots string, c client.Client) {
	t.Helper()
	db = testenv.Postgres(t, "../../migrations")
	o := testenv.TemporalOptions(t)
	bots, settings := files(t)
	keyring := filepath.Join(t.TempDir(), "keyring.json")
	write(t, keyring, keyringJSON)
	payloads, err := codec.Load(keyring)
	if err != nil {
		t.Fatal(err)
	}
	if c, err = payloads.Dial(t.Context(), os.Getenv, o); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)

	p = &process{Cmd: exec.Command(os.Args[0], "run", "-bots", bots, "-settings", settings), exited: make(chan struct{})}
	p.Env = append(os.Environ(), processEnv+"=1", "DATABASE_URL="+db,
		"TEMPORAL_ADDRESS="+o.HostPort, "TEMPORAL_NAMESPACE="+o.Namespace, "TEMPORAL_CODEC_KEYRING_FILE="+keyring,
		metricsAddress+"=127.0.0.1:0", // 테스트가 함께 돌아도 기본 포트가 겹치지 않게 한다
		// -race 바이너리는 끝나기 전에 1초를 잔다. 그대로 두면 종료 시각으로 활동을 기다렸는지 가릴 수 없다.
		"GORACE="+os.Getenv("GORACE")+" atexit_sleep_ms=0")
	p.Env = append(p.Env, env...)
	p.Stderr = &p.stderr
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = p.Wait(); close(p.exited) }() // 종료 코드는 ProcessState로 본다
	t.Cleanup(func() {
		_ = p.Process.Kill() // 이미 끝났으면 오류다
		<-p.exited
		if t.Failed() {
			t.Log(p.stderr.String())
		}
	})
	return p, db, bots, c
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(patience); !ok(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s 안에 끝나지 않음: %s", patience, what)
		}
	}
}

func (p *process) logged(t *testing.T, text string) {
	t.Helper()
	eventually(t, "로그 "+text, func() bool { return strings.Contains(p.stderr.String(), text) })
}

func (p *process) exit(t *testing.T, want int) {
	t.Helper()
	select {
	case <-p.exited:
	case <-time.After(patience):
		t.Fatalf("%s 안에 프로세스가 끝나지 않음", patience)
	}
	if got := p.ProcessState.ExitCode(); got != want {
		t.Errorf("종료 코드 %d, 기대값 %d", got, want)
	}
}

// taskWorkflow는 인자가 있으면 이벤트 실행이고 없으면 예약 실행이다. 받은 작업을 그대로 돌려준다.
func taskWorkflow(ctx workflow.Context, given *task.Task) (task.Task, error) {
	if given == nil {
		return schedule.Task(ctx)
	}
	return *given, nil
}

func TestRunCommand_StartsEventsAndSchedules(t *testing.T) {
	p, db, bots, c := startRun(t)
	store, err := inbox.Open(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	put := func(key string) {
		t.Helper()
		if got, err := store.Put(t.Context(), push(key, "example-org/deploy")); err != nil || got != inbox.Stored {
			t.Fatalf("Put = %q, %v", got, err)
		}
	}
	// 봇 워커는 정의에서 나온 큐만 받으므로 실행이 끝나면 큐 이름도 맞다.
	bot := worker.New(c, "core", worker.Options{})
	bot.RegisterWorkflowWithOptions(taskWorkflow, workflow.RegisterOptions{Name: dispatch.WorkflowType})
	if err := bot.Start(); err != nil {
		t.Fatal(err)
	}
	defer bot.Stop()

	put("first")
	p.logged(t, `"msg":"started","task_id":"deploy-verify:github:first"`)
	result := func(id, run string) (got task.Task, err error) {
		ctx, cancel := context.WithTimeout(t.Context(), patience)
		defer cancel()
		err = c.GetWorkflow(ctx, id, run).Get(ctx, &got)
		return got, err
	}
	got, err := result("deploy-verify:github:first", "")
	if err != nil {
		t.Fatal(err)
	}
	if got.TaskID != "deploy-verify:github:first" || got.BotID != "deploy-verify" {
		t.Errorf("이벤트 실행의 작업 %+v", got)
	}

	p.logged(t, `"created":["`+weekly+`"]`)
	handle := c.ScheduleClient().GetHandle(t.Context(), weekly)
	described, err := handle.Describe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if a := described.Schedule.Action.(*client.ScheduleWorkflowAction); a.Workflow != dispatch.WorkflowType || a.TaskQueue != "core" {
		t.Errorf("예약이 시작할 워크플로 %+v", a)
	}
	// trigger는 예약을 지금 실행하고, 끝난 결과를 기다린다. 이전 실행과 다른 것은 순서로 구분한다.
	runs := 0
	trigger := func() (task.Task, error) {
		t.Helper()
		if err := handle.Trigger(t.Context(), client.ScheduleTriggerOptions{}); err != nil {
			t.Fatal(err)
		}
		runs++
		var started *client.ScheduleWorkflowExecution
		eventually(t, "예약 실행", func() bool {
			d, err := handle.Describe(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if len(d.Info.RecentActions) < runs {
				return false
			}
			started = d.Info.RecentActions[runs-1].StartWorkflowResult
			return started != nil
		})
		return result(started.WorkflowID, started.FirstExecutionRunID)
	}
	if got, err := trigger(); err != nil || got.Trigger != task.TriggerSchedule || got.BotID != "deploy-verify" ||
		got.ReplyTo == nil || got.ReplyTo.Channel != "C0REPORT" {
		t.Errorf("예약 실행의 작업 %+v, %v", got, err)
	}

	if strings.Contains(p.stderr.String(), `"level":"ERROR"`) {
		t.Error("오류 로그가 있음")
	}

	// 다른 프로세스에서 건 차단이 이벤트와 예약 실행에 모두 걸린다.
	var out strings.Builder
	args := []string{"block", "-bot", "deploy-verify", "-scope", "start", "-by", "operator", "-reason", "점검", "-bots", bots}
	if code := run(t.Context(), args, db, &out); code != 0 {
		t.Fatalf("차단 종료 코드 %d\n%s", code, out.String())
	}
	put("second")
	p.logged(t, `"msg":"blocked","task_id":"deploy-verify:github:second"`)
	var failed *temporal.ApplicationError
	if _, err := trigger(); !errors.As(err, &failed) || failed.Type() != budget.Blocked {
		t.Errorf("차단한 봇의 예약 실행 오류 %v, 기대값 %s", err, budget.Blocked)
	}

	page, err := store.Read(t.Context(), 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "커서를 옮김", func() bool {
		cursor, err := store.Cursor(t.Context(), inbox.ConsumerDispatcher)
		if err != nil {
			t.Fatal(err)
		}
		return cursor == page.Next
	})
	if err := p.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	p.exit(t, 0)
}

// 예약 실행에 작업을 주는 워커가 오류로 끝나면 이벤트 처리만 남기지 않고 프로세스가 끝난다.
func TestRunCommand_ExitsWhenWorkerFails(t *testing.T) {
	p, _, _, _ := startRun(t, "TEMPORAL_NAMESPACE=missing")
	p.exit(t, 1)
	if !strings.Contains(p.stderr.String(), "dispatcher 큐의 워커") {
		t.Error("워커 때문에 끝난 것이 아님")
	}
}

// SDK 지표를 내고, 멈추라는 신호를 받아도 예약 실행의 작업을 만들던 활동은 끝내고 결과를 보낸다.
func TestRunCommand_MetricsAndStopWaitsForActivity(t *testing.T) {
	metrics := metricstest.FreeAddress(t)
	p, db, _, c := startRun(t, metricsAddress+"="+metrics)
	bot := worker.New(c, "core", worker.Options{})
	bot.RegisterWorkflowWithOptions(taskWorkflow, workflow.RegisterOptions{Name: dispatch.WorkflowType})
	if err := bot.Start(); err != nil {
		t.Fatal(err)
	}
	defer bot.Stop()
	p.logged(t, `"created":["`+weekly+`"]`)
	handle := c.ScheduleClient().GetHandle(t.Context(), weekly)
	trigger := func() {
		t.Helper()
		if err := handle.Trigger(t.Context(), client.ScheduleTriggerOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	trigger()
	metricstest.Await(t, metrics, "temporal_activity_schedule_to_start_latency_seconds_bucket", `task_queue="dispatcher"`)
	// 예약은 앞 실행이 도는 동안의 trigger를 버린다(SKIP). 첫 실행이 끝난 뒤에 다음을 부른다.
	eventually(t, "첫 예약 실행이 끝남", func() bool {
		d, err := handle.Describe(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return len(d.Info.RecentActions) == 1 && len(d.Info.RunningWorkflows) == 0
	})

	// 차단 목록을 잠그면 활동이 읽기 상한(2초)까지 끝나지 않는다.
	conn, err := pgx.Connect(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	lock, err := conn.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lock.Exec(t.Context(), "LOCK TABLE bot_block IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	trigger()
	eventually(t, "활동이 차단 목록을 기다림", func() bool {
		var waiting int
		if err := lock.QueryRow(t.Context(),
			"SELECT count(*) FROM pg_locks WHERE NOT granted AND relation = 'bot_block'::regclass").Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		return waiting > 0
	})
	if err := p.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select { // 활동은 차단 목록의 읽기 상한(2초)까지 걸린다
	case <-p.exited:
		t.Fatal("작업을 만들던 활동을 두고 끝남")
	case <-time.After(time.Second):
	}
	p.exit(t, 0)

	d, err := handle.Describe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Info.RecentActions) != 2 || d.Info.RecentActions[1].StartWorkflowResult == nil {
		t.Fatalf("예약 실행 %+v", d.Info.RecentActions)
	}
	started := d.Info.RecentActions[1].StartWorkflowResult
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var got task.Task
	if err := c.GetWorkflow(ctx, started.WorkflowID, started.FirstExecutionRunID).Get(ctx, &got); err != nil || got.BotID != "deploy-verify" {
		t.Errorf("멈추는 동안 끝냈어야 할 예약 실행: 작업 %+v, %v", got, err)
	}
}
