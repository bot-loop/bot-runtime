package handler_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/log"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	"github.com/bot-loop/bot-runtime/botdef"
	"github.com/bot-loop/bot-runtime/event"
	"github.com/bot-loop/bot-runtime/handler"
	"github.com/bot-loop/bot-runtime/runrecord"
	"github.com/bot-loop/bot-runtime/task"
)

type handle func(context.Context, task.Task) (task.Output, []handler.ProposedAction, error)

func (h handle) Handle(ctx context.Context, t task.Task) (task.Output, []handler.ProposedAction, error) {
	return h(ctx, t)
}

func answer(_ context.Context, t task.Task) (task.Output, []handler.ProposedAction, error) {
	out, err := t.NewOutput(task.Result{Body: "답"})
	return out, nil, err
}

func uncalled(context.Context, task.Task) (task.Output, []handler.ProposedAction, error) {
	panic("처리기가 불림")
}

// definitions는 예제 정의에서 old를 new로 차례로 바꾼 정의 하나를 새 디렉터리에 쓴다.
func definitions(t *testing.T, oldnew ...string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS("example/bots")); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "pr-size", "bot.yaml")
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for i := 0; i < len(oldnew); i += 2 {
		if !strings.Contains(text, oldnew[i]) {
			t.Fatalf("예제 정의에 %q가 없음", oldnew[i])
		}
		text = strings.ReplaceAll(text, oldnew[i], oldnew[i+1])
	}
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func newTask(t *testing.T, dir string, deadline time.Time) task.Task {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "pr-size", "bot.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	def, err := botdef.Parse("bot.yaml", data)
	if err != nil {
		t.Fatal(err)
	}
	version, err := botdef.Version(filepath.Join(dir, "pr-size"))
	if err != nil {
		t.Fatal(err)
	}
	e, err := event.New(event.Received{
		Source: event.SourceGitHub, DedupeKey: "d-1", Tenant: "example-org", Type: "pull_request.opened",
		Body: []byte(`{"repository":{"full_name":"example-org/example-repo"},"pull_request":{"number":7}}`),
	}, deadline.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	job, err := task.FromEvent(task.Run{
		Bot: def, Version: version, Deadline: deadline,
		TraceParent: "00-0af7651916cd43dd8448eb211c80319c-00f067aa0ba902b7-01",
	}, e, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func newRunner(t *testing.T, dir string, h handle) *handler.Runner {
	t.Helper()
	r, err := handler.New(dir, map[string]handler.Handler{"pr-size": h})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// run은 활동을 실행하고 결과와 워커 로그를 돌려준다. 작업과 결과는 Temporal의 변환기를 거친다.
func run(t *testing.T, r *handler.Runner, job task.Task) (handler.Result, string, error) {
	t.Helper()
	var logs bytes.Buffer
	var suite testsuite.WorkflowTestSuite
	suite.SetLogger(log.NewStructuredLogger(slog.New(slog.NewTextHandler(&logs, nil))))
	env := suite.NewTestActivityEnvironment()
	r.Register(env)
	var out handler.Result
	value, err := env.ExecuteActivity(handler.ActivityName, job)
	if err == nil {
		err = value.Get(&out)
	}
	return out, logs.String(), err
}

// checkFailure는 활동 오류의 종류와 재시도 여부를 본다.
func checkFailure(t *testing.T, err error, kind string, retry bool) *temporal.ApplicationError {
	t.Helper()
	var app *temporal.ApplicationError
	if !errors.As(err, &app) {
		t.Fatalf("오류 %v, 기대값 %s", err, kind)
	}
	if app.Type() != kind || app.NonRetryable() == retry {
		t.Fatalf("종류 %s, 재시도 %v. 기대값 %s, %v: %v", app.Type(), !app.NonRetryable(), kind, retry, err)
	}
	return app
}

func TestNew_UnregisteredHandler(t *testing.T) {
	registered := map[string]handler.Handler{"pr-size": handle(answer)}
	for name, c := range map[string]struct {
		edit []string
		want string // 빈 값이면 통과
	}{
		"등록됨":        {nil, ""},
		"등록 안 됨":     {[]string{"entry: pr-size", "entry: other"}, "정의 pr-size의 entry other가 등록되지 않은"},
		"등록 안 됨, 꺼짐": {[]string{"entry: pr-size", "entry: other", "enabled: true", "enabled: false"}, ""},
		"검사에 걸린 정의":  {[]string{"tools: []", "tools: [no_such_tool]"}, "no_such_tool"},
		"처리기형이 아님":   {[]string{"kind: handler\nentry: pr-size", "kind: external\nexternal: {runs_on: temporal}"}, ""},
	} {
		_, err := handler.New(definitions(t, c.edit...), registered)
		if (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: 오류 %v, 기대값 %q", name, err, c.want)
		}
	}
}

func TestRun_ReturnsOutputAndProposals(t *testing.T) {
	dir := definitions(t)
	job := newTask(t, dir, time.Now().Add(time.Hour))
	want := []handler.ProposedAction{{
		Action: "create_issue", Params: map[string]any{"title": "제목", "labels": []any{"bug"}},
		Reason: "이유", EvidenceRefs: []string{"issue:example-org/example-repo#12"},
	}}
	got, _, err := run(t, newRunner(t, dir, func(_ context.Context, given task.Task) (task.Output, []handler.ProposedAction, error) {
		if !reflect.DeepEqual(given, job) {
			t.Errorf("처리기가 받은 작업 %+v\n기대값 %+v", given, job)
		}
		out, err := given.NewOutput(task.Result{Body: "답", ReadOrigins: []string{task.ToolOrigin("read_issue")}})
		return out, want, err
	}), job)
	if err != nil {
		t.Fatal(err)
	}
	if err := task.CheckOutput(job, got.Output); err != nil || got.Output.Body != "답" {
		t.Errorf("출력 %+v, %v", got.Output, err)
	}
	if !reflect.DeepEqual(got.Proposals, want) {
		t.Errorf("제안 %+v, 기대값 %+v", got.Proposals, want)
	}
}

func TestRun_UnknownBot(t *testing.T) {
	enabled, disabled := definitions(t), definitions(t, "enabled: true", "enabled: false")
	job := newTask(t, enabled, time.Now().Add(time.Hour))
	otherBot, otherVersion := job, job
	otherBot.BotID = "other"
	otherVersion.BotVersion = "0123456789abcdef"
	for name, c := range map[string]struct {
		dir string
		job task.Task
	}{
		"없는 봇":  {enabled, otherBot},
		"다른 버전": {enabled, otherVersion},
		"꺼진 정의": {disabled, newTask(t, disabled, time.Now().Add(time.Hour))},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := run(t, newRunner(t, c.dir, uncalled), c.job)
			if app := checkFailure(t, err, handler.ErrTypeVersion, true); app.NextRetryDelay() != 2*time.Minute {
				t.Errorf("다음 시도까지 %s", app.NextRetryDelay())
			}
		})
	}
}

func TestRun_Failures(t *testing.T) {
	dir := definitions(t)
	job := newTask(t, dir, time.Now().Add(time.Hour))
	late := newTask(t, dir, time.Now().Add(-time.Second))
	referred := job
	referred.Input = new(*job.Input)
	referred.Input.Body, referred.Input.BodyRef = nil, &task.BodyRef{URI: "s3://b/k", SHA256: strings.Repeat("0", 64), Size: 1}
	// 고친 출력을 돌려주는 처리기. edit가 받는 작업의 포인터는 처리기가 받은 것이다.
	edited := func(edit func(task.Task, *task.Output)) handle {
		return func(ctx context.Context, t task.Task) (task.Output, []handler.ProposedAction, error) {
			out, _, err := answer(ctx, t)
			edit(t, &out)
			return out, nil, err
		}
	}
	for name, c := range map[string]struct {
		job   task.Task
		h     handle
		kind  string
		retry bool
		want  string
	}{
		"패닉": {job, func(context.Context, task.Task) (task.Output, []handler.ProposedAction, error) {
			panic("잘못된 색인")
		}, handler.ErrTypePanic, false, "잘못된 색인"},
		"처리기 오류": {job, func(context.Context, task.Task) (task.Output, []handler.ProposedAction, error) {
			return task.Output{}, nil, errors.New("조회 실패")
		}, handler.ErrTypeHandler, true, "조회 실패"},
		"deadline이 지난 작업": {late, uncalled, handler.ErrTypeTimeout, false, "deadline"},
		"body_ref":        {referred, uncalled, handler.ErrTypeTask, false, "body_ref"},
		"다른 대상": {job, edited(func(_ task.Task, o *task.Output) { o.Target.Number = 8 }),
			handler.ErrTypeOutput, false, "target"},
		"받은 작업의 대상을 고침": {job, edited(func(t task.Task, o *task.Output) { t.ReplyTo.Number = 8; o.Target = t.ReplyTo }),
			handler.ErrTypeOutput, false, "target"},
		"받은 작업의 표시를 고침": {job, edited(func(t task.Task, o *task.Output) {
			t.Input.BodyOrigin = "tool:x"
			o.BodyOrigins = []string{"tool:x"}
		}), handler.ErrTypeOutput, false, "body_origins"},
		"output.v1 위반": {job, edited(func(_ task.Task, o *task.Output) { o.EvidenceRefs = []string{"유형 없음"} }),
			handler.ErrTypeOutput, false, "output.v1"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := run(t, newRunner(t, dir, c.h), c.job)
			if app := checkFailure(t, err, c.kind, c.retry); !strings.Contains(app.Error(), c.want) {
				t.Errorf("오류 %v에 %q가 없음", app, c.want)
			}
		})
	}
}

func TestRun_Timeout(t *testing.T) {
	dir := definitions(t, "timeout: 30s", "timeout: 1s")
	done := func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
			return errors.New("5초 안에 ctx가 끝나지 않음")
		}
	}
	wait := func(ctx context.Context, _ task.Task) (task.Output, []handler.ProposedAction, error) {
		return task.Output{}, nil, done(ctx)
	}
	for name, c := range map[string]struct {
		left time.Duration
		h    handle
	}{
		"정의의 timeout":  {time.Hour, wait},
		"작업의 deadline": {300 * time.Millisecond, wait},
		"늦게 나온 출력": {300 * time.Millisecond, func(ctx context.Context, t task.Task) (task.Output, []handler.ProposedAction, error) {
			_ = done(ctx)
			return answer(ctx, t)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := run(t, newRunner(t, dir, c.h), newTask(t, dir, time.Now().Add(c.left)))
			_ = checkFailure(t, err, handler.ErrTypeTimeout, false)
		})
	}
}

