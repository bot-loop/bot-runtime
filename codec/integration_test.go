//go:build integration

package codec

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bot-loop/bot-runtime/internal/testenv"
	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/proxy"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const (
	queue = "codec"
	// marker는 워크플로가 다루는 모든 값에 넣는다. Temporal에서 읽은 값에 평문으로 나오면 안 된다.
	marker      = "표시본문"
	testTimeout = time.Minute
)

func echo(_ context.Context, text string) (string, error) { return text, nil }

func fail(_ context.Context, text string) error {
	return temporal.NewNonRetryableApplicationError(text, "fail", nil, text)
}

func pending(context.Context) (string, error) { return "", activity.ErrResultPending }

func withActivity(ctx workflow.Context) workflow.Context {
	return workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: testTimeout,
		RetryPolicy:         &temporal.RetryPolicy{InitialInterval: 100 * time.Millisecond, BackoffCoefficient: 1},
		Summary:             marker,
	})
}

func childWorkflow(_ workflow.Context, text string, ok bool) (string, error) {
	if !ok {
		return "", temporal.NewApplicationError(text, "child")
	}
	return text, nil
}

// everything은 페이로드를 남기는 기능을 한 번씩 쓰고 Continue-As-New로 한 번 더 실행된다.
func everything(ctx workflow.Context, text string, again bool) (string, error) {
	updated := false
	err := workflow.SetUpdateHandler(ctx, "update", func(_ workflow.Context, v string) (string, error) {
		updated = true
		return v, nil
	})
	if err != nil {
		return "", err
	}
	if !again {
		return text, nil
	}
	var got string
	workflow.GetSignalChannel(ctx, "signal").Receive(ctx, &got)
	if got != text {
		return "", errors.New("신호가 다름")
	}
	if err := workflow.Await(ctx, func() bool { return updated }); err != nil {
		return "", err
	}

	ctx = withActivity(ctx)
	if err := workflow.ExecuteActivity(ctx, echo, text).Get(ctx, &got); err != nil {
		return "", err
	}
	if err := workflow.ExecuteActivity(ctx, fail, text).Get(ctx, nil); err == nil || !strings.Contains(err.Error(), text) {
		return "", errors.New("활동 오류의 문구를 읽지 못함")
	}
	local := workflow.WithLocalActivityOptions(ctx, workflow.LocalActivityOptions{ScheduleToCloseTimeout: testTimeout, Summary: text})
	if err := workflow.ExecuteLocalActivity(local, echo, text).Get(ctx, &got); err != nil {
		return "", err
	}
	children := workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{Memo: map[string]any{"memo": text}, StaticSummary: text})
	if err := workflow.ExecuteChildWorkflow(children, childWorkflow, text, true).Get(ctx, &got); err != nil {
		return "", err
	}
	if err := workflow.ExecuteChildWorkflow(children, childWorkflow, text, false).Get(ctx, nil); err == nil || !strings.Contains(err.Error(), text) {
		return "", errors.New("자식 오류의 문구를 읽지 못함")
	}
	if err := workflow.SideEffect(ctx, func(workflow.Context) any { return text }).Get(&got); err != nil {
		return "", err
	}
	workflow.GetVersion(ctx, "change", workflow.DefaultVersion, 1)
	if err := workflow.UpsertMemo(ctx, map[string]any{"memo2": text}); err != nil {
		return "", err
	}
	if err := workflow.NewTimerWithOptions(ctx, time.Millisecond, workflow.TimerOptions{Summary: text}).Get(ctx, nil); err != nil {
		return "", err
	}
	return "", workflow.NewContinueAsNewError(ctx, everything, text, false)
}

// collect는 활동 하나를 실행한 뒤 신호를 n개 받아 활동을 거쳐 이어 붙인다.
func collect(ctx workflow.Context, text string, n int) (string, error) {
	ctx = withActivity(ctx)
	var out string
	if err := workflow.ExecuteActivity(ctx, echo, text).Get(ctx, &out); err != nil {
		return "", err
	}
	for range n {
		var v, echoed string
		workflow.GetSignalChannel(ctx, "signal").Receive(ctx, &v)
		if err := workflow.ExecuteActivity(ctx, echo, v).Get(ctx, &echoed); err != nil {
			return "", err
		}
		out += "," + echoed
	}
	return out, nil
}

