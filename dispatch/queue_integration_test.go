//go:build integration

package dispatch

import (
	"context"
	"crypto/rand"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/bot-loop/bot-runtime/internal/testenv"
)

// activityWait는 활동이 큐에 들어간 때부터 워커가 받을 때까지를 SDK가 재는 지표다. 태그 task_queue로 나뉜다.
const activityWait = "temporal_activity_schedule_to_start_latency"

// waits는 activityWait를 큐별로 모은다. 다른 지표는 버린다.
type waits struct {
	mu      sync.Mutex
	byQueue map[string][]time.Duration
}

func (w *waits) handler() client.MetricsHandler {
	return waitHandler{client.MetricsNopHandler, w, ""}
}

// take는 지금까지 모은 queue의 대기 시간을 꺼내고 비운다.
func (w *waits) take(queue string) []time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	got := w.byQueue[queue]
	delete(w.byQueue, queue)
	return got
}

type waitHandler struct {
	client.MetricsHandler
	waits *waits
	queue string
}

func (h waitHandler) WithTags(tags map[string]string) client.MetricsHandler {
	if queue, ok := tags["task_queue"]; ok {
		h.queue = queue
	}
	return h
}

func (h waitHandler) Timer(name string) client.MetricsTimer {
	if name != activityWait {
		return h.MetricsHandler.Timer(name)
	}
	return waitTimer(h)
}

type waitTimer waitHandler

func (t waitTimer) Record(d time.Duration) {
	t.waits.mu.Lock()
	defer t.waits.mu.Unlock()
	t.waits.byQueue[t.queue] = append(t.waits.byQueue[t.queue], d)
}

