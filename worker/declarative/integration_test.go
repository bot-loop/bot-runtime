//go:build integration

package declarative

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/bot-loop/bot-runtime/budget"
	"github.com/bot-loop/bot-runtime/internal/testenv"
	"github.com/bot-loop/bot-runtime/model"
	"github.com/bot-loop/bot-runtime/task"
)

func runTask(ctx workflow.Context, t task.Task) (Result, error) { return Execute(ctx, t) }

// start는 실제 Postgres의 자리와 Temporal로 작업 하나를 시작한다.
func start(t *testing.T, m model.Client, toolProxy, dir string) (client.Client, client.WorkflowRun, *budget.Slots) {
	t.Helper()
	slots, err := budget.OpenSlots(t.Context(), testenv.Postgres(t, "../../migrations"), Limits(dir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(slots.Close)
	runner, err := New(Config{BotsDir: dir, Queue: queue, Models: map[string]model.Client{"anthropic": m}, ToolProxy: toolProxy, Slots: slots})
	if err != nil {
		t.Fatal(err)
	}
	c := testenv.Temporal(t)
	w := worker.New(c, queue, worker.Options{})
	w.RegisterWorkflow(runTask)
	slots.Register(w)
	runner.Register(w)
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Stop)
	j := job(t, dir)
	run, err := c.ExecuteWorkflow(t.Context(), client.StartWorkflowOptions{ID: j.TaskID, TaskQueue: queue, WorkflowExecutionTimeout: 2 * time.Minute}, runTask, j)
	if err != nil {
		t.Fatal(err)
	}
	return c, run, slots
}

func TestExecute_EventToOutputAndReplay(t *testing.T) {
	dir := bots(t)
	address, called := proxy(t, "본문: 10시")
	// 첫 호출의 과부하는 토큰을 쓰지 않아 활동이 다시 시도된다
	m := &script{replies: []func() (model.Response, error){
		breaks(model.Usage{}, &model.Error{Status: 529, Kind: "overloaded_error", Retryable: true}), calls("read_issue"), says("10시입니다."),
	}}
	c, run, slots := start(t, m, address, dir)
	var got Result
	if err := run.Get(t.Context(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Output.Body != "10시입니다." || got.Usage.ToolCalls != 1 || len(m.requests) != 3 || len(*called) != 1 {
		t.Errorf("결과 %+v, 모델 호출 %d번, 도구 호출 %d번", got, len(m.requests), len(*called))
	}
	if usage, err := slots.Usage(t.Context()); err != nil || len(usage) != 0 {
		t.Errorf("반납하지 않은 자리 %+v, %v", usage, err)
	}

	var h history.History
	for events := c.GetWorkflowHistory(t.Context(), run.GetID(), run.GetRunID(), false, enums.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT); events.HasNext(); {
		e, err := events.Next()
		if err != nil {
			t.Fatal(err)
		}
		h.Events = append(h.Events, e)
	}
	replayer := worker.NewWorkflowReplayer()
	replayer.RegisterWorkflow(runTask)
	if err := replayer.ReplayWorkflowHistory(nil, &h); err != nil {
		t.Errorf("재생: %v", err)
	}
	if len(m.requests) != 3 {
		t.Errorf("재생하며 모델을 다시 부름: 모두 %d번", len(m.requests))
	}
}

type broken struct{ calls atomic.Int32 }

func (b *broken) Generate(context.Context, model.Request) (model.Response, error) {
	b.calls.Add(1)
	panic("버그")
}

func TestExecute_PanicIsNotRetried(t *testing.T) {
	m := new(broken)
	_, run, _ := start(t, m, "", bots(t, "tools: [read_issue]", "tools: []"))
	if err := run.Get(t.Context(), nil); err == nil {
		t.Error("패닉한 실행이 성공함")
	}
	if n := m.calls.Load(); n != 1 {
		t.Errorf("모델을 %d번 부름", n)
	}
}