func waitPending(ctx workflow.Context) (string, error) {
	ctx = withActivity(ctx)
	var out string
	err := workflow.ExecuteActivity(ctx, pending).Get(ctx, &out)
	return out, err
}

type runner struct {
	t *testing.T
	o client.Options
}

func (r runner) dial(c *Codec) client.Client {
	r.t.Helper()
	cl, err := c.Dial(r.t.Context(), os.Getenv, r.o)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(cl.Close)
	return cl
}

// plain은 코덱 없이 연결한다. Temporal에 저장된 그대로를 읽는다.
func (r runner) plain() client.Client {
	r.t.Helper()
	cl, err := client.DialContext(r.t.Context(), r.o)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(cl.Close)
	return cl
}

type role int

const (
	both role = iota
	workflowsOnly
	activitiesOnly
)

// work는 c의 키로 워커를 띄우고 멈추는 함수를 돌려준다.
func (r runner) work(c *Codec, kind role) (stop func()) {
	r.t.Helper()
	w := worker.New(r.dial(c), queue, worker.Options{
		StickyScheduleToStartTimeout: time.Second,
		DisableWorkflowWorker:        kind == activitiesOnly,
		LocalActivityWorkerOnly:      kind == workflowsOnly,
	})
	if kind != activitiesOnly {
		for _, f := range []any{childWorkflow, everything, collect, waitPending} {
			w.RegisterWorkflow(f)
		}
	}
	if kind != workflowsOnly {
		for _, f := range []any{echo, fail, pending} {
			w.RegisterActivity(f)
		}
	}
	if err := w.Start(); err != nil {
		r.t.Fatal(err)
	}
	stopped := false
	stop = func() {
		if !stopped {
			stopped = true
			w.Stop()
			// 캐시는 프로세스에 하나다. 비우지 않으면 다음 워커가 멈춘 워커의 코덱으로 이어서 실행한다.
			worker.PurgeStickyWorkflowCache()
		}
	}
	r.t.Cleanup(stop)
	return stop
}

func (r runner) start(c client.Client, o client.StartWorkflowOptions, f any, args ...any) client.WorkflowRun {
	r.t.Helper()
	o.ID, o.TaskQueue, o.WorkflowExecutionTimeout = "run", queue, 2*testTimeout
	run, err := c.ExecuteWorkflow(r.t.Context(), o, f, args...)
	if err != nil {
		r.t.Fatal(err)
	}
	return run
}

func (r runner) signal(c client.Client, text string) {
	r.t.Helper()
	if err := c.SignalWorkflow(r.t.Context(), "run", "", "signal", text); err != nil {
		r.t.Fatal(err)
	}
}

func (r runner) wantResult(c client.Client, want string) {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(r.t.Context(), testTimeout)
	defer cancel()
	var got string
	if err := c.GetWorkflow(ctx, "run", "").Get(ctx, &got); err != nil || got != want {
		r.t.Fatalf("결과 %q, 오류 %v. 기대값 %q", got, err, want)
	}
}

func (r runner) history(c client.Client, id, run string) *historypb.History {
	r.t.Helper()
	h := &historypb.History{}
	events := c.GetWorkflowHistory(r.t.Context(), id, run, false, enums.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	for events.HasNext() {
		e, err := events.Next()
		if err != nil {
			r.t.Fatal(err)
		}
		h.Events = append(h.Events, e)
	}
	return h
}

// waitEvents는 히스토리에 종류가 kind인 이벤트가 n개 생길 때까지 기다린다.
func (r runner) waitEvents(c client.Client, kind enums.EventType, n int) {
	r.t.Helper()
	r.wait(kind.String(), func() bool {
		found := 0
		for _, e := range r.history(c, "run", "").Events {
			if e.EventType == kind {
				found++
			}
		}
		return found >= n
	})
}

func (r runner) wait(what string, done func() bool) {
	r.t.Helper()
	for deadline := time.Now().Add(testTimeout); !done(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			r.t.Fatalf("%s 안에 일어나지 않음: %s", testTimeout, what)
		}
	}
}

func (r runner) describe(c client.Client, run string) *workflowservice.DescribeWorkflowExecutionResponse {
	r.t.Helper()
	d, err := c.DescribeWorkflow(r.t.Context(), "run", run)
	if err != nil {
		r.t.Fatal(err)
	}
	return d.RawResponse
}

