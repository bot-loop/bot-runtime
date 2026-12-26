//go:build integration

package schedule

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robfig/cron/v3"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/bot-loop/bot-runtime/botdef"
	"github.com/bot-loop/bot-runtime/budget"
	"github.com/bot-loop/bot-runtime/dispatch"
	"github.com/bot-loop/bot-runtime/internal/testenv"
	"github.com/bot-loop/bot-runtime/task"
)

const (
	botQueue = "core"
	weekly   = "deploy-verify:schedule:weekly-report"
	monthly  = "deploy-verify:schedule:monthly-report"
	wait     = 30 * time.Second
)

const settings = `{
  "slack_apps": {"chat": "A0CHAT", "notify": "A0NOTIFY"},
  "values": {
    "doc_answer_rooms": ["C0DOC"], "code_research_rooms": ["C0CODE"],
    "deploy_config_repositories": ["example-org/deploy"], "deploy_report_room": ["C0REPORT"]
  }
}`

// definitions는 예시 정의를 고쳐 가며 다시 읽는다.
type definitions struct {
	*dispatch.Definitions
	t    *testing.T
	file string // deploy-verify의 bot.yaml
}

func openDefinitions(t *testing.T) definitions {
	t.Helper()
	dir, config := t.TempDir(), filepath.Join(t.TempDir(), "settings.json")
	if err := os.CopyFS(dir, os.DirFS("../examples/bots")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := dispatch.OpenDefinitions(dir, config)
	if err != nil {
		t.Fatal(err)
	}
	return definitions{d, t, filepath.Join(dir, "deploy-verify", "bot.yaml")}
}

func (d definitions) edit(old, replacement string) {
	d.t.Helper()
	data, err := os.ReadFile(d.file)
	if err != nil {
		d.t.Fatal(err)
	}
	if !strings.Contains(string(data), old) {
		d.t.Fatalf("정의에 %q가 없음", old)
	}
	if err := os.WriteFile(d.file, []byte(strings.Replace(string(data), old, replacement, 1)), 0o600); err != nil {
		d.t.Fatal(err)
	}
	if changed, err := d.Reload(); err != nil || !changed {
		d.t.Fatalf("Reload = %v, %v", changed, err)
	}
}

func newScheduler(c client.Client) *Scheduler {
	return New(c, Config{
		Workflow: "run", TaskQueue: func(*botdef.Definition) (string, error) { return botQueue, nil },
		Blocked: func(context.Context, string) bool { return false },
	})
}

func mustSync(t *testing.T, s *Scheduler, d definitions, want Changes) {
	t.Helper()
	got, err := s.Sync(t.Context(), d.Index())
	if err != nil || !slices.Equal(got.Created, want.Created) || !slices.Equal(got.Updated, want.Updated) ||
		!slices.Equal(got.Deleted, want.Deleted) {
		t.Fatalf("Sync = %+v, %v. 기대값 %+v", got, err, want)
	}
}

func describe(t *testing.T, c client.Client, id string) *client.ScheduleDescription {
	t.Helper()
	d, err := c.ScheduleClient().GetHandle(t.Context(), id).Describe(t.Context())
	if err != nil {
		t.Fatalf("%s: %v", id, err)
	}
	return d
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(wait); !ok(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s 안에 %s", wait, what)
		}
	}
}

