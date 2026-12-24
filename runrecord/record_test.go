package runrecord

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	"github.com/bot-loop/bot-record/record"

	"github.com/bot-loop/bot-runtime/task"
)

func sample() task.Task {
	return task.Task{
		TaskID: "helper:github:d-1", BotID: "helper", BotVersion: "0123456789abcdef", Trigger: "human", DataScope: "internal",
		TraceParent: "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01",
		EventRef:    task.EventRef{Source: "github", Type: "pull_request.opened", DedupeKey: "d-1"},
		ReplyTo:     &task.Target{Repository: "example-org/example-repo", Number: 7},
	}
}

// environment는 기록 활동을 등록한 테스트 환경과 그 활동이 내보내는 곳이다. 사내 모델 제공자는 in-house 하나다.
func environment(t *testing.T) (*testsuite.TestWorkflowEnvironment, *tracetest.InMemoryExporter) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "runtime.yaml"), []byte("max_total_concurrency: 1\ninternal_providers: [in-house]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	exporter := tracetest.NewInMemoryExporter()
	recorder, err := New(dir, sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter)).Tracer(""))
	if err != nil {
		t.Fatal(err)
	}
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	recorder.Register(env)
	return env, exporter
}

// execute는 step을 활동으로 부르는 워크플로를 돌리고 남은 span과 워크플로의 오류를 돌려준다.
func execute(t *testing.T, job task.Task, step func(context.Context) (Partial, error)) (tracetest.SpanStubs, error) {
	t.Helper()
	env, exporter := environment(t)
	env.RegisterActivityWithOptions(func(ctx context.Context) (Partial, error) {
		ctx, notes := Begin(ctx)
		if _, err := step(ctx); err != nil {
			return Partial{}, err
		}
		return notes.Partial()
	}, activity.RegisterOptions{Name: "step"})
	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		return Execute(ctx, job, func(ctx workflow.Context) (jsontext.Value, error) {
			ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute, RetryPolicy: &temporal.RetryPolicy{MaximumAttempts: 1}})
			var p Partial
			err := workflow.ExecuteActivity(ctx, "step").Get(ctx, &p)
			return p.Run, err
		})
	})
	return exporter.GetSpans(), env.GetWorkflowError()
}

func values(attrs []attribute.KeyValue) map[string]any {
	m := map[string]any{}
	for _, a := range attrs {
		m[string(a.Key)] = a.Value.AsInterface()
	}
	return m
}

func errType(err error) string {
	var app *temporal.ApplicationError
	if errors.As(err, &app) {
		return app.Type()
	}
	return ""
}