// wantRunning은 실행이 끝나지 않고 남아 있는지 본다.
func (r runner) wantRunning(c client.Client) {
	r.t.Helper()
	if got := r.describe(c, "").WorkflowExecutionInfo.Status; got != enums.WORKFLOW_EXECUTION_STATUS_RUNNING {
		r.t.Fatalf("실행 상태 %v, 기대값은 Running", got)
	}
}

// payloads는 검색 속성을 뺀 모든 페이로드를 돌려준다.
func payloads(t *testing.T, m proto.Message) []*commonpb.Payload {
	t.Helper()
	var all []*commonpb.Payload
	err := proxy.VisitPayloads(t.Context(), m, proxy.VisitPayloadsOptions{
		SkipSearchAttributes: true,
		Visitor: func(_ *proxy.VisitPayloadsContext, p []*commonpb.Payload) ([]*commonpb.Payload, error) {
			all = append(all, p...)
			return p, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return all
}

func TestHistoryIsCiphertext(t *testing.T) {
	r := runner{t, testenv.TemporalOptions(t)}
	c := load(t, "a")
	cl, plain := r.dial(c), r.plain()
	r.work(c, both)
	run := r.start(cl, client.StartWorkflowOptions{
		Memo: map[string]any{"memo": marker}, StaticSummary: marker, StaticDetails: marker,
	}, everything, marker, true)
	first := run.GetRunID()
	r.signal(cl, marker)
	handle, err := cl.UpdateWorkflow(t.Context(), client.UpdateWorkflowOptions{
		WorkflowID: "run", UpdateName: "update", Args: []any{marker}, WaitForStage: client.WorkflowUpdateStageCompleted,
	})
	if err != nil {
		t.Fatal(err)
	}
	var updated string
	if err := handle.Get(t.Context(), &updated); err != nil || updated != marker {
		t.Fatalf("업데이트 결과 %q, 오류 %v", updated, err)
	}
	r.wantResult(cl, marker)

	check := func(name string, m proto.Message) {
		t.Helper()
		found := payloads(t, m)
		if len(found) == 0 {
			t.Errorf("%s: 페이로드가 없음", name)
		}
		for _, p := range found {
			if got := string(p.GetMetadata()["encoding"]); got != "binary/aes256gcm-v1" {
				t.Errorf("%s: 암호문이 아닌 페이로드 %q: %s", name, got, p.GetData())
			}
		}
		b, err := protojson.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), marker) {
			t.Errorf("%s: 평문이 있음\n%s", name, b)
		}
	}
	history := r.history(plain, "run", first)
	check("첫 실행", history)
	check("이어진 실행", r.history(plain, "run", ""))
	children, failures := 0, 0
	for _, e := range history.Events {
		if a := e.GetChildWorkflowExecutionStartedEventAttributes(); a != nil {
			children++
			check("자식", r.history(plain, a.WorkflowExecution.WorkflowId, a.WorkflowExecution.RunId))
		}
		if f := e.GetActivityTaskFailedEventAttributes().GetFailure(); f != nil {
			failures++
			if f.Message != "Encoded failure" || f.EncodedAttributes == nil {
				t.Errorf("활동 오류가 암호화되지 않음: %v", f)
			}
		}
	}
	if children != 2 || failures != 1 {
		t.Errorf("자식 %d개, 활동 실패 %d건. 기대값 2와 1", children, failures)
	}
	check("실행 정보", r.describe(plain, first))
}

func TestRotation_ReplaysHistory(t *testing.T) {
	r := runner{t, testenv.TemporalOptions(t)}
	stage0, stage1, stage2 := load(t, "old"), load(t, "old", "new"), load(t, "new", "old")
	plain := r.plain()

	stop := r.work(stage0, both)
	r.start(r.dial(stage0), client.StartWorkflowOptions{}, collect, "0", 2)
	r.waitEvents(plain, enums.EVENT_TYPE_ACTIVITY_TASK_COMPLETED, 1)
	stop()

	stop = r.work(stage1, both)
	r.signal(r.dial(stage1), "1")
	r.waitEvents(plain, enums.EVENT_TYPE_ACTIVITY_TASK_COMPLETED, 2)
	stop()

	r.work(stage2, both)
	cl := r.dial(stage2)
	r.signal(cl, "2")
	r.wantResult(cl, "0,1,2")

	history := r.history(plain, "run", "")
	var ids []string
	for _, p := range payloads(t, history) {
		ids = append(ids, string(p.Metadata[MetadataKeyID]))
	}
	slices.Sort(ids)
	if got := slices.Compact(ids); !slices.Equal(got, []string{"new", "old"}) {
		t.Fatalf("히스토리의 키 id %q, 기대값은 new와 old", got)
	}

	replay := func(c *Codec) error {
		replayer, err := worker.NewWorkflowReplayerWithOptions(worker.WorkflowReplayerOptions{
			DataConverter: c.DataConverter(), FailureConverter: c.FailureConverter(),
		})
		if err != nil {
			t.Fatal(err)
		}
		replayer.RegisterWorkflow(collect)
		return replayer.ReplayWorkflowHistory(nil, proto.CloneOf(history))
	}
	if err := replay(stage2); err != nil {
		t.Errorf("2단계 키의 재생 오류 %v", err)
	}
	if err := replay(load(t, "new")); !isUnknownKey(err) {
		t.Errorf("새 키만의 재생 오류 %v, 기대값은 *UnknownKeyError", err)
	}
}

func TestUndecodableResult_KeepsWorkflowOpen(t *testing.T) {
	r := runner{t, testenv.TemporalOptions(t)}
	c := load(t, "a")
	r.work(c, both)
	run := r.start(r.dial(c), client.StartWorkflowOptions{}, waitPending)
	plain := r.plain()
	var id string
	r.wait("활동 시작", func() bool {
		for _, a := range r.describe(plain, "").PendingActivities {
			if a.State == enums.PENDING_ACTIVITY_STATE_STARTED {
				id = a.ActivityId
			}
		}
		return id != ""
	})
	if err := plain.CompleteActivityByID(t.Context(), r.o.Namespace, "run", run.GetRunID(), id, "평문", nil); err != nil {
		t.Fatal(err)
	}
	r.waitEvents(plain, enums.EVENT_TYPE_WORKFLOW_TASK_FAILED, 1)
	r.wantRunning(plain)
}

func TestUnknownKey_WorkflowResumes(t *testing.T) {
	old, rotated := load(t, "old"), load(t, "new", "old")

	t.Run("활동 결과", func(t *testing.T) {
		r := runner{t, testenv.TemporalOptions(t)}
		plain := r.plain()
		stop := r.work(old, workflowsOnly)
		r.work(rotated, activitiesOnly)
		cl := r.dial(old)
		r.start(cl, client.StartWorkflowOptions{}, collect, "값", 0)
		r.waitEvents(plain, enums.EVENT_TYPE_WORKFLOW_TASK_FAILED, 1)
		r.wantRunning(plain)
		stop()
		r.work(rotated, workflowsOnly)
		r.wantResult(r.dial(rotated), "값")
	})

	t.Run("활동 인자", func(t *testing.T) {
		r := runner{t, testenv.TemporalOptions(t)}
		plain := r.plain()
		r.work(rotated, workflowsOnly)
		stop := r.work(old, activitiesOnly)
		cl := r.dial(rotated)
		r.start(cl, client.StartWorkflowOptions{}, collect, "값", 0)
		r.wait("활동 재시도", func() bool {
			activities := r.describe(plain, "").PendingActivities
			return len(activities) == 1 && activities[0].Attempt >= 2
		})
		r.wantRunning(plain)
		stop()
		r.work(rotated, activitiesOnly)
		r.wantResult(cl, "값")
	})
}

func TestUnknownKey_SignalSurvives(t *testing.T) {
	r := runner{t, testenv.TemporalOptions(t)}
	old, rotated := load(t, "old"), load(t, "new", "old")
	plain := r.plain()
	stop := r.work(old, both)
	r.start(r.dial(old), client.StartWorkflowOptions{}, collect, "시작", 1)
	r.waitEvents(plain, enums.EVENT_TYPE_ACTIVITY_TASK_COMPLETED, 1)

	cl := r.dial(rotated)
	r.signal(cl, "승인")
	r.waitEvents(plain, enums.EVENT_TYPE_WORKFLOW_TASK_FAILED, 1)
	r.wantRunning(plain)
	stop()
	r.work(rotated, both)
	r.wantResult(cl, "시작,승인")
}