// 본문의 값이 섞인 오류는 이력과 로그에 남는다. 고객 데이터를 다루는 실행은 종류만 남긴다.
func TestRun_CustomerDetailIsNotRecorded(t *testing.T) {
	const secret = "고객 이름"
	for scope, recorded := range map[string]bool{"internal": true, "customer": false} {
		dir := definitions(t, "data_scope: internal", "data_scope: "+scope)
		for kind, h := range map[string]handle{
			handler.ErrTypePanic: func(context.Context, task.Task) (task.Output, []handler.ProposedAction, error) {
				panic(secret)
			},
			handler.ErrTypeHandler: func(context.Context, task.Task) (task.Output, []handler.ProposedAction, error) {
				return task.Output{}, nil, errors.New(secret)
			},
			handler.ErrTypeOutput: func(ctx context.Context, t task.Task) (task.Output, []handler.ProposedAction, error) {
				out, _, err := answer(ctx, t)
				out.EvidenceRefs = []string{secret} // 스키마 위반의 이유에 값이 들어간다
				return out, nil, err
			},
		} {
			t.Run(scope+"/"+kind, func(t *testing.T) {
				_, logs, err := run(t, newRunner(t, dir, h), newTask(t, dir, time.Now().Add(time.Hour)))
				_ = checkFailure(t, err, kind, kind == handler.ErrTypeHandler)
				failure := temporal.GetDefaultFailureConverter().ErrorToFailure(err).String()
				if strings.Contains(failure, secret) != recorded {
					t.Errorf("이력에 남은 오류: %s", failure)
				}
				if !recorded && strings.Contains(logs, secret) {
					t.Errorf("고객 데이터가 로그에 남음: %s", logs)
				}
				if kind == handler.ErrTypePanic && !strings.Contains(logs, "handler_test.go") {
					t.Errorf("로그에 패닉 위치가 없음: %s", logs)
				}
			})
		}
	}
}

