//go:build integration

package workflow

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/bot-loop/bot-runtime/dispatch"
	"github.com/bot-loop/bot-runtime/internal/testenv"
	"github.com/bot-loop/bot-runtime/task"
)

// TestMain은 서버가 없으면 run.sh로 띄우고 이 테스트 바이너리를 그 안에서 다시 실행한다.
func TestMain(m *testing.M) {
	if os.Getenv("ITEST_TEMPORAL_ADDRESS") != "" {
		os.Exit(m.Run())
	}
	cmd := exec.Command("../internal/testenv/run.sh", os.Args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// 실제 서버에서 히스토리가 모두 1만 건을 넘을 때까지 신호와 업데이트를 섞어 보낸다.
// 넘기는 순간에 온 것까지 새 실행이 이어받아 모두 한 번씩 처리해야 한다. 각 실행의 히스토리는 재생도 된다.
func TestContinueAsNew_Server(t *testing.T) {
	const (
		id      = "conversation"
		want    = 1_600
		senders = 4
	)
	c := testenv.Temporal(t)
	var handled atomic.Int64
	run := func(ctx workflow.Context, tk task.Task, p progress) ([]int, error) {
		var signals Signals
		add := func(ctx workflow.Context, n int) error {
			ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: 10 * time.Second})
			if err := workflow.ExecuteActivity(ctx, "add", n).Get(ctx, nil); err != nil {
				return err
			}
			p.Seen = append(p.Seen, n)
			return nil
		}
		OnSignal(ctx, &signals, "add", func(ctx workflow.Context, n int) {
			if err := add(ctx, n); err != nil {
				workflow.GetLogger(ctx).Error("신호 처리 실패", "error", err)
			}
		})
		if err := workflow.SetUpdateHandler(ctx, "add", add); err != nil {
			return nil, err
		}
		for len(p.Seen) < want {
			if err := signals.Continue(ctx, tk, func() any { return p }); err != nil {
				return nil, err
			}
			if err := workflow.Await(ctx, func() bool { return len(p.Seen) == want || signals.Due(ctx) }); err != nil {
				return nil, err
			}
		}
		return p.Seen, workflow.Await(ctx, func() bool { return workflow.AllHandlersFinished(ctx) })
	}
	w := worker.New(c, "can", worker.Options{})
	w.RegisterWorkflowWithOptions(run, workflow.RegisterOptions{Name: dispatch.WorkflowType})
	w.RegisterActivityWithOptions(func(context.Context, int) error { handled.Add(1); return nil }, activity.RegisterOptions{Name: "add"})
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Stop)

	started, err := c.ExecuteWorkflow(t.Context(), client.StartWorkflowOptions{
		ID: id, TaskQueue: "can", WorkflowExecutionTimeout: 5 * time.Minute,
	}, dispatch.WorkflowType, sample(t))
	if err != nil {
		t.Fatal(err)
	}
	firstRun := started.GetRunID()

	// 한 묶음의 활동이 끝나면 곧바로 다음 묶음을 보낸다. 워크플로가 상태를 고치고 넘기는 때와 겹친다.
	for n := 0; n < want; n += senders {
		var sending sync.WaitGroup
		for i := range senders {
			sending.Go(func() {
				var err error
				if i == 0 {
					var h client.WorkflowUpdateHandle
					if h, err = c.UpdateWorkflow(t.Context(), client.UpdateWorkflowOptions{
						WorkflowID: id, UpdateName: "add", Args: []any{n}, WaitForStage: client.WorkflowUpdateStageCompleted,
					}); err == nil {
						err = h.Get(t.Context(), nil)
					}
				} else {
					err = c.SignalWorkflow(t.Context(), id, "", "add", n+i)
				}
				if err != nil {
					t.Errorf("%d번 보내기: %v", n+i, err)
				}
			})
		}
		sending.Wait()
		if t.Failed() {
			return
		}
		for deadline := time.Now().Add(time.Minute); handled.Load() < int64(n+senders); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("1분 동안 활동 %d번, 보낸 값 %d개", handled.Load(), n+senders)
			}
		}
	}

	var seen []int
	if err := c.GetWorkflow(t.Context(), id, "").Get(t.Context(), &seen); err != nil {
		t.Fatal(err)
	}
	slices.Sort(seen) // 업데이트와 신호 사이의 순서는 정해져 있지 않다
	if !slices.Equal(seen, upTo(want)) {
		t.Errorf("처리한 값 %d개, 기대값은 0부터 %d개가 한 번씩", len(seen), want)
	}

	replayer := worker.NewWorkflowReplayer()
	replayer.RegisterWorkflowWithOptions(run, workflow.RegisterOptions{Name: dispatch.WorkflowType})
	total, runs := 0, 0
	for runID := firstRun; runID != ""; runs++ {
		var h historypb.History
		events := c.GetWorkflowHistory(t.Context(), id, runID, false, enums.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
		for events.HasNext() {
			e, err := events.Next()
			if err != nil {
				t.Fatal(err)
			}
			h.Events = append(h.Events, e)
		}
		if err := replayer.ReplayWorkflowHistory(nil, &h); err != nil {
			t.Errorf("실행 %d의 재생: %v", runs+1, err)
		}
		t.Logf("실행 %d: 이벤트 %d건", runs+1, len(h.Events))
		total += len(h.Events)
		runID = h.Events[len(h.Events)-1].GetWorkflowExecutionContinuedAsNewEventAttributes().GetNewExecutionRunId()
	}
	if runs < 2 || total <= MaxEvents {
		t.Errorf("실행 %d번에 이벤트 %d건, 기대값은 2번 이상에 %d건 초과", runs, total, MaxEvents)
	}
}
