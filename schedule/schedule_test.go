package schedule

import (
	"reflect"
	"strings"
	"testing"

	"go.temporal.io/sdk/client"

	"github.com/bot-loop/bot-runtime/botdef"
	"github.com/bot-loop/bot-runtime/dispatch"
)

func TestCalendars(t *testing.T) {
	one := func(from, to int) client.ScheduleRange { return client.ScheduleRange{Start: from, End: to, Step: 1} }
	calendar := func(minute, hour, dom, month, dow []client.ScheduleRange, cron string) client.ScheduleCalendarSpec {
		return client.ScheduleCalendarSpec{
			Second: []client.ScheduleRange{one(0, 0)}, Minute: minute, Hour: hour,
			DayOfMonth: dom, Month: month, DayOfWeek: dow, Year: []client.ScheduleRange{}, Comment: cron,
		}
	}
	type r = []client.ScheduleRange
	zero, nine, doms, months, dows := r{one(0, 0)}, r{one(9, 9)}, r{one(1, 31)}, r{one(1, 12)}, r{one(0, 6)}
	cases := map[string][]client.ScheduleCalendarSpec{
		"0 9 * * MON-FRI": {calendar(zero, nine, doms, months, r{one(1, 5)}, "0 9 * * MON-FRI")},
		"*/20 9 1 * *":    {calendar(r{one(0, 0), one(20, 20), one(40, 40)}, nine, r{one(1, 1)}, months, dows, "*/20 9 1 * *")},
		"0 9 1,31 2 0,6": { // 날짜나 요일 중 하나만 맞아도 실행한다
			calendar(zero, nine, r{one(1, 1), one(31, 31)}, r{one(2, 2)}, dows, "0 9 1,31 2 0,6"),
			calendar(zero, nine, doms, r{one(2, 2)}, r{one(0, 0), one(6, 6)}, "0 9 1,31 2 0,6"),
		},
	}
	for cron, want := range cases {
		if got, err := calendars(cron); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, %v\n기대값 %+v", cron, got, err, want)
		}
	}
	for cron, want := range map[string]string{"99 * * * *": "99", "@every 1h": "5필드가 아님"} {
		if _, err := calendars(cron); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: 오류 %v, 기대값 %q", cron, err, want)
		}
	}
}

// 예약이 시작할 큐는 정의의 규칙으로 정하고, 정하지 못하면 Schedule을 만들지 않는다.
func TestBuild_Queue(t *testing.T) {
	s := New(nil, Config{Workflow: "run", TaskQueue: (*botdef.Definition).Queue})
	build := func(bot *botdef.Definition) (client.Schedule, error) {
		return s.build("id", dispatch.Schedule{Bot: bot, Trigger: botdef.Trigger{Cron: "0 9 * * *", Timezone: "UTC", MissedRun: "skip"}})
	}
	got, err := build(&botdef.Definition{ID: "a", Kind: "handler", Tier: "domain", Owner: "docs-team"})
	if err != nil {
		t.Fatal(err)
	}
	if queue := got.Action.(*client.ScheduleWorkflowAction).TaskQueue; queue != "domain-docs-team" {
		t.Errorf("큐 %q", queue)
	}
	for want, bot := range map[string]*botdef.Definition{
		"작업 큐를 정하는 규칙이 없음": {ID: "b", Kind: "unknown"},
		"작업 큐가 없는 봇 c":     {ID: "c", Kind: "external", External: &botdef.External{RunsOn: "github_actions"}},
	} {
		if _, err := build(bot); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("오류 %v, 기대값 %q", err, want)
		}
	}
}