// 처리기가 남긴 속성은 성공하면 결과에, 실패하면 오류 details에 들어간다.
func TestRun_CarriesRecord(t *testing.T) {
	dir := definitions(t)
	job := newTask(t, dir, time.Now().Add(time.Hour))
	for name, c := range map[string]struct {
		value any
		kind  string
		retry bool
		h     handle
	}{
		"성공": {3, "", false, answer},
		"패닉": {3, handler.ErrTypePanic, false, func(context.Context, task.Task) (task.Output, []handler.ProposedAction, error) { panic("버그") }},
		"오류": {3, handler.ErrTypeHandler, true, func(context.Context, task.Task) (task.Output, []handler.ProposedAction, error) {
			return task.Output{}, nil, errors.New("조회 실패")
		}},
		"맞지 않는 출력": {3, handler.ErrTypeOutput, false, func(context.Context, task.Task) (task.Output, []handler.ProposedAction, error) {
			return task.Output{}, nil, nil
		}},
		"쓸 수 없는 값": {func() {}, handler.ErrTypeHandler, true, answer},
	} {
		t.Run(name, func(t *testing.T) {
			got, _, err := run(t, newRunner(t, dir, func(ctx context.Context, job task.Task) (task.Output, []handler.ProposedAction, error) {
				runrecord.Set(ctx, map[string]any{"bot.example.files": c.value})
				return c.h(ctx, job)
			}), job)
			part := got.Partial
			if c.kind == "" && err != nil {
				t.Fatal(err)
			}
			if c.kind != "" {
				if err := checkFailure(t, err, c.kind, c.retry).Details(&part); err != nil {
					t.Fatal(err)
				}
			}
			if _, ok := c.value.(int); ok != strings.Contains(string(part.Run), `"bot.example.files":3`) {
				t.Errorf("기록 %s", part.Run)
			}
		})
	}
}

