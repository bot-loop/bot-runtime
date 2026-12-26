package runrecord

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/otel/trace"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/bot-loop/bot-record/otelrecord"
	"github.com/bot-loop/bot-record/record"

	"github.com/bot-loop/bot-runtime/botdef"
	"github.com/bot-loop/bot-runtime/task"
)

// TaskQueue는 기록을 내보내는 워커만 받는 작업 큐다. 어느 큐의 실행이든 기록은 여기로 보낸다.
const TaskQueue = "record"

// ErrType은 기록을 남기지 못해 실패한 실행의 ApplicationError 종류다.
const ErrType = "run_record"

// bot-record의 스키마에 없는 속성 이름.
const (
	ErrorType    = "bot.error_type"     // 실패한 실행의 ApplicationError 종류
	EventTraceID = "bot.event_trace_id" // 실행을 부른 관문 span의 trace
	ExternalRef  = "bot.external_ref"   // 승인된 액션이 바깥 시스템에 만든 결과의 id. bot-guard의 실행 기록과 같은 이름
	PublishedRef = "bot.published_ref"  // 실행의 출력을 게시해 생긴 글의 id
)

const activityName = "runrecord.write"

// 측정값이 아닌 설계 값이다.
const (
	writeTimeout = 2 * otelrecord.DefaultEmitTimeout // 한 번의 시도
	// writeDeadline은 기록 워커나 Collector가 멈췄을 때 실행을 붙들어 두는 시간이다. 지나면 실행이 실패한다.
	writeDeadline = time.Hour
)

// Execute는 워크플로에서 run을 부르고 실행 하나의 기록을 남긴다. 실패하거나 취소된 실행도 남긴다.
// run은 활동의 결과에 든 record.Run(없으면 nil)을 돌려준다. 실패할 때 돌려준 값은 오류 details의 기록과 합친다. 기록을 남기지 못하면 run이 성공했어도 오류다.
func Execute(ctx workflow.Context, t task.Task, run func(workflow.Context) (jsontext.Value, error)) error {
	part, runErr := run(ctx)
	if workflow.IsContinueAsNewError(runErr) {
		return runErr // 이어서 도는 실행이 끝날 때 남긴다
	}
	var r record.Run
	var err error
	if runErr != nil { // 앞 활동의 기록과 실패한 활동이 오류에 담은 기록을 함께 남긴다
		part, err = Merge(part, partOf(runErr))
	}
	if err == nil {
		// 시작 시각은 Temporal의 실행 목록과 같은 값이라야 대사의 하루 경계가 맞는다.
		r, err = build(t, workflow.GetInfo(ctx).WorkflowStartTime, workflow.Now(ctx), part, runErr)
	}
	if err == nil {
		err = write(ctx, r)
	}
	switch {
	case err == nil:
		return runErr
	case runErr == nil:
		return temporal.NewNonRetryableApplicationError("실행 기록을 남기지 못함", ErrType, err)
	default:
		return temporal.NewNonRetryableApplicationError(fmt.Sprintf("실행이 실패했고 기록도 남기지 못함: %v", err), ErrType, runErr)
	}
}

func write(ctx workflow.Context, r record.Run) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	ctx, cancel := workflow.NewDisconnectedContext(ctx) // 취소된 실행도 기록한다
	defer cancel()
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		TaskQueue:              TaskQueue,
		StartToCloseTimeout:    writeTimeout,
		ScheduleToCloseTimeout: writeDeadline,
		RetryPolicy:            &temporal.RetryPolicy{MaximumInterval: time.Minute},
	})
	return workflow.ExecuteActivity(ctx, activityName, Partial{Run: data}).Get(ctx, nil)
}

// partOf는 실패한 활동이 오류 details에 넣은 기록을 찾는다. 없으면 nil이다.
func partOf(err error) jsontext.Value {
	var app *temporal.ApplicationError
	if !errors.As(err, &app) || !app.HasDetails() {
		return nil
	}
	var first, second Partial // 선언형은 첫 값이 사용량이다
	if app.Details(&first, &second) != nil {
		return nil // 이 형식이 아닌 오류
	}
	if len(first.Run) > 0 {
		return first.Run
	}
	return second.Run
}

