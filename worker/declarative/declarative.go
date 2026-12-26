// Package declarative는 kind: declarative 정의를 모델 호출과 읽기 전용 도구로 실행하는 Temporal 활동이다.
// 계약은 docs/design/tasks/rt-decl.md. 게시·변경 토큰을 받는 자리가 없다.
package declarative

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	botrecord "github.com/bot-loop/bot-record/record"

	"github.com/bot-loop/bot-runtime/botdef"
	"github.com/bot-loop/bot-runtime/budget"
	"github.com/bot-loop/bot-runtime/eval"
	"github.com/bot-loop/bot-runtime/model"
	"github.com/bot-loop/bot-runtime/registry"
	"github.com/bot-loop/bot-runtime/runrecord"
	"github.com/bot-loop/bot-runtime/task"
	"github.com/bot-loop/bot-runtime/worker/declarative/guardproxy"
)

// ActivityName은 워크플로가 부르는 활동 이름이다.
const ActivityName = "declarative.run"

// 활동이 돌려주는 ApplicationError의 종류. 토큰을 쓴 뒤의 실패는 다시 시도하지 않는다.
// ErrTypeVersion이 아니면 details의 첫 값이 그때까지 쓴 Usage, 둘째 값이 runrecord.Partial이다.
const (
	ErrTypeVersion   = "declarative_version"    // 이 워커가 읽은 정의에 없는 봇이나 버전. 다시 시도한다
	ErrTypeTask      = "declarative_task"       // 이 활동이 실행할 수 없는 작업
	ErrTypeDataScope = "declarative_data_scope" // 고객 데이터를 외부 모델에 보내는 작업
	ErrTypeTimeout   = "declarative_timeout"    // 정의의 timeout이나 작업의 deadline을 넘김
	ErrTypeModel     = "declarative_model"      // 모델 호출의 실패, 잘린 답, 거절. 일시 오류는 다시 시도한다
	ErrTypeTool      = "declarative_tool"       // 도구 프록시의 실패. 첫 모델 호출 전이면 다시 시도한다
	ErrTypeToolLimit = "declarative_tool_limit" // 도구 호출 횟수 상한을 넘김
	ErrTypeBudget    = "declarative_budget"     // 실행당 토큰 상한에 닿음
	ErrTypeOutput    = "declarative_output"     // 답이 output.v1에 맞지 않음
)

// Usage는 실행 하나가 쓴 양이다. 실패한 실행의 오류 details에도 들어간다.
type Usage struct {
	model.Usage
	ToolCalls    int `json:"tool_calls"`    // 거부한 호출도 센다
	RefusedCalls int `json:"refused_calls"` // 정의에 없는 도구를 부른 수
}

// Result는 활동의 결과다. 워크플로 이력에 남으므로 재생할 때 모델을 다시 부르지 않는다.
type Result struct {
	Output            task.Output `json:"output"`
	Usage             Usage       `json:"usage"`
	ConfigHash        string      `json:"config_hash"` // eval.Settings.Hash. record.Run의 bot.config_hash에 적을 값
	runrecord.Partial             // 모델과 도구 호출마다 단계 하나
}

// Slots는 실행하는 동안 자리의 임대를 갱신한다. *budget.Slots가 구현한다.
type Slots interface {
	Hold(ctx context.Context, holder string, run func(context.Context) error) error
}

// Config는 워커 하나의 설정이다. ToolProxy 말고는 모두 필수다.
type Config struct {
	BotsDir   string
	Queue     string                  // 이 큐를 쓰는 정의만 읽는다
	Models    map[string]model.Client // models[].provider → 구현
	ToolProxy string                  // guardproxy.New의 주소. 도구를 쓰는 정의가 있으면 필수
	Slots     Slots
}

type bot struct {
	version  string
	settings eval.Settings
	hash     string
	client   model.Client
	external bool // 모델 제공자가 runtime.yaml의 internal_providers에 없음
}

// Runner는 선언형 활동이다.
type Runner struct {
	bots  map[string]bot
	tools toolbox
	slots Slots
}

