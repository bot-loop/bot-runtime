// Package schedule은 정의의 schedule 트리거를 Temporal Schedule로 맞추고 예약 실행의 작업을 만든다.
package schedule

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"

	"github.com/bot-loop/bot-runtime/botdef"
	"github.com/bot-loop/bot-runtime/dispatch"
)

// memoKey가 메모에 있는 Schedule만 고치고 지운다. 값은 Payload Codec이 암호화하므로 키 이름만 본다.
const memoKey = "bot-runtime-schedule"

// 정의의 missed_run마다 늦게라도 시작할 수 있는 시간이다. 측정값이 아닌 설계 값이다.
var catchupWindow = map[string]time.Duration{
	"skip":     time.Minute, // 서버가 잠깐 밀린 실행까지 놓친 것으로 보지 않는다
	"run_once": 365 * 24 * time.Hour,
}

// ErrNotManaged는 같은 이름의 Schedule을 다른 주체가 만들었을 때의 오류다.
var ErrNotManaged = errors.New("schedule: 이 도구가 만들지 않은 Schedule이 같은 이름을 씀")

// Config는 예약이 시작할 워크플로다.
type Config struct {
	Workflow  string                                       // 워크플로 타입 이름
	TaskQueue func(*botdef.Definition) (string, error)     // (*botdef.Definition).Queue
	Blocked   func(ctx context.Context, botID string) bool // (*dispatch.Blocks).StartBlocked
}

// Scheduler는 정의를 원본으로 Schedule을 맞추고, 예약 실행의 첫 활동을 맡는다.
type Scheduler struct {
	client client.Client
	config Config

	mu      sync.RWMutex
	current map[string]dispatch.Schedule // Schedule ID → 마지막으로 받은 정의
}

// New는 c의 네임스페이스에 있는 Schedule을 다루는 Scheduler를 만든다.
func New(c client.Client, config Config) *Scheduler {
	return &Scheduler{client: c, config: config}
}

// Changes는 Sync가 만들고 고치고 지운 Schedule의 ID다.
type Changes struct{ Created, Updated, Deleted []string }

// Sync는 x의 예약과 같아지도록 Schedule을 만들고 고치고 지운다.
// 하나가 실패해도 나머지를 계속하고 오류를 모아 돌려준다. 목록이 늦게 갱신되므로 정의가 그대로여도 주기적으로 부른다.
func (s *Scheduler) Sync(ctx context.Context, x *dispatch.Index) (Changes, error) {
	want := map[string]dispatch.Schedule{}
	for _, d := range x.Schedules() {
		want[scheduleID(d)] = d
	}
	// 새 Schedule이 시작한 실행이 곧바로 정의를 찾을 수 있어야 한다.
	s.mu.Lock()
	s.current = want
	s.mu.Unlock()

	var done Changes
	var errs []error
	for _, id := range slices.Sorted(maps.Keys(want)) {
		if err := s.put(ctx, id, want[id], &done); err != nil {
			errs = append(errs, fmt.Errorf("schedule: %s: %w", id, err))
		}
	}
	if err := s.prune(ctx, want, &done); err != nil {
		errs = append(errs, err)
	}
	return done, errors.Join(errs...)
}

// put은 Schedule 하나를 만들거나, 정의와 다를 때만 고친다.
// 같은 값으로 고쳐도 Temporal은 고친 시각보다 앞선 실행을 따라잡지 않아 놓친 실행이 사라진다.
func (s *Scheduler) put(ctx context.Context, id string, d dispatch.Schedule, done *Changes) error {
	want, err := s.build(id, d)
	if err != nil {
		return err
	}
	changed := false
	err = s.client.ScheduleClient().GetHandle(ctx, id).Update(ctx, client.ScheduleUpdateOptions{
		DoUpdate: func(in client.ScheduleUpdateInput) (*client.ScheduleUpdate, error) {
			if _, ok := in.Description.Memo.GetFields()[memoKey]; !ok {
				return nil, ErrNotManaged
			}
			got := in.Description.Schedule
			if same(got, want) {
				return nil, temporal.ErrSkipScheduleUpdate
			}
			changed = true
			want.State = got.State // 운영자가 멈춘 예약을 다시 켜지 않는다
			return &client.ScheduleUpdate{Schedule: &want}, nil
		},
	})
	if _, missing := errors.AsType[*serviceerror.NotFound](err); missing {
		_, err = s.client.ScheduleClient().Create(ctx, client.ScheduleOptions{
			ID: id, Spec: *want.Spec, Action: want.Action,
			Overlap: want.Policy.Overlap, CatchupWindow: want.Policy.CatchupWindow,
			Memo: map[string]any{memoKey: true},
		})
		if err == nil {
			done.Created = append(done.Created, id)
		}
		return err
	}
	if err == nil && changed {
		done.Updated = append(done.Updated, id)
	}
	return err
}