// build는 작업에서 나오는 속성과 실행의 결과를 활동이 남긴 part에 더한다.
func build(t task.Task, start, end time.Time, part jsontext.Value, runErr error) (record.Run, error) {
	r := record.Run{}
	if len(part) > 0 {
		var err error
		if r, err = record.DecodeRun(bytes.NewReader(part)); err != nil {
			return record.Run{}, err
		}
	}
	event, err := otelrecord.ContextWithTraceParent(context.Background(), t.TraceParent)
	if err != nil {
		return record.Run{}, err
	}
	fixed := record.Span{
		record.BotID: t.BotID, record.BotVersion: t.BotVersion, record.Trigger: t.Trigger, record.TaskKey: t.TaskID,
		record.DataScope: t.DataScope, record.EventID: t.EventRef.DedupeKey, record.ActorChain: t.ActorChain(),
	}
	if parent := trace.SpanContextFromContext(event); parent.IsValid() {
		fixed[EventTraceID] = parent.TraceID().String()
	}
	if t.OnBehalfOf != "" {
		fixed[record.OnBehalfOf] = t.OnBehalfOf
	}
	defaults := record.Span{record.ExecutionStatus: "success", record.LatencyMs: end.Sub(start).Milliseconds()}
	if to := t.ReplyTo; to != nil {
		for key, value := range map[string]string{record.ChannelID: to.Channel, record.ThreadID: to.ThreadTS, record.Repository: to.Repository} {
			if value != "" {
				defaults[key] = value
			}
		}
		if strings.HasPrefix(t.EventRef.Type, "pull_request") { // 다른 이벤트의 번호는 이슈일 수 있다
			defaults[record.PRNumber] = to.Number
		}
	}
	if r.Attrs == nil {
		r.Attrs = record.Span{}
	}
	for key, value := range fixed {
		if got, ok := r.Attrs[key]; ok && got != value { // 다른 봇이나 다른 요청자의 실행으로 남는 것을 막는다
			return record.Run{}, fmt.Errorf("runrecord: 활동이 남긴 %s가 작업과 다름", key)
		}
		r.Attrs[key] = value
	}
	for key, value := range defaults {
		if _, ok := r.Attrs[key]; !ok {
			r.Attrs[key] = value
		}
	}
	if runErr != nil {
		r.Attrs[record.ExecutionStatus], r.Attrs[ErrorType] = outcome(runErr)
	}
	r.Start, r.End = start, end
	for i := range r.Steps { // 워커와 Temporal 서버의 시계 차이로 실행 밖에 놓인 단계를 안으로 옮긴다
		s := &r.Steps[i]
		s.Start, s.End = clamp(s.Start, start, end), clamp(s.End, start, end)
	}
	return r, nil
}

func clamp(at, start, end time.Time) time.Time {
	switch {
	case at.Before(start):
		return start
	case at.After(end):
		return end
	}
	return at
}

// outcome은 실패한 실행의 bot.execution_status와 오류 종류다. 시간 초과인 종류는 모두 _timeout으로 끝난다.
func outcome(err error) (status, kind string) {
	var app *temporal.ApplicationError
	var timeout *temporal.TimeoutError
	switch {
	case errors.As(err, &app):
		if strings.HasSuffix(app.Type(), "_timeout") {
			return "timeout", app.Type()
		}
		return "failure", app.Type()
	case errors.As(err, &timeout):
		return "timeout", "temporal_timeout"
	case temporal.IsCanceledError(err):
		return "failure", "canceled"
	}
	return "failure", "unknown"
}

// Recorder는 기록을 검사하고 OTLP로 내보내는 활동이다.
type Recorder struct {
	tracer   trace.Tracer
	internal []string // runtime.yaml의 internal_providers. 여기 없는 모델 제공자는 외부로 본다
}

// New는 botsDir의 runtime.yaml을 읽는다. tracer는 otelrecord.NewProvider로 만든 것이어야 기록이 빠지지 않는다.
func New(botsDir string, tracer trace.Tracer) (*Recorder, error) {
	config, err := botdef.ReadRuntime(botsDir)
	if err != nil {
		return nil, err
	}
	return &Recorder{tracer: tracer, internal: config.InternalProviders}, nil
}

// Register는 활동을 TaskQueue의 워커에 등록한다.
func (r *Recorder) Register(w worker.ActivityRegistry) {
	w.RegisterActivityWithOptions(r.write, activity.RegisterOptions{Name: activityName})
}

// write는 부모 없는 span으로 남긴다. 관문 span 아래에 붙이면 trace 이름이 관문의 것이라 봇별로 셀 수 없다.
func (r *Recorder) write(_ context.Context, p Partial) error {
	run, err := record.DecodeRun(bytes.NewReader(p.Run))
	external := r.external(run)
	if err == nil {
		err = run.Validate(external)
	}
	if err != nil {
		reason := err.Error() // 위반한 값의 일부가 들어 있을 수 있다
		if run.Attrs[record.DataScope] != "internal" {
			reason = "data_scope가 internal이 아니라 내용을 남기지 않음"
		}
		return temporal.NewNonRetryableApplicationError("실행 기록이 bot-record의 검사에 걸림: "+reason, ErrType, nil)
	}
	_, err = otelrecord.Emit(context.Background(), r.tracer, run, otelrecord.Options{ExternalProviders: external})
	return err
}

func (r *Recorder) external(run record.Run) []string {
	spans := []record.Span{run.Attrs}
	for _, s := range run.Steps {
		spans = append(spans, s.Attrs)
	}
	var names []string
	for _, attrs := range spans {
		if name, ok := attrs[record.ProviderName].(string); ok && !slices.Contains(r.internal, name) {
			names = append(names, name)
		}
	}
	return names
}
