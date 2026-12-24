package tally

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"

	commonpb "go.temporal.io/api/common/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"

	"github.com/bot-loop/bot-record/reconcile"

	"github.com/bot-loop/bot-runtime/botdef"
)

func day(t *testing.T, label string) reconcile.Day {
	t.Helper()
	d, err := reconcile.ParseDay(label)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// 기대 목록은 정의 목록과 한 줄씩 맞는다. 예시 정의의 weekly-report는 월요일 09:00 KST라 UTC로 월요일 0시다.
func TestExpect_MatchesDefinitions(t *testing.T) {
	defs, invalid, err := botdef.Lint("../../examples/bots")
	if err != nil || len(invalid) > 0 {
		t.Fatal(err, invalid)
	}
	for label, weekly := range map[string]int{"2026-12-20": 0, "2026-12-21": 1, "2026-12-22": 0} {
		expect, err := Expect(defs, day(t, label))
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]int{}
		for _, e := range expect {
			got[e.Bot] = e.MinRuns
		}
		want := map[string]int{"gateway-slack": 0, "gateway-github": 0, "gateway-jira": 0, "code-research": 0, "doc-answer": 0, "deploy-verify": weekly}
		if len(expect) != len(want) || !maps.Equal(got, want) {
			t.Errorf("%s: %v, 기대값 %v", label, expect, want)
		}
	}
}

func TestExpect_ScheduledRuns(t *testing.T) {
	for name, c := range map[string]struct {
		edit func(*botdef.Definition)
		day  string
		want int
	}{
		"하루의 시작을 셈":   {func(d *botdef.Definition) { d.Triggers[0].Cron = "0 0 * * *" }, "2026-12-22", 1},
		"다음 날은 세지 않음": {func(d *botdef.Definition) { d.Triggers[0].Cron = "0 */6 * * *" }, "2026-12-22", 4},
		"꺼진 정의":       {func(d *botdef.Definition) { d.Enabled = false }, "2026-12-22", 0},
		"GitHub Actions에서 도는 봇": {func(d *botdef.Definition) {
			d.Kind, d.External = "external", &botdef.External{RunsOn: "github_actions"}
		}, "2026-12-22", 0},
		"서머타임으로 없는 시각": {func(d *botdef.Definition) {
			d.Triggers[0].Cron, d.Triggers[0].Timezone = "30 2 * * *", "America/New_York"
		}, "2026-03-08", 0},
	} {
		def := &botdef.Definition{ID: "a", Owner: "o", Tier: "domain", Kind: "handler", Enabled: true,
			Triggers: []botdef.Trigger{{Source: "schedule", Cron: "0 9 * * *", Timezone: "UTC"}}}
		c.edit(def)
		expect, err := Expect([]*botdef.Definition{def}, day(t, c.day))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := expect[len(expect)-1]; got.Bot != "a" || got.MinRuns != c.want {
			t.Errorf("%s: %+v, 기대값 %d", name, got, c.want)
		}
	}
}

type pages []string // 페이지마다 쉼표로 이은 워크플로 ID

func (p pages) ListWorkflow(_ context.Context, r *workflowservice.ListWorkflowExecutionsRequest) (*workflowservice.ListWorkflowExecutionsResponse, error) {
	for _, want := range []string{`WorkflowType = "task.v1"`, `StartTime >= "2026-12-22T00:00:00Z"`, `StartTime < "2026-12-23T00:00:00Z"`,
		`ExecutionStatus != "Running"`, `ExecutionStatus != "ContinuedAsNew"`} {
		if !strings.Contains(r.Query, want) {
			return nil, errors.New(r.Query)
		}
	}
	at := len(r.NextPageToken)
	if at == len(p) {
		return nil, errors.New("끊김")
	}
	out := &workflowservice.ListWorkflowExecutionsResponse{}
	for id := range strings.SplitSeq(p[at], ",") {
		out.Executions = append(out.Executions, &workflowpb.WorkflowExecutionInfo{Execution: &commonpb.WorkflowExecution{WorkflowId: id}})
	}
	if at+1 < len(p) || p[at] == "a:slack:끊김" {
		out.NextPageToken = make([]byte, at+1)
	}
	return out, nil
}

func TestRuns_CountsEveryPage(t *testing.T) {
	got, err := Runs{pages{"a:slack:1,a:schedule:daily-2026-12-22T00:00:00Z", "a-b:github:d:1"}}.CountCalls(t.Context(), day(t, "2026-12-22"))
	if want := map[string]int{"a": 2, "a-b": 1}; err != nil || !maps.Equal(got, want) {
		t.Errorf("실행 수 %v, %v. 기대값 %v", got, err, want)
	}
	if got, err := (Runs{pages{"a:slack:끊김"}}).CountCalls(t.Context(), day(t, "2026-12-22")); err == nil {
		t.Errorf("다음 페이지를 읽지 못했는데 %v를 돌려줌", got)
	}
}

type counted struct {
	runs map[string]int
	err  error
}

func (c counted) CountCalls(context.Context, reconcile.Day) (map[string]int, error) {
	return c.runs, c.err
}

func TestCalls_SumsAndFailsTogether(t *testing.T) {
	a, b := counted{runs: map[string]int{"a": 1}}, counted{runs: map[string]int{"a": 2, "b": 1}}
	if got, err := (Calls{a, b}).CountCalls(t.Context(), day(t, "2026-12-22")); err != nil || !maps.Equal(got, map[string]int{"a": 3, "b": 1}) {
		t.Errorf("합 %v, %v", got, err)
	}
	if got, err := (Calls{a, counted{err: errors.New("끊김")}}).CountCalls(t.Context(), day(t, "2026-12-22")); err == nil || got != nil {
		t.Errorf("한 곳을 세지 못했는데 %v, %v", got, err)
	}
}