func TestRun_Heartbeats(t *testing.T) {
	dir := definitions(t)
	synctest.Test(t, func(t *testing.T) {
		var suite testsuite.WorkflowTestSuite
		env := suite.NewTestActivityEnvironment()
		beats := 0
		env.SetOnActivityHeartbeatListener(func(*activity.Info, converter.EncodedValues) { beats++ })
		newRunner(t, dir, func(ctx context.Context, job task.Task) (task.Output, []handler.ProposedAction, error) {
			time.Sleep(15 * time.Second)
			return answer(ctx, job)
		}).Register(env)
		if _, err := env.ExecuteActivity(handler.ActivityName, newTask(t, dir, time.Now().Add(time.Hour))); err != nil {
			t.Fatal(err)
		}
		if beats != 1 {
			t.Errorf("15초 실행에서 heartbeat %d번", beats)
		}
	})
}

func TestOptions(t *testing.T) {
	dir := definitions(t)
	job := newTask(t, dir, time.Now().Add(1000*time.Hour))
	for name, c := range map[string]struct {
		h     handle
		calls int
	}{
		"패닉은 한 번": {func(context.Context, task.Task) (task.Output, []handler.ProposedAction, error) {
			panic("버그")
		}, 1},
		"오류는 세 번": {func(context.Context, task.Task) (task.Output, []handler.ProposedAction, error) {
			return task.Output{}, nil, errors.New("조회 실패")
		}, 3},
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestWorkflowEnvironment()
			newRunner(t, dir, func(ctx context.Context, t task.Task) (task.Output, []handler.ProposedAction, error) {
				calls++
				return c.h(ctx, t)
			}).Register(env)
			env.ExecuteWorkflow(func(ctx workflow.Context, job task.Task) error {
				ctx = workflow.WithActivityOptions(ctx, handler.Options(job))
				return workflow.ExecuteActivity(ctx, handler.ActivityName, job).Get(ctx, nil)
			}, job)
			if err := env.GetWorkflowError(); err == nil {
				t.Error("워크플로가 성공함")
			}
			if calls != c.calls {
				t.Errorf("처리기를 %d번 부름, 기대값 %d번", calls, c.calls)
			}
		})
	}
	limit := time.Duration(job.Budget.TimeoutSeconds) * time.Second
	o := handler.Options(job)
	if o.StartToCloseTimeout <= limit { // 서버가 먼저 끊으면 handler_timeout과 처리기의 기록을 잃고 다시 시도한다
		t.Errorf("서버의 시간 상한 %s, 활동의 상한 %s보다 길어야 함", o.StartToCloseTimeout, limit)
	}
	if !o.WaitForCancellation {
		t.Error("취소한 워크플로가 처리기가 끝나기를 기다리지 않음")
	}
}