// listed는 목록에 ids가 모두 보일 때까지 기다린다. 목록은 만든 뒤 늦게 갱신된다.
func listed(t *testing.T, c client.Client, ids ...string) {
	t.Helper()
	eventually(t, "목록에 보이지 않음", func() bool {
		list, err := c.ScheduleClient().List(t.Context(), client.ScheduleListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		missing := slices.Clone(ids)
		for list.HasNext() {
			e, err := list.Next()
			if err != nil {
				t.Fatal(err)
			}
			missing = slices.DeleteFunc(missing, func(id string) bool { return id == e.ID })
		}
		return len(missing) == 0
	})
}

// foreign은 다른 주체의 Schedule을 만들고, 그대로인지 확인하는 함수를 돌려준다.
func foreign(t *testing.T, c client.Client, id string) (check func()) {
	t.Helper()
	_, err := c.ScheduleClient().Create(t.Context(), client.ScheduleOptions{
		ID: id, Spec: client.ScheduleSpec{Intervals: []client.ScheduleIntervalSpec{{Every: 24 * time.Hour}}},
		Action: &client.ScheduleWorkflowAction{ID: id, Workflow: "other", TaskQueue: "other"},
		Memo:   map[string]any{"owner": "other"},
	})
	if err != nil {
		t.Fatal(err)
	}
	before := describe(t, c, id)
	return func() {
		t.Helper()
		after := describe(t, c, id)
		if !reflect.DeepEqual(after.Schedule, before.Schedule) || !after.Info.LastUpdateAt.Equal(before.Info.LastUpdateAt) {
			t.Errorf("다른 주체의 Schedule %s가 바뀜: %+v", id, after.Schedule.Action)
		}
	}
}

func TestSync_AddChangeDelete(t *testing.T) {
	c, d := testenv.Temporal(t), openDefinitions(t)
	s := newScheduler(c)
	checkForeign := foreign(t, c, "nightly-backup")

	mustSync(t, s, d, Changes{Created: []string{weekly}})
	got := describe(t, c, weekly)
	seoul, err := time.LoadLocation("Asia/Seoul")
	if err != nil {
		t.Fatal(err)
	}
	if next := got.Info.NextActionTimes[0].In(seoul); next.Weekday() != time.Monday || next.Hour() != 9 || next.Minute() != 0 {
		t.Errorf("다음 실행 %v, 기대값은 서울의 월요일 9시", next)
	}
	action := got.Schedule.Action.(*client.ScheduleWorkflowAction)
	if action.ID != weekly || action.Workflow != "run" || action.TaskQueue != botQueue || len(action.Args) != 0 {
		t.Errorf("시작할 워크플로 %+v", action)
	}
	if p := *got.Schedule.Policy; p.CatchupWindow != time.Minute || p.Overlap != enums.SCHEDULE_OVERLAP_POLICY_SKIP {
		t.Errorf("skip의 정책 %+v", p)
	}

	mustSync(t, s, d, Changes{}) // 정의가 그대로면 고치지 않는다

	d.edit("cron: \"0 9 * * 1\"\n    timezone: Asia/Seoul\n    missed_run: skip",
		"cron: \"30 7 2 * *\"\n    timezone: UTC\n    missed_run: run_once")
	mustSync(t, s, d, Changes{Updated: []string{weekly}})
	got = describe(t, c, weekly)
	if next := got.Info.NextActionTimes[0].UTC(); next.Day() != 2 || next.Hour() != 7 || next.Minute() != 30 {
		t.Errorf("바꾼 뒤 다음 실행 %v, 기대값은 2일 7시 30분", next)
	}
	if p := *got.Schedule.Policy; p.CatchupWindow != 365*24*time.Hour || p.Overlap != enums.SCHEDULE_OVERLAP_POLICY_SKIP {
		t.Errorf("run_once의 정책 %+v", p)
	}
	mustSync(t, s, d, Changes{})

	listed(t, c, weekly, "nightly-backup")
	d.edit("name: weekly-report", "name: monthly-report")
	mustSync(t, s, d, Changes{Created: []string{monthly}, Deleted: []string{weekly}})

	listed(t, c, monthly)
	d.edit("enabled: true", "enabled: false")
	mustSync(t, s, d, Changes{Deleted: []string{monthly}})
	for _, id := range []string{weekly, monthly} {
		_, err := c.ScheduleClient().GetHandle(t.Context(), id).Describe(t.Context())
		if _, ok := errors.AsType[*serviceerror.NotFound](err); !ok {
			t.Errorf("%s가 남음: %v", id, err)
		}
	}
	checkForeign()
}

// 다른 주체가 같은 이름을 쓰면 그 Schedule을 두고, 나머지 예약은 맞춘다.
func TestSync_SameNameByOthers(t *testing.T) {
	c, d := testenv.Temporal(t), openDefinitions(t)
	checkForeign := foreign(t, c, weekly)
	d.edit("models: []", `  - source: schedule
    name: yearly-report
    cron: "0 9 1 1 *"
    timezone: UTC
    missed_run: skip
models: []`)
	got, err := newScheduler(c).Sync(t.Context(), d.Index())
	if !errors.Is(err, ErrNotManaged) || !strings.Contains(err.Error(), weekly) {
		t.Errorf("오류 %v", err)
	}
	// 이름 순서로 처리하므로 실패한 예약 뒤의 것이 만들어졌는지 본다.
	if !slices.Equal(got.Created, []string{"deploy-verify:schedule:yearly-report"}) {
		t.Errorf("만든 것 %v", got.Created)
	}
	checkForeign()
}

// staleClient의 목록에는 항목이 두 번씩 있다. 두 번째를 지울 때는 이미 없다.
type staleClient struct{ client.Client }

type staleSchedules struct{ client.ScheduleClient }

type staleList struct {
	client.ScheduleListIterator
	again *client.ScheduleListEntry
}

func (c staleClient) ScheduleClient() client.ScheduleClient {
	return staleSchedules{c.Client.ScheduleClient()}
}

func (s staleSchedules) List(ctx context.Context, o client.ScheduleListOptions) (client.ScheduleListIterator, error) {
	list, err := s.ScheduleClient.List(ctx, o)
	return &staleList{ScheduleListIterator: list}, err
}

func (l *staleList) HasNext() bool { return l.again != nil || l.ScheduleListIterator.HasNext() }

func (l *staleList) Next() (e *client.ScheduleListEntry, err error) {
	if e, l.again = l.again, nil; e != nil {
		return e, nil
	}
	l.again, err = l.ScheduleListIterator.Next()
	return l.again, err
}

// 목록이 늦게 갱신되거나 다른 레플리카가 먼저 지워도 오류가 아니다.
func TestSync_AlreadyDeleted(t *testing.T) {
	c, d := testenv.Temporal(t), openDefinitions(t)
	s := newScheduler(staleClient{c})
	mustSync(t, s, d, Changes{Created: []string{weekly}})
	listed(t, c, weekly)
	d.edit("enabled: true", "enabled: false")
	mustSync(t, s, d, Changes{Deleted: []string{weekly}})
}

func TestSync_KeepsPaused(t *testing.T) {
	c, d := testenv.Temporal(t), openDefinitions(t)
	s := newScheduler(c)
	mustSync(t, s, d, Changes{Created: []string{weekly}})
	if err := c.ScheduleClient().GetHandle(t.Context(), weekly).Pause(t.Context(), client.SchedulePauseOptions{Note: "점검"}); err != nil {
		t.Fatal(err)
	}
	mustSync(t, s, d, Changes{})
	d.edit("0 9 * * 1", "0 8 * * 1")
	mustSync(t, s, d, Changes{Updated: []string{weekly}})
	if state := describe(t, c, weekly).Schedule.State; !state.Paused || state.Note != "점검" {
		t.Errorf("멈춘 상태 %+v", state)
	}
}

// Temporal이 계산한 실행 시각이 botdef.Lint가 쓰는 해석기와 같다.
func TestSync_SameTimesAsCron(t *testing.T) {
	c := testenv.Temporal(t)
	s := newScheduler(c)
	for i, expression := range []string{
		"*/7 * * * *", "5/10 3 * * *", "0 9 * JAN-MAR MON-FRI", "0 9 1 * 1", "0 9 */2 * 1", "15 10 31 * *", "0 0 29 2 *",
	} {
		id := "cron-" + string(rune('a'+i))
		def := dispatch.Schedule{Bot: &botdef.Definition{ID: id}, Trigger: botdef.Trigger{
			Name: "x", Cron: expression, Timezone: "Asia/Seoul", MissedRun: "skip",
		}}
		if err := s.put(t.Context(), id, def, new(Changes)); err != nil {
			t.Fatal(err)
		}
		parsed, err := cron.ParseStandard("TZ=Asia/Seoul " + expression)
		if err != nil {
			t.Fatal(err)
		}
		times := describe(t, c, id).Info.NextActionTimes
		if len(times) < 5 {
			t.Errorf("%s: 다음 실행이 %d개", expression, len(times))
			continue
		}
		for next, at := range times[1:] {
			if want := parsed.Next(times[next]); !at.Equal(want) {
				t.Errorf("%s: %v 다음이 %v, 기대값 %v", expression, times[next], at, want)
			}
		}
	}
}

func run(ctx workflow.Context, again bool) (task.Task, error) {
	if again {
		return task.Task{}, workflow.NewContinueAsNewError(ctx, run, false)
	}
	return Task(ctx)
}

// runChild는 워커가 예약 표시를 지어내 자식에 적은 경우다.
func runChild(ctx workflow.Context, id string) (task.Task, error) {
	ctx = workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{TypedSearchAttributes: scheduledBy(id, workflow.Now(ctx))})
	var t task.Task
	err := workflow.ExecuteChildWorkflow(ctx, run, false).Get(ctx, &t)
	return t, err
}