// prune은 이 도구가 만든 Schedule 가운데 want에 없는 것을 지운다.
func (s *Scheduler) prune(ctx context.Context, want map[string]dispatch.Schedule, done *Changes) error {
	list, err := s.client.ScheduleClient().List(ctx, client.ScheduleListOptions{})
	if err != nil {
		return fmt.Errorf("schedule: 목록: %w", err)
	}
	var errs []error
	for list.HasNext() {
		e, err := list.Next()
		if err != nil {
			errs = append(errs, fmt.Errorf("schedule: 목록: %w", err))
			break
		}
		_, managed := e.Memo.GetFields()[memoKey]
		if _, ok := want[e.ID]; ok || !managed {
			continue
		}
		err = s.client.ScheduleClient().GetHandle(ctx, e.ID).Delete(ctx)
		if _, gone := errors.AsType[*serviceerror.NotFound](err); gone { // 목록에는 지운 뒤에도 잠시 남는다
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("schedule: %s 삭제: %w", e.ID, err))
			continue
		}
		done.Deleted = append(done.Deleted, e.ID)
	}
	return errors.Join(errs...)
}

// scheduleID는 Schedule의 ID이자 워크플로 ID의 앞부분이다. Temporal이 뒤에 예약 시각을 붙인다.
func scheduleID(d dispatch.Schedule) string { return d.Bot.ID + ":schedule:" + d.Trigger.Name }

func (s *Scheduler) build(id string, d dispatch.Schedule) (client.Schedule, error) {
	calendars, err := calendars(d.Trigger.Cron)
	if err != nil {
		return client.Schedule{}, err
	}
	window, ok := catchupWindow[d.Trigger.MissedRun]
	if !ok {
		return client.Schedule{}, fmt.Errorf("모르는 missed_run %q", d.Trigger.MissedRun)
	}
	queue, err := s.config.TaskQueue(d.Bot)
	if err != nil {
		return client.Schedule{}, err
	}
	if queue == "" { // GitHub Actions에서 도는 봇
		return client.Schedule{}, fmt.Errorf("작업 큐가 없는 봇 %s", d.Bot.ID)
	}
	// same이 비교하도록, 쓰지 않는 값은 SDK가 돌려주는 모양대로 nil이 아닌 빈 값을 적는다.
	return client.Schedule{
		Spec: &client.ScheduleSpec{
			Calendars: calendars, TimeZoneName: d.Trigger.Timezone,
			Intervals: []client.ScheduleIntervalSpec{}, Skip: []client.ScheduleCalendarSpec{},
		},
		Action: &client.ScheduleWorkflowAction{
			ID: id, Workflow: s.config.Workflow, TaskQueue: queue,
			Args: []any{}, // 작업은 시작한 뒤 Task가 만든다
			Memo: map[string]any{}, TypedSearchAttributes: temporal.NewSearchAttributes(),
			UntypedSearchAttributes: map[string]*commonpb.Payload{},
		},
		// 여러 번 놓쳤을 때 SKIP이 첫 실행만 시작하고 나머지를 버려 한 번만 따라잡는다.
		Policy: &client.SchedulePolicies{Overlap: enums.SCHEDULE_OVERLAP_POLICY_SKIP, CatchupWindow: window},
	}, nil
}

// same은 멈춤 상태를 뺀 모든 값이 같은지 본다. 화면에서 사람이 고친 값도 다른 것으로 본다.
func same(got, want client.Schedule) bool {
	got.State = nil
	return reflect.DeepEqual(got, want)
}

// calendars는 cron을 botdef.Lint와 같은 해석기로 읽어 Temporal의 달력 조건으로 바꾼다.
// Temporal의 cron 문자열은 날짜와 요일을 함께 적으면 둘 다 맞는 날만 실행해서 cron과 다르다.
func calendars(expression string) ([]client.ScheduleCalendarSpec, error) {
	parsed, err := cron.ParseStandard(expression)
	if err != nil {
		return nil, err
	}
	c, ok := parsed.(*cron.SpecSchedule)
	if !ok {
		return nil, fmt.Errorf("cron %q가 5필드가 아님", expression)
	}
	const star = 1 << 63 // 해석기가 *를 적은 필드에 켜는 비트
	calendar := func(dom, dow uint64) client.ScheduleCalendarSpec {
		return client.ScheduleCalendarSpec{
			Second: ranges(c.Second, 59), Minute: ranges(c.Minute, 59), Hour: ranges(c.Hour, 23),
			DayOfMonth: ranges(dom, 31), Month: ranges(c.Month, 12), DayOfWeek: ranges(dow, 6),
			Year: []client.ScheduleRange{}, Comment: expression,
		}
	}
	if c.Dom&star != 0 || c.Dow&star != 0 {
		return []client.ScheduleCalendarSpec{calendar(c.Dom, c.Dow)}, nil
	}
	const everyDay = 1<<32 - 2 // 1일부터 31일
	const everyWeekday = 1<<7 - 1
	return []client.ScheduleCalendarSpec{calendar(c.Dom, everyWeekday), calendar(everyDay, c.Dow)}, nil
}

// ranges는 0부터 last까지 켜진 비트를 이어진 구간으로 묶는다.
func ranges(bits uint64, last int) []client.ScheduleRange {
	var out []client.ScheduleRange
	for v := 0; v <= last; v++ {
		if bits&(1<<v) == 0 {
			continue
		}
		if n := len(out); n > 0 && out[n-1].End == v-1 {
			out[n-1].End = v
			continue
		}
		out = append(out, client.ScheduleRange{Start: v, End: v, Step: 1})
	}
	return out
}
