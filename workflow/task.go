package workflow

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/bot-loop/bot-record/record"

	"github.com/bot-loop/bot-runtime/botdef"
	"github.com/bot-loop/bot-runtime/budget"
	"github.com/bot-loop/bot-runtime/dispatch"
	"github.com/bot-loop/bot-runtime/handler"
	"github.com/bot-loop/bot-runtime/publish"
	"github.com/bot-loop/bot-runtime/runrecord"
	"github.com/bot-loop/bot-runtime/schedule"
	"github.com/bot-loop/bot-runtime/task"
	"github.com/bot-loop/bot-runtime/worker/agent"
	"github.com/bot-loop/bot-runtime/worker/declarative"
)

// Run이 새로 만드는 ApplicationError의 종류. ErrTypeDefinition만 다시 시도한다.
const (
	ErrTypeMismatch    = "task_mismatch"    // 작업이 이 실행의 것이 아님. 기록하지 않는다
	ErrTypeDefinition  = "task_definition"  // 봇의 정의를 찾지 못함
	ErrTypeUnsupported = "task_unsupported" // 부를 활동이 없는 kind나 제출할 수 없는 제안
	ErrTypeTimeout     = "task_timeout"     // 활동을 부르기 전에 deadline이 지남
	ErrTypeOutput      = "task_output"      // 출력이 이 작업의 것이 아님
)

const (
	botKindActivity = "workflow.bot_kind"
	// kind를 읽는 로컬 활동의 값이다. 이름 그대로가 아닌 것은 Temporal에서 돌지 않는 외부 워커뿐이다.
	kindExternalElsewhere = "external_elsewhere"
	externalActivity      = "external.run"
)

// 측정값이 아닌 설계 값이다.
const (
	// cleanup은 활동이 deadline에 스스로 멈추고 정리하는 시간이다.
	cleanup = 2 * time.Minute
	// definitionWait는 디스패처가 새 정의를 먼저 읽은 배포 중을 위한 값이다.
	definitionWait = 5 * time.Minute
)

// State는 Continue-As-New로 넘기는 값이다. 처음 실행에서는 비어 있다.
type State struct {
	Output *task.Output   `json:"output,omitempty"` // 봇의 활동이 끝났으면 있다
	Run    jsontext.Value `json:"run,omitzero"`     // 그 활동이 남긴 기록
}

// Run은 task.v1 워크플로다. 예약이 시작하면 given이 nil이다.
// 워커에는 Definitions, budget.Slots, budget.Daily를 함께 등록한다.
func Run(ctx workflow.Context, given *task.Task, state State) error {
	t, err := own(ctx, given, state)
	if err != nil {
		return err
	}
	return runrecord.Execute(ctx, t, func(ctx workflow.Context) (jsontext.Value, error) {
		var signals Signals
		if state.Output == nil {
			out, part, err := runBot(ctx, t)
			if err != nil {
				return part, err
			}
			state = State{Output: &out, Run: part}
		}
		if err := signals.Continue(ctx, t, func() any { return state }); err != nil {
			return state.Run, err
		}
		return post(ctx, t, state)
	})
}

// own은 이 실행의 작업을 돌려준다. 워크플로 ID는 암호화하지 않은 값이고 task_id는 암호문 안에 있어,
// 둘을 비교하면 다른 실행의 암호문을 옮겨 넣은 입력이 걸린다.
func own(ctx workflow.Context, given *task.Task, state State) (task.Task, error) {
	info := workflow.GetInfo(ctx)
	var t task.Task
	if given != nil {
		t = *given
	} else {
		var err error
		if t, err = schedule.Task(ctx); err != nil {
			return task.Task{}, err
		}
	}
	continued := info.ContinuedExecutionRunID != ""
	var ok bool
	switch {
	case t.EventRef.Source != "schedule":
		ok = given != nil && info.WorkflowExecution.ID == t.TaskID
	// run_once로 따라잡은 실행은 ID의 시각과 received_at이 다를 수 있어 접두사까지만 본다.
	case strings.HasPrefix(info.WorkflowExecution.ID, t.BotID+":schedule:"+t.EventRef.Type+"-"):
		ok = given == nil || continued
	}
	// 처음 실행에 넘긴 state는 봇의 활동을 건너뛰고 게시하게 한다.
	if !ok || !continued && (state.Output != nil || len(state.Run) > 0) {
		return task.Task{}, temporal.NewNonRetryableApplicationError("이 실행의 작업이 아님", ErrTypeMismatch, nil)
	}
	return t, nil
}