// temporalWithWaits는 새 네임스페이스에 연결해 큐 대기 시간을 모으는 클라이언트다.
func temporalWithWaits(t *testing.T) (client.Client, *waits) {
	t.Helper()
	server, namespace := testenv.Temporal(t), "queue-"+rand.Text()
	if _, err := server.WorkflowService().RegisterNamespace(t.Context(), &workflowservice.RegisterNamespaceRequest{
		Namespace:                        namespace,
		WorkflowExecutionRetentionPeriod: durationpb.New(24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	w := &waits{byQueue: map[string][]time.Duration{}}
	c, err := client.NewClientFromExistingWithContext(t.Context(), server, client.Options{Namespace: namespace, MetricsHandler: w.handler()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c, w
}

// startWorker는 queueDefinitions의 queue를 받는 워커를 띄운다. adjust가 있으면 설정을 고친 뒤 띄운다.
func startWorker(t *testing.T, c client.Client, queue, buildID string, activities map[string]any, adjust func(*worker.Options)) {
	t.Helper()
	o, err := WorkerOptions(queueDefinitions(), queue, buildID)
	if err != nil {
		t.Fatal(err)
	}
	if adjust != nil {
		adjust(&o)
	}
	w := worker.New(c, queue, o)
	if !o.DisableWorkflowWorker {
		w.RegisterWorkflow(parallel)
		w.RegisterWorkflow(twoSteps)
	}
	for name, f := range activities {
		w.RegisterActivityWithOptions(f, activity.RegisterOptions{Name: name})
	}
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Stop)
}

// deploy는 buildID를 새 실행이 갈 버전으로 정한다. 워커가 서버에 등록될 때까지 다시 시도한다.
func deploy(t *testing.T, c client.Client, queue, buildID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for {
		_, err := c.WorkerDeploymentClient().GetHandle(queue).SetCurrentVersion(ctx, client.WorkerDeploymentSetCurrentVersionOptions{BuildID: buildID})
		if err == nil {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%s의 %s를 현재 버전으로 정하지 못함: %v", queue, buildID, err)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func start(t *testing.T, c client.Client, id, queue string, fn any, args ...any) client.WorkflowRun {
	t.Helper()
	run, err := c.ExecuteWorkflow(t.Context(), client.StartWorkflowOptions{
		ID: id, TaskQueue: queue, WorkflowExecutionTimeout: time.Minute,
	}, fn, args...)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

// parallel은 활동 step을 한꺼번에 n개 시작하고 모두 기다린다.
func parallel(ctx workflow.Context, n int) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute})
	var steps []workflow.Future
	for range n {
		steps = append(steps, workflow.ExecuteActivity(ctx, "step"))
	}
	for _, s := range steps {
		if err := s.Get(ctx, nil); err != nil {
			return err
		}
	}
	return nil
}

// twoSteps는 활동 step을 신호 앞뒤로 한 번씩 실행하고 두 결과를 돌려준다.
func twoSteps(ctx workflow.Context) ([]string, error) {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute})
	got := make([]string, 2)
	if err := workflow.ExecuteActivity(ctx, "step").Get(ctx, &got[0]); err != nil {
		return nil, err
	}
	workflow.GetSignalChannel(ctx, "go").Receive(ctx, nil)
	err := workflow.ExecuteActivity(ctx, "step").Get(ctx, &got[1])
	return got, err
}

// core 큐를 상한까지 채우고 뒤에 작업을 쌓아 둔 동안 domain-docs-team 큐의 대기 시간을 잰다.
func TestQueueLoadStaysInQueue(t *testing.T) {
	const busy, quiet, load = "core", "domain-docs-team", 40
	c, waits := temporalWithWaits(t)

	var running, most, finished atomic.Int64
	full, release := make(chan struct{}, load), make(chan struct{})
	startWorker(t, c, busy, "v1", map[string]any{"step": func(ctx context.Context) error {
		n := running.Add(1)
		defer running.Add(-1)
		for old := most.Load(); n > old && !most.CompareAndSwap(old, n); old = most.Load() {
		}
		full <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
		finished.Add(1)
		return nil
	}}, nil)
	startWorker(t, c, quiet, "v1", map[string]any{"step": func(context.Context) error { return nil }}, nil)
	deploy(t, c, busy, "v1")
	deploy(t, c, quiet, "v1")

	// 한 건씩 실행해 자기 큐의 다른 활동을 기다린 시간이 섞이지 않게 한다.
	quietWait := func(name string) time.Duration {
		t.Helper()
		const runs = 20
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		for i := range runs {
			if err := start(t, c, fmt.Sprintf("%s-%d", name, i), quiet, parallel, 1).Get(ctx, nil); err != nil {
				t.Fatalf("%s: %s 큐의 실행이 끝나지 않음: %v", name, quiet, err)
			}
		}
		got := waits.take(quiet)
		if len(got) != runs {
			t.Fatalf("%s: %s를 %d번 기록함, 기대값 %d", name, activityWait, len(got), runs)
		}
		slices.Sort(got)
		t.Logf("%s: %s 큐 대기 중앙값 %v, 최댓값 %v", name, quiet, got[runs/2], got[runs-1])
		return got[runs/2]
	}

	before := quietWait("before")
	loaded := time.Now()
	run := start(t, c, "load", busy, parallel, load)
	for range 2 { // core의 상한
		select {
		case <-full:
		case <-time.After(30 * time.Second):
			t.Fatal("core 큐가 상한까지 차지 않음")
		}
	}
	during := quietWait("during")
	if n := finished.Load(); n != 0 {
		t.Fatalf("재는 동안 부하 %d건이 끝남", n)
	}
	held := time.Since(loaded)
	close(release)
	if err := run.Get(t.Context(), nil); err != nil {
		t.Fatal(err)
	}

	if limit := before + 100*time.Millisecond; during > limit {
		t.Errorf("부하 중 %s 큐 대기 %v, 부하 전 %v", quiet, during, before)
	}
	if n := most.Load(); n != 2 {
		t.Errorf("core 큐의 동시 활동 %d, 기대값 2", n)
	}
	// 같은 지표가 막힌 큐의 대기는 드러낸다.
	got := waits.take(busy)
	if len(got) != load {
		t.Fatalf("core 큐: %s를 %d번 기록함, 기대값 %d", activityWait, len(got), load)
	}
	if longest := slices.Max(got); longest < held/2 {
		t.Errorf("core 큐 대기 최댓값 %v, 막아 둔 시간 %v", longest, held)
	}
}

// 새 버전을 배포해도 이미 시작한 실행은 시작한 버전의 워커가 끝낸다.
func TestQueueDeploymentKeepsRunningVersion(t *testing.T) {
	const queue = "core"
	c, _ := temporalWithWaits(t)
	version := func(id string) map[string]any {
		return map[string]any{"step": func(context.Context) (string, error) { return id, nil }}
	}
	check := func(run client.WorkflowRun, want string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		var got []string
		if err := c.SignalWorkflow(ctx, run.GetID(), run.GetRunID(), "go", nil); err != nil {
			t.Fatal(err)
		}
		if err := run.Get(ctx, &got); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, []string{want, want}) {
			t.Errorf("%s: 활동을 실행한 버전 %q, 기대값은 모두 %s", run.GetID(), got, want)
		}
	}

	startWorker(t, c, queue, "v1", version("v1"), nil)
	deploy(t, c, queue, "v1")
	old := start(t, c, "old", queue, twoSteps)
	awaitActivity(t, c, old)
	startWorker(t, c, queue, "v2", version("v2"), nil)
	deploy(t, c, queue, "v2")
	check(start(t, c, "new", queue, twoSteps), "v2") // 버전을 바꾼 것이 큐에 퍼진 뒤에 옛 실행을 이어 간다
	check(old, "v1")
}

// 샌드박스 호스트는 agent 큐의 활동만, 공용 워커는 같은 큐의 워크플로만 받을 수 있다.
func TestQueueSplitsWorkflowsAndActivities(t *testing.T) {
	const queue = "core"
	c, waits := temporalWithWaits(t)
	startWorker(t, c, queue, "v1", nil, func(o *worker.Options) { o.LocalActivityWorkerOnly = true })
	startWorker(t, c, queue, "v1", map[string]any{"step": func(context.Context) error { return nil }},
		func(o *worker.Options) { o.DisableWorkflowWorker = true })
	deploy(t, c, queue, "v1")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := start(t, c, "split", queue, parallel, 3).Get(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if n := len(waits.take(queue)); n != 3 {
		t.Errorf("활동 %d건, 기대값 3", n)
	}
}

// awaitActivity는 첫 활동이 끝날 때까지 기다린다.
func awaitActivity(t *testing.T, c client.Client, run client.WorkflowRun) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	events := c.GetWorkflowHistory(ctx, run.GetID(), run.GetRunID(), true, 0)
	for events.HasNext() {
		e, err := events.Next()
		if err != nil {
			t.Fatal(err)
		}
		if e.GetActivityTaskCompletedEventAttributes() != nil {
			return
		}
	}
	t.Fatal("첫 활동이 끝나기 전에 실행이 끝남")
}
