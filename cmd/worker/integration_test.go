//go:build integration

package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/bot-loop/bot-runtime/codec"
	"github.com/bot-loop/bot-runtime/dispatch"
	"github.com/bot-loop/bot-runtime/gateway"
	"github.com/bot-loop/bot-runtime/gateway/github"
	"github.com/bot-loop/bot-runtime/handler"
	"github.com/bot-loop/bot-runtime/inbox"
	"github.com/bot-loop/bot-runtime/internal/sdkmetrics/metricstest"
	"github.com/bot-loop/bot-runtime/internal/testenv"
	"github.com/bot-loop/bot-runtime/netout"
	"github.com/bot-loop/bot-runtime/task"
)

const (
	queue        = "domain-platform-team" // 예제 정의의 큐
	exampleBots  = "../../handler/example/bots"
	activityWait = "temporal_activity_schedule_to_start_latency_seconds_bucket"
	opened       = `{"action":"opened","sender":{"login":"outside-user","type":"User"},
"repository":{"full_name":"example-org/example-repo","owner":{"login":"example-org"}},
"pull_request":{"number":7,"changed_files":3,"additions":120,"deletions":4,"user":{"type":"User"}}}`
)

// route는 서명한 웹훅을 관문에 보내고, inbox에 남은 이벤트를 예제 정의로 나눈 작업을 돌려준다.
func route(t *testing.T) task.Task {
	t.Helper()
	store, err := inbox.Open(t.Context(), testenv.Postgres(t, "../../migrations"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	secret := []byte("hook-secret")
	hook, err := github.Webhook(secret, []string{"example-org/example-repo"})
	if err != nil {
		t.Fatal(err)
	}
	server, err := gateway.NewServer(store, slog.New(slog.DiscardHandler), hook)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhooks/github", strings.NewReader(opened))
	r.Header.Set("X-GitHub-Event", "pull_request")
	r.Header.Set("X-GitHub-Delivery", "d-1")
	r.Header.Set("X-Hub-Signature-256", gateway.Sign(secret, []byte(opened)))
	w := httptest.NewRecorder()
	server.Handler.ServeHTTP(w, r)
	if w.Code != http.StatusAccepted || w.Body.String() != "stored\n" {
		t.Fatalf("관문 응답 %d %q", w.Code, w.Body)
	}

	settings := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(settings, []byte(`{"values": {"pr_size_repositories": ["example-org/example-repo"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	defs, err := dispatch.OpenDefinitions(exampleBots, settings)
	if err != nil {
		t.Fatal(err)
	}
	page, err := store.Read(t.Context(), 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	result, err := defs.Index().Route(page)
	if err != nil || len(result.Tasks) != 1 {
		t.Fatalf("나눈 결과 %+v, %v", result, err)
	}
	return result.Tasks[0]
}

func callHandler(ctx workflow.Context, t task.Task) (out handler.Result, err error) {
	ctx = workflow.WithActivityOptions(ctx, handler.Options(t))
	err = workflow.ExecuteActivity(ctx, handler.ActivityName, t).Get(ctx, &out)
	return out, err
}

const build = "3f2a9c1" // 테스트 워커의 빌드 id

// startProcess는 새 네임스페이스에서 run으로 워커 프로세스를 돌리고, 그 버전을 큐의 현재 버전으로 정한다.
// 워커가 빌드 id로 폴링하지 않으면 여기서 실패한다. 같은 키로 연결한 클라이언트와 지표 주소를 돌려준다.
func startProcess(t *testing.T, settings map[string]string) (c client.Client, metrics string) {
	t.Helper()
	o, metrics := testenv.TemporalOptions(t), metricstest.FreeAddress(t)
	settings["TEMPORAL_ADDRESS"], settings["TEMPORAL_NAMESPACE"] = o.HostPort, o.Namespace
	settings["TEMPORAL_CODEC_KEYRING_FILE"] = keyringFile(t)
	settings[buildID], settings[metricsAddress] = build, metrics
	payloads, err := codec.Load(settings["TEMPORAL_CODEC_KEYRING_FILE"])
	if err != nil {
		t.Fatal(err)
	}
	c, err = payloads.Dial(t.Context(), os.Getenv, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)

	stop, done := make(chan any), make(chan error, 1)
	ctx := context.WithoutCancel(t.Context()) // 테스트가 끝난 뒤의 Cleanup에서 멈춘다
	go func() { done <- run(ctx, getenv(settings), stop) }()
	t.Cleanup(func() {
		close(stop)
		if err := <-done; err != nil {
			t.Errorf("워커 프로세스: %v", err)
		}
	})
	awaitVersion(t, c, settings["WORKER_TASK_QUEUE"])
	return c, metrics
}

// awaitVersion은 queue의 활동을 받는 워커가 배포 버전으로 폴링할 때까지 기다리고 그 버전을 현재 버전으로 정한다.
func awaitVersion(t *testing.T, c client.Client, queue string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var pollers []string
	for {
		d, err := c.DescribeTaskQueue(ctx, queue, enums.TASK_QUEUE_TYPE_ACTIVITY)
		if err != nil {
			t.Fatalf("%s 큐의 워커가 %s 버전으로 폴링하지 않음. 폴링한 워커 %q: %v", queue, build, pollers, err)
		}
		pollers = nil
		for _, p := range d.GetPollers() {
			o := p.GetDeploymentOptions()
			pollers = append(pollers, fmt.Sprintf("%s:%s:%s", o.GetDeploymentName(), o.GetBuildId(), o.GetWorkerVersioningMode()))
		}
		if slices.Contains(pollers, queue+":"+build+":Versioned") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	for {
		_, err := c.WorkerDeploymentClient().GetHandle(queue).SetCurrentVersion(ctx, client.WorkerDeploymentSetCurrentVersionOptions{BuildID: build})
		if err == nil {
			return
		}
		if ctx.Err() != nil {
			t.Fatalf("%s 큐의 현재 버전을 정하지 못함: %v", queue, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// start는 처리기 워커와, 같은 큐에서 활동만 부르는 워크플로를 띄운다.
func start(t *testing.T, job task.Task) (c client.Client, run client.WorkflowRun, metrics string) {
	t.Helper()
	c, metrics = startProcess(t, map[string]string{"WORKER_TASK_QUEUE": queue, "BOTS_DIR": exampleBots})
	workflows := worker.New(c, queue, worker.Options{LocalActivityWorkerOnly: true, DeploymentOptions: worker.DeploymentOptions{
		UseVersioning: true, Version: worker.WorkerDeploymentVersion{DeploymentName: queue, BuildID: build},
		DefaultVersioningBehavior: workflow.VersioningBehaviorPinned,
	}})
	workflows.RegisterWorkflow(callHandler)
	if err := workflows.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(workflows.Stop)
	run, err := c.ExecuteWorkflow(t.Context(), client.StartWorkflowOptions{
		ID: job.TaskID, TaskQueue: queue, WorkflowExecutionTimeout: time.Minute,
	}, callHandler, job)
	if err != nil {
		t.Fatal(err)
	}
	return c, run, metrics
}

// keyringFile은 워커가 뜨는 데 필요한 페이로드 암호화 키 파일을 만든다.
func keyringFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "keyring.json")
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	if err := os.WriteFile(path, []byte(`{"write":"a","keys":{"a":"`+key+`"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// 큐 이름만으로 워커가 정해지고, 고르지 않은 워커의 설정은 없어도 된다.
func TestRun_PicksWorkerByQueue(t *testing.T) {
	testenv.Temporal(t) // 서버 주소가 없으면 여기서 실패한다
	stop := make(chan any)
	close(stop)
	settings := map[string]string{
		"TEMPORAL_ADDRESS": os.Getenv("ITEST_TEMPORAL_ADDRESS"), "TEMPORAL_NAMESPACE": "default",
		"WORKER_TASK_QUEUE": queue, "BOTS_DIR": exampleBots, "TEMPORAL_CODEC_KEYRING_FILE": keyringFile(t),
		buildID: build, metricsAddress: "127.0.0.1:0",
	}
	if err := run(t.Context(), getenv(settings), stop); err != nil {
		t.Errorf("처리기 워커: %v", err)
	}
	settings["WORKER_TASK_QUEUE"] = "agent"
	settings[tracesEndpoint] = "http://127.0.0.1:1/v1/traces"
	if err := run(t.Context(), getenv(settings), stop); err == nil || !strings.Contains(err.Error(), "AGENT_LAUNCHER") {
		t.Errorf("에이전트 워커: 오류 %v, 기대값 AGENT_LAUNCHER", err)
	}
	settings["WORKER_TASK_QUEUE"] = "record"
	if err := run(t.Context(), getenv(settings), stop); err != nil {
		t.Errorf("기록 워커: %v", err)
	}
}

// 켜진 선언형 정의가 있는 큐는 모델 키, DB, 아웃바운드 허용 목록까지 있어야 뜬다.
func TestRun_DeclarativeQueue(t *testing.T) {
	testenv.Temporal(t)
	db, err := pgx.ParseConfig(testenv.Postgres(t, "../../migrations"))
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		"PGHOST": db.Host, "PGPORT": strconv.Itoa(int(db.Port)), "PGUSER": db.User, "PGDATABASE": db.Database,
		"PGSSLMODE": "disable", "EGRESS_ALLOW": "api.anthropic.com",
	} {
		t.Setenv(name, value)
	}
	dir := t.TempDir()
	key, password := filepath.Join(dir, "key"), filepath.Join(dir, "password")
	for path, value := range map[string]string{key: "test-key\n", password: db.Password + "\n"} {
		if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stop := make(chan any)
	close(stop)
	settings := map[string]string{
		"TEMPORAL_ADDRESS": os.Getenv("ITEST_TEMPORAL_ADDRESS"), "TEMPORAL_NAMESPACE": "default",
		"WORKER_TASK_QUEUE": queue, "BOTS_DIR": declarativeBots(t), modelKeyFile: key, databasePasswordFile: password,
		"TEMPORAL_CODEC_KEYRING_FILE": keyringFile(t), buildID: build, metricsAddress: "127.0.0.1:0",
	}
	if err := run(t.Context(), getenv(settings), stop); err != nil {
		t.Errorf("선언형 워커: %v", err)
	}
	t.Setenv("EGRESS_ALLOW", "slack.com")
	if err := run(t.Context(), getenv(settings), stop); !errors.Is(err, netout.ErrNotAllowed) {
		t.Errorf("허용 목록에 없는 모델 주소: 오류 %v", err)
	}
}

func TestExampleBot_FromGatewayEvent(t *testing.T) {
	job := route(t)
	_, run, metrics := start(t, job)
	var got handler.Result
	if err := run.Get(t.Context(), &got); err != nil {
		t.Fatal(err)
	}
	if want := "바뀐 파일 3개, 추가 120줄, 삭제 4줄"; got.Output.Body != want {
		t.Errorf("본문 %q, 기대값 %q", got.Output.Body, want)
	}
	if err := task.CheckOutput(job, got.Output); err != nil {
		t.Error(err)
	}
	if to := got.Output.Target; to == nil || to.Repository != "example-org/example-repo" || to.Number != 7 {
		t.Errorf("게시 대상 %+v", to)
	}
	metricstest.Await(t, metrics, activityWait, `task_queue="`+queue+`"`, `activity_type="handler_run"`) // SDK 설정이 .를 _로 바꾼다
}

type replaced func(context.Context) error

func (h replaced) Handle(ctx context.Context, _ task.Task) (task.Output, []handler.ProposedAction, error) {
	return task.Output{}, nil, h(ctx)
}

// replace는 예제 처리기를 테스트 동안 h로 바꾼다.
func replace(t *testing.T, h replaced) {
	original := handlers["pr-size"]
	handlers["pr-size"] = h
	t.Cleanup(func() { handlers["pr-size"] = original })
}

func TestPanic_FailsRunOnce(t *testing.T) {
	calls := make(chan struct{}, 10)
	replace(t, func(context.Context) error {
		calls <- struct{}{}
		panic("버그")
	})
	c, run, _ := start(t, route(t))
	err := run.Get(t.Context(), nil)
	var app *temporal.ApplicationError
	if !errors.As(err, &app) || app.Type() != handler.ErrTypePanic {
		t.Errorf("오류 %v, 기대값 %s", err, handler.ErrTypePanic)
	}
	if n := len(calls); n != 1 {
		t.Errorf("처리기를 %d번 부름", n)
	}
	// 서버의 이력에 실행 실패로 남는다.
	info, err := c.DescribeWorkflow(t.Context(), run.GetID(), run.GetRunID())
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Status; got != enums.WORKFLOW_EXECUTION_STATUS_FAILED {
		t.Errorf("실행 상태 %s", got)
	}
	failed := 0
	for events := c.GetWorkflowHistory(t.Context(), run.GetID(), run.GetRunID(), false, enums.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT); events.HasNext(); {
		e, err := events.Next()
		if err != nil {
			t.Fatal(err)
		}
		if a := e.GetActivityTaskFailedEventAttributes(); a.GetFailure().GetApplicationFailureInfo().GetType() == handler.ErrTypePanic {
			failed++
		}
	}
	if failed != 1 {
		t.Errorf("이력의 %s %d건", handler.ErrTypePanic, failed)
	}
}

// 취소는 heartbeat의 응답으로 오므로 10초쯤 걸린다.
func TestCancel_ReachesHandler(t *testing.T) {
	started := make(chan struct{})
	replace(t, func(ctx context.Context) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	})
	c, run, _ := start(t, route(t))
	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("처리기가 시작하지 않음")
	}
	if err := c.CancelWorkflow(t.Context(), run.GetID(), run.GetRunID()); err != nil {
		t.Fatal(err)
	}
	if err := run.Get(t.Context(), nil); !temporal.IsCanceledError(err) {
		t.Errorf("오류 %v, 기대값은 취소", err)
	}
}

// WORKER_MODE=workflow인 프로세스는 워크플로 작업만 빌드에 고정해 받는다.
func TestRun_WorkflowMode(t *testing.T) {
	db, err := pgx.ParseConfig(testenv.Postgres(t, "../../migrations"))
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		"PGHOST": db.Host, "PGPORT": strconv.Itoa(int(db.Port)), "PGUSER": db.User, "PGDATABASE": db.Database, "PGSSLMODE": "disable",
	} {
		t.Setenv(name, value)
	}
	o := testenv.TemporalOptions(t)
	settings := workflowEnv(t)
	settings["TEMPORAL_ADDRESS"], settings["TEMPORAL_NAMESPACE"] = o.HostPort, o.Namespace
	settings["WORKER_TASK_QUEUE"], settings["BOTS_DIR"], settings[buildID] = queue, exampleBots, build
	settings["TEMPORAL_CODEC_KEYRING_FILE"], settings[metricsAddress] = keyringFile(t), "127.0.0.1:0"
	settings[databasePasswordFile] = filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(settings[databasePasswordFile], []byte(db.Password+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := client.DialContext(t.Context(), o)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	stop, done := make(chan any), make(chan error, 1)
	ctx := context.WithoutCancel(t.Context())
	go func() { done <- run(ctx, getenv(settings), stop) }()
	defer func() {
		close(stop)
		if err := <-done; err != nil {
			t.Errorf("워크플로 워커: %v", err)
		}
	}()

	polling := func(kind enums.TaskQueueType) (pollers []string) {
		d, err := c.DescribeTaskQueue(t.Context(), queue, kind)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range d.GetPollers() {
			o := p.GetDeploymentOptions()
			pollers = append(pollers, fmt.Sprintf("%s:%s:%s", o.GetDeploymentName(), o.GetBuildId(), o.GetWorkerVersioningMode()))
		}
		return pollers
	}
	want := queue + ":" + build + ":Versioned"
	for end := time.Now().Add(30 * time.Second); !slices.Contains(polling(enums.TASK_QUEUE_TYPE_WORKFLOW), want); time.Sleep(100 * time.Millisecond) {
		select {
		case err := <-done:
			done <- err
			t.Fatalf("워크플로 워커가 끝남: %v", err)
		default:
		}
		if time.Now().After(end) {
			t.Fatalf("%s 큐의 워크플로를 %s로 받지 않음", queue, want)
		}
	}
	// 활동 폴러는 워크플로 폴러와 함께 시작하므로 잠시 더 본다
	time.Sleep(2 * time.Second)
	if pollers := polling(enums.TASK_QUEUE_TYPE_ACTIVITY); len(pollers) != 0 {
		t.Errorf("워크플로 워커가 활동을 받음: %q", pollers)
	}
}