func scheduledBy(id string, at time.Time) temporal.SearchAttributes {
	return temporal.NewSearchAttributes(
		temporal.NewSearchAttributeKeyKeyword("TemporalScheduledById").ValueSet(id),
		temporal.NewSearchAttributeKeyTime("TemporalScheduledStartTime").ValueSet(at),
	)
}

func startWorkers(t *testing.T, c client.Client, s *Scheduler) {
	t.Helper()
	bots, dispatcher := worker.New(c, botQueue, worker.Options{}), worker.New(c, TaskQueue, worker.Options{})
	bots.RegisterWorkflow(run)
	bots.RegisterWorkflow(runChild)
	s.Register(dispatcher)
	for _, w := range []worker.Worker{bots, dispatcher} {
		if err := w.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(w.Stop)
	}
}

func TestTask(t *testing.T) {
	c, d := testenv.Temporal(t), openDefinitions(t)
	s := newScheduler(c)
	startWorkers(t, c, s)
	mustSync(t, s, d, Changes{Created: []string{weekly}})

	// 지난 월요일의 실행을 다시 시작한다. 예약 시각과 시작 시각이 달라야 둘을 바꿔 쓴 것을 찾는다.
	now := time.Now().UTC()
	err := c.ScheduleClient().GetHandle(t.Context(), weekly).Backfill(t.Context(), client.ScheduleBackfillOptions{
		Backfill: []client.ScheduleBackfill{{Start: now.AddDate(0, 0, -7), End: now, Overlap: enums.SCHEDULE_OVERLAP_POLICY_SKIP}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var started client.ScheduleActionResult
	eventually(t, "예약이 시작하지 않음", func() bool {
		recent := describe(t, c, weekly).Info.RecentActions
		if len(recent) > 0 {
			started = recent[0]
		}
		return len(recent) > 0
	})
	execution := started.StartWorkflowResult
	var got task.Task
	if err := c.GetWorkflow(t.Context(), execution.WorkflowID, execution.FirstExecutionRunID).Get(t.Context(), &got); err != nil {
		t.Fatal(err)
	}
	at := started.ScheduleTime.UTC()
	if at.Weekday() != time.Monday || at.Hour() != 0 {
		t.Fatalf("예약 시각 %v", at)
	}
	version, err := botdef.Version(filepath.Dir(d.file))
	if err != nil {
		t.Fatal(err)
	}
	if got.TaskID != weekly+":"+at.Format(time.RFC3339) || !got.EventRef.ReceivedAt.Equal(at) || got.BotVersion != version {
		t.Errorf("작업 %s, 받은 시각 %v, 버전 %s", got.TaskID, got.EventRef.ReceivedAt, got.BotVersion)
	}
	if got.Trigger != task.TriggerSchedule || got.OnBehalfOf != "" || got.ReplyTo == nil || got.ReplyTo.Channel != "C0REPORT" {
		t.Errorf("trigger %q, 요청자 %q, 게시할 자리 %+v", got.Trigger, got.OnBehalfOf, got.ReplyTo)
	}
	// 기한은 예약 시각이 아니라 시작한 때부터 센다. 늦게 따라잡은 실행이 바로 만료되지 않는다.
	if want := now.Add(dispatch.MaxWait + 15*time.Minute); got.Deadline.Sub(want).Abs() > time.Minute {
		t.Errorf("기한 %v, 기대값은 %v에서 1분 안", got.Deadline, want)
	}
}

// 예약 이름을 적어도 Schedule이 시작한 실행이 아니면 작업을 주지 않는다.
func TestTask_OnlyScheduled(t *testing.T) {
	c, d := testenv.Temporal(t), openDefinitions(t)
	s := newScheduler(c)
	startWorkers(t, c, s)
	mustSync(t, s, d, Changes{Created: []string{weekly}})
	for name, start := range map[string]struct {
		workflow   any
		args       []any
		attributes temporal.SearchAttributes
	}{
		"예약 표시 없음":        {run, []any{false}, temporal.SearchAttributes{}},
		"Continue-As-New": {run, []any{true}, scheduledBy(weekly, time.Now())},
		"자식 워크플로":         {runChild, []any{weekly}, temporal.SearchAttributes{}},
	} {
		t.Run(name, func(t *testing.T) {
			r, err := c.ExecuteWorkflow(t.Context(), client.StartWorkflowOptions{
				TaskQueue: botQueue, TypedSearchAttributes: start.attributes, WorkflowExecutionTimeout: wait,
			}, start.workflow, start.args...)
			if err != nil {
				t.Fatal(err)
			}
			err = r.Get(t.Context(), nil)
			if failure, ok := errors.AsType[*temporal.ApplicationError](err); !ok || failure.Type() != "not_scheduled" {
				t.Errorf("오류 %v, 기대값 not_scheduled", err)
			}
		})
	}
}

// Temporal이 시작한 예약 실행도 차단된 봇이면 작업을 받지 못한다.
func TestTask_Blocked(t *testing.T) {
	c, d := testenv.Temporal(t), openDefinitions(t)
	s := newScheduler(c)
	s.config.Blocked = func(_ context.Context, botID string) bool { return botID == "deploy-verify" }
	startWorkers(t, c, s)
	mustSync(t, s, d, Changes{Created: []string{weekly}})
	if err := c.ScheduleClient().GetHandle(t.Context(), weekly).Trigger(t.Context(), client.ScheduleTriggerOptions{}); err != nil {
		t.Fatal(err)
	}
	var id string
	eventually(t, "예약이 시작하지 않음", func() bool {
		if recent := describe(t, c, weekly).Info.RecentActions; len(recent) > 0 {
			id = recent[0].StartWorkflowResult.WorkflowID
		}
		return id != ""
	})
	err := c.GetWorkflow(t.Context(), id, "").Get(t.Context(), nil)
	if failure, ok := errors.AsType[*temporal.ApplicationError](err); !ok || failure.Type() != budget.Blocked {
		t.Errorf("오류 %v, 기대값 %s", err, budget.Blocked)
	}
}