// runBot은 봇의 활동을 부른다. 실패해도 돌려준 기록은 남긴다. 활동의 오류는 감싸지 않는다.
func runBot(ctx workflow.Context, t task.Task) (task.Output, jsontext.Value, error) {
	var none task.Output
	kind, err := botKind(ctx, t)
	if err != nil {
		return none, nil, err
	}
	if err := budget.Begin(ctx, t.BotID, t.TaskID, t.Deadline); err != nil {
		return none, nil, err
	}
	if !t.Deadline.After(workflow.Now(ctx)) {
		return none, nil, failure(ErrTypeTimeout, "활동을 부르기 전에 deadline이 지남")
	}
	out, part, err := call(ctx, kind, t)
	if err != nil {
		return none, part, err
	}
	if err := task.CheckOutput(t, out); err != nil { // 오류 문구에는 본문이 없다
		return none, part, failure(ErrTypeOutput, "출력을 게시할 수 없음: %v", err)
	}
	return out, part, nil
}

// botKind는 정의의 kind를 이력에 남긴다. 워크플로 코드가 파일을 읽으면 재생할 때 달라질 수 있다.
func botKind(ctx workflow.Context, t task.Task) (string, error) {
	left := t.Deadline.Sub(workflow.Now(ctx))
	if left <= 0 {
		return "", failure(ErrTypeTimeout, "활동을 부르기 전에 deadline이 지남")
	}
	ctx = workflow.WithLocalActivityOptions(ctx, workflow.LocalActivityOptions{
		StartToCloseTimeout:    10 * time.Second,
		ScheduleToCloseTimeout: min(definitionWait, left),
		RetryPolicy:            &temporal.RetryPolicy{MaximumInterval: 30 * time.Second},
	})
	var kind string
	err := workflow.ExecuteLocalActivity(ctx, botKindActivity, t.BotID).Get(ctx, &kind)
	return kind, err
}

// call은 kind의 활동을 부른다.
func call(ctx workflow.Context, kind string, t task.Task) (task.Output, jsontext.Value, error) {
	var none task.Output
	// 활동 워커가 없는 큐에서 실행이 끝없이 기다리지 않게 하는 상한이다.
	bound := func(ctx workflow.Context, o workflow.ActivityOptions) workflow.Context {
		o.ScheduleToCloseTimeout = t.Deadline.Sub(workflow.Now(ctx)) + cleanup
		return workflow.WithActivityOptions(ctx, o)
	}
	switch kind {
	case "handler":
		var r handler.Result
		ctx := bound(ctx, handler.Options(t))
		if err := workflow.ExecuteActivity(ctx, handler.ActivityName, t).Get(ctx, &r); err != nil {
			return none, nil, err
		}
		if len(r.Proposals) > 0 { // 버리고 성공하면 사람이 알 수 없다
			return none, r.Run, failure(ErrTypeUnsupported, "처리기의 제안 %d건을 제출할 곳이 아직 없음", len(r.Proposals))
		}
		return r.Output, r.Run, nil
	case "declarative":
		r, err := declarative.Execute(ctx, t)
		if err != nil {
			return none, nil, err
		}
		return r.Output, r.Run, nil
	case "agent":
		var out task.Output
		ctx := bound(ctx, agent.Options(t))
		if err := workflow.ExecuteActivity(ctx, agent.ActivityName, t).Get(ctx, &out); err != nil {
			return none, nil, err
		}
		return out, nil, nil
	case "external":
		return callExternal(ctx, t, bound)
	}
	return none, nil, failure(ErrTypeUnsupported, "부를 활동이 없는 kind: %s", kind)
}

