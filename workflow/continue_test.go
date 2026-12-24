package workflow

import (
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	"github.com/bot-loop/bot-runtime/dispatch"
	"github.com/bot-loop/bot-runtime/task"
)

const (
	handling = 2 * time.Second // 신호나 업데이트 하나를 처리하는 시간
	burst    = 4               // 한꺼번에 오는 신호 수
)

func encode(t *testing.T, v task.Task) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

type progress struct {
	Seen []int  `json:"seen,omitempty"`
	Pad  string `json:"pad,omitempty"`
}

func sample(t *testing.T) task.Task {
	t.Helper()
	data, err := os.ReadFile("../testdata/external/pull-request.task.json")
	if err != nil {
		t.Fatal(err)
	}
	var v task.Task
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// conversation은 신호와 업데이트로 받은 번호를 모으고 want개가 되면 끝난다.
func conversation(want int) func(workflow.Context, task.Task, progress) ([]int, error) {
	return func(ctx workflow.Context, t task.Task, p progress) ([]int, error) {
		var signals Signals
		add := func(ctx workflow.Context, n int) {
			if workflow.Sleep(ctx, handling) == nil {
				p.Seen = append(p.Seen, n)
			}
		}
		OnSignal(ctx, &signals, "add", add)
		if err := workflow.SetUpdateHandler(ctx, "add", func(ctx workflow.Context, n int) error {
			add(ctx, n)
			return ctx.Err()
		}); err != nil {
			return nil, err
		}
		for {
			if err := signals.Continue(ctx, t, func() any { return p }); err != nil {
				return nil, err
			}
			if err := workflow.Await(ctx, func() bool { return len(p.Seen) == want || signals.Due(ctx) }); err != nil {
				return nil, err
			}
			if len(p.Seen) == want {
				return p.Seen, nil
			}
		}
	}
}

func newEnv(run any) *testsuite.TestWorkflowEnvironment {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.SetTestTimeout(time.Minute)
	env.RegisterWorkflowWithOptions(run, workflow.RegisterOptions{Name: dispatch.WorkflowType})
	return env
}

// grow는 히스토리 길이를 다음에 보내는 신호와 같은 워크플로 태스크에서 보이게 한다.
// 콜백에서 바로 정하면 신호보다 먼저 도는 워크플로 태스크가 넘겨 버려 겹치는 경우를 볼 수 없다.
func grow(env *testsuite.TestWorkflowEnvironment, length int) {
	env.RegisterDelayedCallback(func() { env.SetCurrentHistoryLength(length) }, 0)
}

// continued는 새 실행의 인자다. 새 실행으로 넘기지 않았으면 테스트를 끝낸다.
func continued(t *testing.T, env *testsuite.TestWorkflowEnvironment) (next task.Task, p progress) {
	t.Helper()
	var can *workflow.ContinueAsNewError
	if err := env.GetWorkflowError(); !errors.As(err, &can) {
		t.Fatalf("워크플로 오류 %v, 기대값은 Continue-As-New", err)
	}
	if can.WorkflowType.Name != dispatch.WorkflowType {
		t.Errorf("새 실행의 종류 %q, 기대값 %q", can.WorkflowType.Name, dispatch.WorkflowType)
	}
	if err := converter.GetDefaultDataConverter().FromPayloads(can.Input, &next, &p); err != nil {
		t.Fatal(err)
	}
	return next, p
}

func result(t *testing.T, env *testsuite.TestWorkflowEnvironment) []int {
	t.Helper()
	var seen []int
	if err := env.GetWorkflowResult(&seen); err != nil {
		t.Fatal(err)
	}
	return seen
}

func upTo(n int) []int {
	all := make([]int, n)
	for i := range all {
		all[i] = i
	}
	return all
}

// 신호가 몰려와 처리하는 도중에 기준을 넘는 실행을 이어 붙인다. 순서까지 같아야 신호를 잃거나 두 번 처리하지 않은 것이다.
func TestContinueAsNew_KeepsStateAcrossTenThousandEvents(t *testing.T) {
	const (
		want            = 2_400
		eventsPerSignal = 9 // 신호, 타이머 시작과 끝, 워크플로 태스크 둘
	)
	first, state, sent, events, runs := sample(t), progress{}, 0, 0, 0
	for {
		runs++
		env := newEnv(conversation(want))
		length := 0
		for i := range (want - sent) / burst {
			env.RegisterDelayedCallback(func() {
				length += burst * eventsPerSignal
				grow(env, length)
				for j := range burst {
					if j < burst-1 {
						env.SignalWorkflowSkippingWorkflowTask("add", sent)
					} else {
						env.SignalWorkflow("add", sent)
					}
					sent++
				}
			}, time.Duration(i+1)*burst*2*handling)
		}
		env.ExecuteWorkflow(dispatch.WorkflowType, first, state)
		events += length
		if env.GetWorkflowError() == nil {
			state.Seen = result(t, env)
			break
		}
		if length < MaxEvents || length > MaxEvents+burst*eventsPerSignal {
			t.Fatalf("%d건에서 넘김, 기대값은 %d건을 넘은 직후", length, MaxEvents)
		}
		var next task.Task
		next, state = continued(t, env)
		if got, want := encode(t, next), encode(t, first); got != want {
			t.Fatalf("넘긴 작업 %s, 기대값 %s", got, want)
		}
		if len(state.Seen) != sent {
			t.Fatalf("실행 %d가 넘긴 신호 %d개, 받은 신호 %d개", runs, len(state.Seen), sent)
		}
	}
	if runs != 3 || events <= 2*MaxEvents {
		t.Errorf("실행 %d번에 이벤트 %d건, 기대값은 3번에 %d건 초과", runs, events, 2*MaxEvents)
	}
	if !slices.Equal(state.Seen, upTo(want)) {
		t.Errorf("처리한 신호 %d개의 순서나 값이 보낸 것과 다름", len(state.Seen))
	}
}

func TestContinueAsNew_Threshold(t *testing.T) {
	for name, tc := range map[string]struct {
		set  func(*testsuite.TestWorkflowEnvironment)
		want bool
	}{
		"기준 미만": {func(env *testsuite.TestWorkflowEnvironment) {
			env.SetCurrentHistoryLength(9_999)
			env.SetCurrentHistorySize(10<<20 - 1)
		}, false},
		"이벤트 1만 건": {func(env *testsuite.TestWorkflowEnvironment) { env.SetCurrentHistoryLength(10_000) }, true},
		"10MiB":    {func(env *testsuite.TestWorkflowEnvironment) { env.SetCurrentHistorySize(10 << 20) }, true},
		"서버의 제안":   {func(env *testsuite.TestWorkflowEnvironment) { env.SetContinueAsNewSuggested(true) }, true},
	} {
		t.Run(name, func(t *testing.T) {
			env := newEnv(conversation(1))
			env.RegisterDelayedCallback(func() {
				env.RegisterDelayedCallback(func() { tc.set(env) }, 0) // grow와 같은 이유
				env.SignalWorkflow("add", 0)
			}, time.Second)
			env.ExecuteWorkflow(dispatch.WorkflowType, sample(t), progress{})
			if got := workflow.IsContinueAsNewError(env.GetWorkflowError()); got != tc.want {
				t.Fatalf("넘김 %v, 기대값 %v. 오류 %v", got, tc.want, env.GetWorkflowError())
			}
			if !tc.want {
				return
			}
			if _, p := continued(t, env); !slices.Equal(p.Seen, upTo(1)) { // 기다리던 처리기에 막 넘어간 신호
				t.Errorf("넘긴 신호 %v, 기대값 %v", p.Seen, upTo(1))
			}
		})
	}
}

// 처리기가 활동을 기다리는 동안 다른 신호가 와도 모두 끝난 뒤에 넘긴다.
func TestContinueAsNew_WaitsForSignalHandlers(t *testing.T) {
	env := newEnv(conversation(9))
	env.RegisterDelayedCallback(func() { env.SignalWorkflow("add", 0) }, time.Second)
	env.RegisterDelayedCallback(func() { grow(env, MaxEvents); env.SignalWorkflow("add", 1) }, time.Second+handling/2)
	env.RegisterDelayedCallback(func() { env.SignalWorkflow("add", 2) }, time.Second+handling*3/2)
	env.ExecuteWorkflow(dispatch.WorkflowType, sample(t), progress{})
	if _, p := continued(t, env); !slices.Equal(p.Seen, upTo(3)) {
		t.Errorf("넘긴 신호 %v, 기대값 %v", p.Seen, upTo(3))
	}
}

func TestContinueAsNew_WaitsForUpdateHandlers(t *testing.T) {
	env := newEnv(conversation(9))
	completed := false
	env.RegisterDelayedCallback(func() {
		grow(env, MaxEvents)
		env.UpdateWorkflow("add", "u-1", &testsuite.TestUpdateCallback{
			OnReject:   func(err error) { t.Errorf("업데이트 거부: %v", err) },
			OnAccept:   func() {},
			OnComplete: func(_ any, err error) { completed = err == nil },
		}, 0)
	}, time.Second)
	env.ExecuteWorkflow(dispatch.WorkflowType, sample(t), progress{})
	if _, p := continued(t, env); !completed || !slices.Equal(p.Seen, upTo(1)) {
		t.Errorf("업데이트 완료 %v, 넘긴 값 %v. 기대값 true, %v", completed, p.Seen, upTo(1))
	}
}

// 받는 처리기가 없는 신호를 버리지도, 그 신호 때문에 멈추지도 않는다. 누가 읽어 가면 그때 넘긴다.
func TestContinueAsNew_StraySignal(t *testing.T) {
	for name, early := range map[string]bool{"기준에 닿기 전": true, "처리기를 기다리는 중": false} {
		t.Run(name, func(t *testing.T) {
			env := newEnv(conversation(2))
			stray := func() { env.SignalWorkflow("other", 7) }
			if early {
				env.RegisterDelayedCallback(stray, time.Millisecond)
			}
			env.RegisterDelayedCallback(func() { grow(env, MaxEvents); env.SignalWorkflow("add", 0) }, time.Second)
			if !early {
				env.RegisterDelayedCallback(stray, time.Second+handling/2)
			}
			env.RegisterDelayedCallback(func() { env.SignalWorkflow("add", 1) }, time.Minute)
			env.ExecuteWorkflow(dispatch.WorkflowType, sample(t), progress{})
			if err := env.GetWorkflowError(); err != nil {
				t.Fatalf("워크플로 오류 %v, 기대값은 이 실행에서 끝남", err)
			}
			if got := result(t, env); !slices.Equal(got, upTo(2)) {
				t.Errorf("처리한 신호 %v, 기대값 %v", got, upTo(2))
			}
		})
	}
	t.Run("읽은 뒤", func(t *testing.T) {
		env := newEnv(func(ctx workflow.Context, tk task.Task, p progress) error {
			workflow.Go(ctx, func(ctx workflow.Context) {
				if workflow.Sleep(ctx, time.Hour) == nil {
					var n int
					workflow.GetSignalChannel(ctx, "other").Receive(ctx, &n)
					p.Seen = append(p.Seen, n)
				}
			})
			_, err := conversation(9)(ctx, tk, p)
			return err
		})
		env.SetCurrentHistoryLength(MaxEvents)
		env.RegisterDelayedCallback(func() { env.SignalWorkflow("other", 7) }, 0)
		start := env.Now()
		env.ExecuteWorkflow(dispatch.WorkflowType, sample(t), progress{})
		continued(t, env)
		if waited := env.Now().Sub(start); waited < time.Hour {
			t.Errorf("신호를 읽기 전 %s에 넘김", waited)
		}
	})
}

// 취소 요청과 기준 도달이 겹치면 취소가 이긴다. 넘기면 새 실행은 취소되지 않은 채 돈다.
func TestContinueAsNew_CancelWins(t *testing.T) {
	for name, handlers := range map[string]bool{"처리 중인 신호 없음": false, "처리 중인 신호 있음": true} {
		t.Run(name, func(t *testing.T) {
			env := newEnv(func(ctx workflow.Context, tk task.Task, p progress) error {
				var signals Signals
				OnSignal(ctx, &signals, "add", func(ctx workflow.Context, _ int) { _ = workflow.Sleep(ctx, time.Hour) })
				detached, cancel := workflow.NewDisconnectedContext(ctx)
				defer cancel()
				if err := workflow.Await(detached, func() bool { return signals.Due(ctx) }); err != nil {
					return err
				}
				return signals.Continue(ctx, tk, func() any { return p })
			})
			env.RegisterDelayedCallback(func() {
				if handlers {
					env.SignalWorkflowSkippingWorkflowTask("add", 0)
				}
				grow(env, MaxEvents)
				env.CancelWorkflow()
			}, time.Second)
			env.ExecuteWorkflow(dispatch.WorkflowType, sample(t), progress{})
			if err := env.GetWorkflowError(); !temporal.IsCanceledError(err) {
				t.Errorf("워크플로 오류 %v, 기대값은 취소", err)
			}
		})
	}
}

// 취소된 실행이 정리하는 동안에도 신호를 받는다.
func TestContinueAsNew_SignalAfterCancel(t *testing.T) {
	env := newEnv(func(ctx workflow.Context, _ task.Task) (int, error) {
		var signals Signals
		got := 0
		OnSignal(ctx, &signals, "add", func(_ workflow.Context, n int) { got = n })
		detached, cancel := workflow.NewDisconnectedContext(ctx)
		defer cancel()
		_, err := workflow.AwaitWithTimeout(detached, time.Hour, func() bool { return got != 0 })
		return got, err
	})
	env.RegisterDelayedCallback(env.CancelWorkflow, time.Second)
	env.RegisterDelayedCallback(func() { env.SignalWorkflow("add", 3) }, 2*time.Second)
	env.ExecuteWorkflow(dispatch.WorkflowType, sample(t))
	var got int
	if err := env.GetWorkflowResult(&got); err != nil || got != 3 {
		t.Errorf("취소 뒤에 받은 신호 %d, 오류 %v. 기대값 3", got, err)
	}
}

func TestContinueAsNew_StateLimit(t *testing.T) {
	overhead := len(`{"pad":""}`)
	for name, tc := range map[string]struct {
		state any
		want  bool
	}{
		"상한":          {progress{Pad: strings.Repeat("a", MaxState-overhead)}, true},
		"상한 초과":       {progress{Pad: strings.Repeat("a", MaxState-overhead+1)}, false},
		"JSON이 아닌 상태": {func() {}, false},
	} {
		t.Run(name, func(t *testing.T) {
			env := newEnv(func(ctx workflow.Context, tk task.Task) error {
				var signals Signals
				return signals.Continue(ctx, tk, func() any { return tc.state })
			})
			env.SetCurrentHistoryLength(MaxEvents)
			env.ExecuteWorkflow(dispatch.WorkflowType, sample(t))
			err := env.GetWorkflowError()
			if tc.want {
				if !workflow.IsContinueAsNewError(err) {
					t.Errorf("워크플로 오류 %v, 기대값은 Continue-As-New", err)
				}
				return
			}
			var app *temporal.ApplicationError
			if !errors.As(err, &app) || app.Type() != ErrTypeState || !app.NonRetryable() {
				t.Errorf("워크플로 오류 %v, 기대값은 다시 시도하지 않는 %s", err, ErrTypeState)
			}
		})
	}
}