// New는 켜진 kind: declarative 정의를 읽는다. 실행할 수 없는 정의가 하나라도 있으면 오류라서 워커가 작업을 받지 않는다.
func New(c Config) (*Runner, error) {
	defs, err := Definitions(c.BotsDir, c.Queue)
	if err != nil {
		return nil, err
	}
	runtime, err := botdef.ReadRuntime(c.BotsDir)
	if err != nil {
		return nil, err
	}
	reg, err := registry.Load()
	if err != nil {
		return nil, err
	}
	r := &Runner{bots: map[string]bot{}, slots: c.Slots}
	var errs []error
	for _, def := range defs {
		if err := runnable(def, reg, c); err != nil {
			errs = append(errs, fmt.Errorf("declarative: 정의 %s: %w", def.ID, err))
			continue
		}
		dir := filepath.Join(c.BotsDir, def.ID)
		b := bot{
			client:   c.Models[def.Models[0].Provider],
			external: !slices.Contains(runtime.InternalProviders, def.Models[0].Provider),
		}
		if b.settings, err = eval.LoadSettings(dir, def); err != nil {
			errs = append(errs, fmt.Errorf("declarative: 정의 %s: %w", def.ID, err))
			continue
		}
		if b.hash, err = b.settings.Hash(); err != nil {
			return nil, err
		}
		if b.version, err = botdef.Version(dir); err != nil {
			return nil, err
		}
		if len(def.Tools) > 0 && r.tools == nil {
			if r.tools, err = guardproxy.New(c.ToolProxy); err != nil {
				return nil, err
			}
		}
		r.bots[def.ID] = b
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return r, nil
}

// Definitions는 queue를 쓰는 켜진 선언형 정의다. 검사에 걸린 정의가 dir에 하나라도 있으면 오류다.
func Definitions(dir, queue string) ([]*botdef.Definition, error) {
	defs, invalid, err := botdef.Lint(dir)
	if err != nil {
		return nil, err
	}
	var errs []error
	for _, e := range invalid {
		errs = append(errs, e)
	}
	var found []*botdef.Definition
	for _, def := range defs {
		q, err := def.Queue()
		if err != nil {
			errs = append(errs, err)
		}
		if def.Kind == "declarative" && def.Enabled && q == queue {
			found = append(found, def)
		}
	}
	return found, errors.Join(errs...)
}

// runnable은 이 워커에 아직 없는 기능을 쓰는 정의를 거부한다. 빼고 실행하면 도구나 제안이 없는 답이 정상 결과로 게시된다.
func runnable(def *botdef.Definition, reg *registry.Registry, c Config) error {
	if c.Models[def.Models[0].Provider] == nil {
		return fmt.Errorf("모델 제공자 %q의 호출 구현이 없음", def.Models[0].Provider)
	}
	if len(def.Actions) > 0 {
		return errors.New("actions를 제안하는 선언형 정의는 아직 실행할 수 없음")
	}
	for _, name := range def.Tools {
		if reg.Tools[name].BotGuardPath == "" {
			return fmt.Errorf("도구 %s가 부르는 온톨로지 질의는 아직 실행할 수 없음", name)
		}
	}
	return nil
}

// Register는 활동을 워커에 등록한다.
func (r *Runner) Register(w worker.ActivityRegistry) {
	w.RegisterActivityWithOptions(r.Run, activity.RegisterOptions{Name: ActivityName})
}

// Limits는 budget.OpenSlots에 넘길 함수다. 물을 때마다 정의를 다시 읽어 바뀐 상한이 기다리는 실행에도 적용된다.
func Limits(botsDir string) func(botID string) (budget.Limits, error) {
	return func(botID string) (budget.Limits, error) {
		runtime, err := botdef.ReadRuntime(botsDir)
		if err != nil {
			return budget.Limits{}, err
		}
		defs, _, err := botdef.Lint(botsDir)
		if err != nil {
			return budget.Limits{}, err
		}
		at := slices.IndexFunc(defs, func(d *botdef.Definition) bool { return d.ID == botID })
		if at < 0 {
			return budget.Limits{}, temporal.NewNonRetryableApplicationError("정의에 없는 봇: "+botID, ErrTypeVersion, nil)
		}
		return budget.Limits{Bot: defs[at].Budget.MaxConcurrency, Total: runtime.MaxTotalConcurrency}, nil
	}
}

// Execute는 워크플로에서 실행 자리를 얻고 활동을 부른다. 큐는 워크플로의 큐를 그대로 쓴다.
// 워크플로의 워커에는 budget.Slots를 Register로 등록해 둔다.
func Execute(ctx workflow.Context, t task.Task) (Result, error) {
	timeout := time.Duration(t.Budget.TimeoutSeconds) * time.Second
	options := workflow.ActivityOptions{
		// 시간 상한은 활동이 지킨다. 서버의 상한은 활동이 멈춘 경우의 대비다.
		StartToCloseTimeout: timeout + time.Minute,
		HeartbeatTimeout:    budget.SlotHeartbeatTimeout,
		WaitForCancellation: true,
		RetryPolicy: &temporal.RetryPolicy{
			MaximumInterval: versionRetry,
			MaximumAttempts: 5,
			// 활동의 버그는 다시 불러도 같고 토큰만 더 쓴다
			NonRetryableErrorTypes: []string{"PanicError"},
		},
	}
	var result Result
	err := budget.WithSlot(ctx, t.BotID, t.Deadline.Add(-timeout), func(ctx workflow.Context, holder string) error {
		// 활동 워커가 없는 큐에서 끝없이 기다리지 않는다. 2분은 활동이 스스로 멈추고 정리하는 시간이고 측정값이 아니다.
		options.ScheduleToCloseTimeout = t.Deadline.Sub(workflow.Now(ctx)) + 2*time.Minute
		ctx = workflow.WithActivityOptions(ctx, options)
		return workflow.ExecuteActivity(ctx, ActivityName, holder, t).Get(ctx, &result)
	})
	return result, err
}

// versionRetry는 배포 중에 정의 버전이 다른 워커가 받은 작업을 다시 시도할 때까지의 시간이다.
// 기다리는 동안 자리의 임대가 갱신되지 않으므로 임대보다 짧아야 한다.
const versionRetry = 30 * time.Second

// Run은 작업 하나를 실행한다. holder는 budget.WithSlot이 준 자리다.
func (r *Runner) Run(ctx context.Context, holder string, t task.Task) (result Result, err error) {
	b, ok := r.bots[t.BotID]
	if !ok || b.version != t.BotVersion {
		return Result{}, temporal.NewApplicationErrorWithOptions(
			fmt.Sprintf("이 워커에 없는 선언형 정의: %s@%s", t.BotID, t.BotVersion), ErrTypeVersion,
			temporal.ApplicationErrorOptions{NextRetryDelay: versionRetry})
	}
	err = r.slots.Hold(ctx, holder, func(ctx context.Context) error {
		result, err = r.run(ctx, t, b)
		return err
	})
	return result, err
}

func (r *Runner) run(ctx context.Context, t task.Task, b bot) (Result, error) {
	c := conversation{client: b.client, settings: b.settings, tools: r.tools, maxTokens: t.Budget.MaxTokens}
	limit := min(time.Duration(t.Budget.TimeoutSeconds)*time.Second, time.Until(t.Deadline))
	limited, cancel := context.WithTimeout(ctx, limit)
	defer cancel()

	noted, notes := runrecord.Begin(limited)
	runrecord.Set(noted, botrecord.Span{botrecord.ConfigHash: b.hash})
	out, err := r.answer(noted, t, b, &c)
	part, partErr := notes.Partial()
	err = errors.Join(err, partErr)
	usage := Usage{c.usage, c.calls, c.refused}
	kind := "ok"
	var f *failure
	switch {
	case err == nil:
	case ctx.Err() != nil: // 워크플로가 취소했거나 자리를 잃었거나 워커가 멈추는 중
		kind, err = "canceled", ctx.Err()
	case errors.Is(limited.Err(), context.DeadlineExceeded):
		f = &failure{kind: ErrTypeTimeout, msg: fmt.Sprintf("실행 시간이 %s를 넘음", max(limit, 0).Round(time.Millisecond))}
	case !errors.As(err, &f):
		return Result{}, err
	}
	if f != nil {
		kind = f.kind
		err = temporal.NewApplicationErrorWithOptions(f.msg, f.kind, temporal.ApplicationErrorOptions{
			NonRetryable: !f.retry || usage.Total() > 0,
			Details:      []any{usage, part},
		})
	}
	// 취소된 실행이 쓴 토큰은 이 로그에만 남는다
	activity.GetLogger(ctx).Info("선언형 실행 끝", "task_id", t.TaskID, "result", kind, "config_hash", b.hash,
		"input_tokens", usage.InputTokens, "output_tokens", usage.OutputTokens,
		"tool_calls", usage.ToolCalls, "refused_calls", usage.RefusedCalls)
	if err != nil {
		return Result{}, err
	}
	return Result{Output: out, Usage: usage, ConfigHash: b.hash, Partial: part}, nil
}

// answer는 작업을 검사하고 대화를 돌려 output.v1을 만든다.
func (r *Runner) answer(ctx context.Context, t task.Task, b bot, c *conversation) (task.Output, error) {
	// botdef.Lint도 정의의 같은 조합을 거부한다. 작업의 값과 실제로 부를 제공자로 모델 앞에서 한 번 더 본다.
	if t.DataScope != "internal" && b.external {
		return task.Output{}, fail(ErrTypeDataScope, "data_scope가 %s인 작업을 외부 모델 제공자 %s로 보낼 수 없음", t.DataScope, b.settings.Provider)
	}
	var err error
	if c.event, err = firstMessage(t); err != nil {
		return task.Output{}, fail(ErrTypeTask, "%v", err)
	}
	if err := ctx.Err(); err != nil { // deadline이 지난 작업
		return task.Output{}, err
	}
	text, err := c.run(ctx)
	if err != nil {
		return task.Output{}, err
	}
	out, err := t.NewOutput(task.Result{Body: text, ReadOrigins: c.origins})
	if err != nil { // 위반한 값에 답의 일부가 들어갈 수 있어 err를 붙이지 않는다
		return task.Output{}, fail(ErrTypeOutput, "답이 output.v1에 맞지 않음")
	}
	return out, nil
}

func firstMessage(t task.Task) (string, error) {
	if t.Input == nil {
		return fmt.Sprintf("예약 %s가 %s에 부른 실행이다. 이벤트 본문은 없다.", t.EventRef.Type, t.EventRef.ReceivedAt.Format(time.RFC3339)), nil
	}
	if t.Input.BodyRef != nil {
		return "", errors.New("body_ref로 넘긴 본문은 아직 읽을 수 없음")
	}
	return eventMessage(t.Input.BodyOrigin, t.Input.Body)
}

// Evaluator는 운영과 같은 system, 도구 루프, 상한으로 평가 입력에 답한다.
type Evaluator struct{ Client model.Client }

// Answer는 eval.Model을 구현한다. 도구를 쓰는 정의는 프록시 없이 답하면 운영과 다른 결과라 거부한다.
func (e Evaluator) Answer(ctx context.Context, r eval.Request) (eval.Response, error) {
	if len(r.Settings.Tools) > 0 {
		return eval.Response{}, errors.New("도구를 쓰는 정의는 아직 실제 모델로 평가할 수 없음")
	}
	body, err := json.Marshal(r.Input)
	if err != nil {
		return eval.Response{}, err
	}
	event, err := eventMessage(r.Input.Source, body)
	if err != nil {
		return eval.Response{}, err
	}
	c := conversation{client: e.Client, settings: r.Settings, maxTokens: r.MaxTokens, event: event}
	text, err := c.run(ctx)
	return eval.Response{Text: text, InputTokens: c.usage.InputTokens, OutputTokens: c.usage.OutputTokens}, err
}