// callExternal은 전용 워커를 부른다. 옵션은 docs/design/tasks/rt-uiqa.md 「호출」.
func callExternal(ctx workflow.Context, t task.Task, bound func(workflow.Context, workflow.ActivityOptions) workflow.Context) (task.Output, jsontext.Value, error) {
	timeout := time.Duration(t.Budget.TimeoutSeconds) * time.Second
	var r struct {
		Output task.Output    `json:"output"`
		Run    jsontext.Value `json:"run"`
	}
	err := budget.WithSlot(ctx, t.BotID, t.Deadline.Add(-timeout), func(ctx workflow.Context, holder string) error {
		ctx = bound(ctx, workflow.ActivityOptions{
			StartToCloseTimeout: timeout + time.Minute,
			HeartbeatTimeout:    budget.SlotHeartbeatTimeout,
			WaitForCancellation: true,
			RetryPolicy:         &temporal.RetryPolicy{MaximumInterval: 30 * time.Second, MaximumAttempts: 3},
		})
		return workflow.ExecuteActivity(ctx, externalActivity, holder, t).Get(ctx, &r)
	})
	if err != nil {
		return task.Output{}, nil, err
	}
	return r.Output, r.Run, nil
}

// post는 출력을 게시기에 넘기고 봇의 기록에 게시 결과를 더한다. 대상이나 본문이 없으면 부르지 않는다.
func post(ctx workflow.Context, t task.Task, state State) (jsontext.Value, error) {
	if t.ReplyTo == nil || strings.TrimSpace(state.Output.Body) == "" {
		return state.Run, nil
	}
	ctx = workflow.WithActivityOptions(ctx, publish.Options())
	var receipt publish.Receipt
	if err := workflow.ExecuteActivity(ctx, publish.OutputActivity, t, *state.Output).Get(ctx, &receipt); err != nil {
		return state.Run, err
	}
	var ref jsontext.Value
	if receipt.Ref != "" {
		ref = runrecord.Attrs(record.Span{runrecord.PublishedRef: receipt.Ref})
	}
	part, err := runrecord.Merge(state.Run, receipt.Run, ref)
	if err != nil { // 글은 올라갔다. 합치지 못한 기록으로 성공이라 적지 않는다
		return state.Run, temporal.NewNonRetryableApplicationError("게시했지만 기록을 합치지 못함", runrecord.ErrType, err)
	}
	return part, nil
}

func failure(kind, format string, args ...any) error {
	return temporal.NewNonRetryableApplicationError(fmt.Sprintf(format, args...), kind, nil)
}

// Definitions는 정의의 상위 디렉터리에서 봇의 kind를 읽는다.
type Definitions struct{ Dir string }

// Register는 Run을 dispatch.WorkflowType으로, kind를 읽는 로컬 활동을 workflow.bot_kind로 등록한다.
func (d Definitions) Register(w worker.Registry) {
	w.RegisterWorkflowWithOptions(Run, workflow.RegisterOptions{Name: dispatch.WorkflowType})
	w.RegisterActivityWithOptions(d.botKind, activity.RegisterOptions{Name: botKindActivity})
}

// botKind는 부를 때마다 정의를 다시 읽는다. bot_version이 맞는지는 봇의 활동이 확인한다.
func (d Definitions) botKind(_ context.Context, botID string) (string, error) {
	defs, _, err := botdef.Lint(d.Dir)
	if err != nil {
		return "", err
	}
	at := slices.IndexFunc(defs, func(def *botdef.Definition) bool { return def.ID == botID })
	if at < 0 {
		return "", temporal.NewApplicationError("정의에 없는 봇: "+botID, ErrTypeDefinition)
	}
	if def := defs[at]; def.Kind == "external" && (def.External == nil || def.External.RunsOn != "temporal") {
		return kindExternalElsewhere, nil
	}
	return defs[at].Kind, nil
}