func TestExecute_RecordsTaskAndSteps(t *testing.T) {
	job := sample()
	spans, err := execute(t, job, func(ctx context.Context) (Partial, error) {
		Set(ctx, record.Span{"bot.example.files": 3})
		Model(ctx, time.Now().Add(-time.Hour), "example-provider", "example-model", 100, 10) // 시계가 어긋난 워커
		Tool(ctx, time.Now(), "read_issue", true)
		return Partial{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(spans) != 3 {
		t.Fatalf("span %d개, 기대값 3", len(spans))
	}
	got := map[string]any{}
	for _, s := range spans {
		if s.Parent.IsValid() {
			continue
		}
		got = values(s.Attributes)
		if s.SpanContext.TraceID().String() == "0af7651916cd43dd8448eb211c80319c" {
			t.Error("관문의 trace에 붙음. 봇별로 셀 수 없음")
		}
	}
	want := map[string]any{
		"langfuse.trace.name": "helper", "bot.id": "helper", "bot.version": job.BotVersion, "bot.trigger": "human", "bot.task_key": job.TaskID,
		"bot.execution_status": "success", "bot.data_scope": "internal", "bot.event_id": "d-1", EventTraceID: "0af7651916cd43dd8448eb211c80319c",
		"bot.repository": "example-org/example-repo", "bot.pr_number": int64(7), "bot.example.files": int64(3),
	}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s = %v, 기대값 %v", key, got[key], value)
		}
	}
}

func TestExecute_RecordsFailedRun(t *testing.T) {
	part := Partial{Run: jsontext.Value(`{"attrs":{"bot.config_hash":"0123456789abcdef"}}`)}
	for name, c := range map[string]struct {
		err          error
		status, kind string
		hash         any
	}{
		"실패":         {temporal.NewNonRetryableApplicationError("실패", "handler_panic", nil), "failure", "handler_panic", nil},
		"시간 초과":      {temporal.NewNonRetryableApplicationError("초과", "handler_timeout", nil, part), "timeout", "handler_timeout", "0123456789abcdef"},
		"사용량 뒤의 기록":  {temporal.NewNonRetryableApplicationError("실패", "declarative_model", nil, map[string]int{"tool_calls": 1}, part), "failure", "declarative_model", "0123456789abcdef"},
		"다른 details": {temporal.NewNonRetryableApplicationError("실패", "blocked", nil, "이유"), "failure", "blocked", nil},
	} {
		t.Run(name, func(t *testing.T) {
			spans, err := execute(t, sample(), func(context.Context) (Partial, error) { return Partial{}, c.err })
			if errType(err) != c.kind {
				t.Errorf("워크플로 오류 %v, 기대값 %s", err, c.kind)
			}
			if len(spans) != 1 {
				t.Fatalf("span %d개, 기대값 1", len(spans))
			}
			got := values(spans[0].Attributes)
			if got["bot.execution_status"] != c.status || got[ErrorType] != c.kind || got["bot.config_hash"] != c.hash {
				t.Errorf("기록 %v", got)
			}
		})
	}
}

// Validate나 작업과의 대조에 걸린 기록은 삼키지 않고 실행을 실패시킨다.
func TestExecute_InvalidRecordFailsRun(t *testing.T) {
	customer, noTrace := sample(), sample()
	customer.DataScope = "customer"
	noTrace.TraceParent = "잘못된 값"
	for name, c := range map[string]struct {
		job   task.Task
		attrs record.Span
		want  string
	}{
		"원문 속성":         {sample(), record.Span{"gen_ai.input.messages": "질문"}, "gen_ai.input.messages"},
		"모르는 접두사":       {sample(), record.Span{"other.key": 1}, "other.key"},
		"다른 봇의 이름":      {sample(), record.Span{"bot.id": "other"}, "작업과 다름"},
		"읽을 수 없는 trace": {noTrace, nil, "traceparent"},
		"고객 데이터의 위반":    {customer, record.Span{"other.key": "비밀"}, "내용을 남기지 않음"},
		"고객 데이터 외부 모델":  {customer, record.Span{record.ProviderName: "example-provider"}, "내용을 남기지 않음"},
	} {
		t.Run(name, func(t *testing.T) {
			spans, err := execute(t, c.job, func(ctx context.Context) (Partial, error) {
				Set(ctx, maps.Clone(c.attrs))
				return Partial{}, nil
			})
			if errType(err) != ErrType || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(c.want)) || strings.Contains(err.Error(), "비밀") {
				t.Errorf("워크플로 오류 %v, 기대값 %s와 %q", err, ErrType, c.want)
			}
			if len(spans) != 0 {
				t.Errorf("검사에 걸린 기록을 내보냄: %v", values(spans[0].Attributes))
			}
		})
	}
}

// 기록과 실행이 함께 실패하면 두 원인이 모두 남는다.
func TestExecute_KeepsRunErrorWhenRecordFails(t *testing.T) {
	job := sample()
	job.TraceParent = "잘못된 값"
	_, err := execute(t, job, func(context.Context) (Partial, error) {
		return Partial{}, temporal.NewNonRetryableApplicationError("원래 실패", "handler_panic", nil)
	})
	if errType(err) != ErrType || !strings.Contains(err.Error(), "원래 실패") {
		t.Errorf("오류 %v", err)
	}
}

func TestExecute_RecordsCanceledRun(t *testing.T) {
	env, exporter := environment(t)
	env.RegisterDelayedCallback(env.CancelWorkflow, time.Minute)
	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		return Execute(ctx, sample(), func(ctx workflow.Context) (jsontext.Value, error) { return nil, workflow.Sleep(ctx, time.Hour) })
	})
	if err := env.GetWorkflowError(); !temporal.IsCanceledError(err) {
		t.Errorf("워크플로 오류 %v, 기대값은 취소", err)
	}
	spans := exporter.GetSpans()
	if len(spans) != 1 || values(spans[0].Attributes)[ErrorType] != "canceled" {
		t.Errorf("취소된 실행의 기록 %+v", spans)
	}
}

