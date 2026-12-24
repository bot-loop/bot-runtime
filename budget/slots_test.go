package budget

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	failurepb "go.temporal.io/api/failure/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/encoding/protojson"
)

// slotCalls는 WithSlot이 부른 활동을 적는 가짜 DB다.
type slotCalls struct {
	grantAfter int // 자리를 주기 전에 거절할 횟수
	asked      []string
	released   []string
}

func (c *slotCalls) acquire(_ context.Context, botID, holder string) (bool, error) {
	if botID != "doc-answer" {
		return false, temporal.NewNonRetryableApplicationError("다른 봇", "test", nil)
	}
	c.asked = append(c.asked, holder)
	return len(c.asked) > c.grantAfter, nil
}

func (c *slotCalls) release(_ context.Context, holder string) error {
	c.released = append(c.released, holder)
	return nil
}

func slotEnv(c *slotCalls) *testsuite.TestWorkflowEnvironment {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterActivityWithOptions(c.acquire, activity.RegisterOptions{Name: acquireSlot})
	env.RegisterActivityWithOptions(c.release, activity.RegisterOptions{Name: releaseSlot})
	return env
}

func TestWithSlot_WaitsOnTimer(t *testing.T) {
	calls := &slotCalls{grantAfter: 6}
	env := slotEnv(calls)
	var timers []time.Duration
	env.SetOnTimerScheduledListener(func(_ string, d time.Duration) { timers = append(timers, d) })
	var ran []string
	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		return WithSlot(ctx, "doc-answer", workflow.Now(ctx).Add(time.Hour), func(_ workflow.Context, holder string) error {
			if len(calls.released) > 0 {
				t.Error("실행 전에 반납함")
			}
			ran = append(ran, holder)
			return nil
		})
	})
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	s := time.Second
	if want := []time.Duration{s, 2 * s, 4 * s, 8 * s, 15 * s, 15 * s}; !slices.Equal(timers, want) {
		t.Errorf("타이머 %v, 기대값 %v", timers, want)
	}
	if len(ran) != 1 || !slices.Equal(calls.released, ran) || calls.asked[0] != ran[0] || calls.asked[6] != ran[0] {
		t.Errorf("실행 %v, 물음 %v, 반납 %v", ran, calls.asked, calls.released)
	}
}

func TestWithSlot_GivesUpAtStartBy(t *testing.T) {
	for name, limit := range map[string]time.Duration{"기다리다 지남": time.Minute, "이미 지남": 0} {
		t.Run(name, func(t *testing.T) {
			calls := &slotCalls{grantAfter: 1000}
			env := slotEnv(calls)
			start := env.Now()
			env.ExecuteWorkflow(func(ctx workflow.Context) error {
				return WithSlot(ctx, "doc-answer", workflow.Now(ctx).Add(limit), func(workflow.Context, string) error {
					t.Error("자리 없이 실행함")
					return nil
				})
			})
			var app *temporal.ApplicationError
			if err := env.GetWorkflowError(); !errors.As(err, &app) || app.Type() != SlotWaitTimeout {
				t.Errorf("오류 %v", err)
			}
			if waited := env.Now().Sub(start).Round(time.Second); waited != limit {
				t.Errorf("%s 기다림, 기대값 %s", waited, limit)
			}
			if len(calls.released) != 1 {
				t.Errorf("반납 %v. 대기를 지우지 않음", calls.released)
			}
		})
	}
}

func TestWithSlot_LostSlotWaitsAgain(t *testing.T) {
	calls := &slotCalls{}
	env := slotEnv(calls)
	env.RegisterActivityWithOptions(func(context.Context) error { return errSlotLost }, activity.RegisterOptions{Name: "lost"})
	var ran []string
	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		return WithSlot(ctx, "doc-answer", workflow.Now(ctx).Add(time.Hour), func(ctx workflow.Context, holder string) error {
			if ran = append(ran, holder); len(ran) > 1 {
				return nil
			}
			ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute})
			return workflow.ExecuteActivity(ctx, "lost").Get(ctx, nil) // 서버를 거치면 오류의 값이 아닌 종류만 남는다
		})
	})
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	if len(ran) != 2 || ran[0] == ran[1] || !slices.Equal(calls.asked, ran) || !slices.Equal(calls.released, ran) {
		t.Errorf("실행 %v, 물음 %v, 반납 %v. 새 자리로 한 번 더 실행해야 함", ran, calls.asked, calls.released)
	}
}

func TestWithSlot_ReleasesOnFailureAndCancel(t *testing.T) {
	failed := errors.New("실행 실패")
	for name, c := range map[string]struct {
		grantAfter int
		run        func(workflow.Context) error
		canceled   bool
	}{
		"실행 실패":   {0, func(workflow.Context) error { return failed }, false},
		"실행 중 취소": {0, func(ctx workflow.Context) error { return workflow.Sleep(ctx, time.Hour) }, true},
		"대기 중 취소": {1000, nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			calls := &slotCalls{grantAfter: c.grantAfter}
			env := slotEnv(calls)
			env.RegisterDelayedCallback(env.CancelWorkflow, 20*time.Second)
			runs := 0
			env.ExecuteWorkflow(func(ctx workflow.Context) error {
				return WithSlot(ctx, "doc-answer", workflow.Now(ctx).Add(2*time.Hour), func(ctx workflow.Context, _ string) error {
					runs++
					return c.run(ctx)
				})
			})
			err := env.GetWorkflowError()
			if err == nil || temporal.IsCanceledError(err) != c.canceled {
				t.Errorf("오류 %v", err)
			}
			if runs > 1 || len(calls.released) != 1 || calls.released[0] != calls.asked[0] {
				t.Errorf("실행 %d번, 물음 %v, 반납 %v", runs, calls.asked, calls.released)
			}
		})
	}
}

// 다른 언어 워커가 알린 자리 상실은 종류로 알아본다. 종류는 암호화되지 않아 키 없이 읽힌다.
func TestIsSlotLost_ExternalWorker(t *testing.T) {
	data, err := os.ReadFile("../testdata/external/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Failures []struct {
			Type    string          `json:"type"`
			Failure json.RawMessage `json:"failure"`
		} `json:"failures"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	converter := temporal.NewDefaultFailureConverter(temporal.DefaultFailureConverterOptions{})
	lost := 0
	for _, c := range v.Failures {
		f := new(failurepb.Failure)
		if err := protojson.Unmarshal(c.Failure, f); err != nil {
			t.Fatal(err)
		}
		got := isSlotLost(converter.FailureToError(f))
		if got != (c.Type == "slot_lost") {
			t.Errorf("%s: 자리 상실로 봄 %v", c.Type, got)
		}
		if got {
			lost++
		}
	}
	if lost != 1 {
		t.Errorf("자리 상실 벡터 %d건, 기대값 1", lost)
	}
}