// 활동이 Temporal의 상한을 넘긴 실행은 ApplicationError가 없어도 시간 초과로 남는다.
func TestExecute_RecordsTemporalTimeout(t *testing.T) {
	spans, err := execute(t, sample(), func(context.Context) (Partial, error) {
		return Partial{}, temporal.NewTimeoutError(enums.TIMEOUT_TYPE_START_TO_CLOSE, nil)
	})
	var timeout *temporal.TimeoutError
	if !errors.As(err, &timeout) || len(spans) != 1 {
		t.Fatalf("오류 %v, span %d개", err, len(spans))
	}
	if got := values(spans[0].Attributes); got["bot.execution_status"] != "timeout" || got[ErrorType] != "temporal_timeout" {
		t.Errorf("기록 %v", got)
	}
}

func TestExecute_CustomerWithInternalModel(t *testing.T) {
	job := sample()
	job.DataScope = "customer"
	spans, err := execute(t, job, func(ctx context.Context) (Partial, error) {
		Model(ctx, time.Now(), "in-house", "example-model", 100, 10)
		return Partial{}, nil
	})
	if err != nil || len(spans) != 2 {
		t.Errorf("사내 모델을 쓴 고객 데이터 실행: %v, span %d개", err, len(spans))
	}
}

// 이슈의 번호를 PR 번호로 남기지 않는다.
func TestExecute_IssueNumberIsNotPR(t *testing.T) {
	job := sample()
	job.EventRef.Type = "issue_comment.created"
	spans, err := execute(t, job, func(context.Context) (Partial, error) { return Partial{}, nil })
	if err != nil || len(spans) != 1 {
		t.Fatalf("오류 %v, span %d개", err, len(spans))
	}
	if got, ok := values(spans[0].Attributes)["bot.pr_number"]; ok {
		t.Errorf("bot.pr_number = %v", got)
	}
}

// 시작 시각은 Execute를 부른 때가 아니라 Temporal이 실행을 시작한 때다. 대사가 같은 날로 센다.
func TestExecute_StartsWithWorkflow(t *testing.T) {
	env, exporter := environment(t)
	start := time.Date(2026, 12, 22, 23, 30, 0, 0, time.UTC)
	env.SetStartTime(start)
	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		if err := workflow.Sleep(ctx, time.Hour); err != nil {
			return err
		}
		return Execute(ctx, sample(), func(workflow.Context) (jsontext.Value, error) { return nil, nil })
	})
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	spans := exporter.GetSpans()
	if len(spans) != 1 || !spans[0].StartTime.Equal(start) || values(spans[0].Attributes)["bot.latency_ms"] != time.Hour.Milliseconds() {
		t.Errorf("기록 %+v, 기대값 %s에 시작해 1시간", spans, start)
	}
}

// 이어서 도는 실행이 기록하므로 넘기는 실행은 남기지 않는다.
func TestExecute_ContinueAsNewIsNotRecorded(t *testing.T) {
	env, exporter := environment(t)
	next := func(workflow.Context) error { return nil }
	env.RegisterWorkflow(next)
	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		return Execute(ctx, sample(), func(ctx workflow.Context) (jsontext.Value, error) {
			return nil, workflow.NewContinueAsNewError(ctx, next)
		})
	})
	if err := env.GetWorkflowError(); !workflow.IsContinueAsNewError(err) {
		t.Errorf("워크플로 오류 %v, 기대값은 Continue-As-New", err)
	}
	if spans := exporter.GetSpans(); len(spans) != 0 {
		t.Errorf("넘긴 실행의 기록 %+v", spans)
	}
}

func TestSet_WithoutBegin(t *testing.T) {
	Set(t.Context(), record.Span{"bot.x": 1}) // 평가처럼 기록하지 않는 실행에서도 처리기를 부를 수 있다
}

func TestPartial_UnserializableValue(t *testing.T) {
	ctx, notes := Begin(t.Context())
	Set(ctx, record.Span{"bot.x": func() {}})
	if _, err := notes.Partial(); err == nil {
		t.Error("JSON으로 쓸 수 없는 값을 받아들임")
	}
}
