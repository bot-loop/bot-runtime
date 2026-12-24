// Package tally는 일일 대사의 기대 목록과 실행 수를 만든다. 계약은 docs/design/tasks/rt-record.md.
package tally

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
	"go.temporal.io/api/workflowservice/v1"

	"github.com/bot-loop/bot-record/reconcile"

	"github.com/bot-loop/bot-runtime/botdef"
	"github.com/bot-loop/bot-runtime/dispatch"
	"github.com/bot-loop/bot-runtime/event"
	"github.com/bot-loop/bot-runtime/gateway/daily"
)

// Expect는 정의 목록에서 day의 대사 기대 목록을 만든다. defs는 botdef.Lint를 통과한 정의 전부다.
// 꺼진 정의도 넣는다. 그날 도중에 끈 봇의 실행이 모르는 봇으로 보고되지 않는다.
func Expect(defs []*botdef.Definition, day reconcile.Day) ([]reconcile.Expectation, error) {
	var expect []reconcile.Expectation
	for _, source := range []string{event.SourceSlack, event.SourceGitHub, event.SourceJira} {
		expect = append(expect, reconcile.Expectation{Bot: daily.Name(source)})
	}
	for _, def := range defs {
		runs, err := scheduled(def, day)
		if err != nil {
			return nil, fmt.Errorf("tally: 정의 %s: %w", def.ID, err)
		}
		expect = append(expect, reconcile.Expectation{Bot: def.ID, MinRuns: runs})
	}
	return expect, nil
}

// scheduled는 예약 트리거가 day에 시작할 실행 수다.
func scheduled(def *botdef.Definition, day reconcile.Day) (int, error) {
	queue, err := def.Queue()
	if err != nil || queue == "" || !def.Enabled { // GitHub Actions에서 도는 봇의 예약은 Temporal이 시작하지 않는다
		return 0, err
	}
	runs := 0
	for _, t := range def.Triggers {
		if t.Source != "schedule" {
			continue
		}
		schedule, err := cron.ParseStandard(t.Cron)
		if err != nil {
			return 0, err
		}
		zone, err := time.LoadLocation(t.Timezone)
		if err != nil {
			return 0, err
		}
		// Next는 넘긴 시각 뒤의 첫 시각이라 하루가 시작하는 시각을 넣으려고 1초 앞에서 시작한다
		for at := schedule.Next(day.Start.Add(-time.Second).In(zone)); !at.IsZero() && at.Before(day.End); at = schedule.Next(at) {
			runs++
		}
	}
	return runs, nil
}

// lister는 client.Client에서 쓰는 부분이다.
type lister interface {
	ListWorkflow(ctx context.Context, r *workflowservice.ListWorkflowExecutionsRequest) (*workflowservice.ListWorkflowExecutionsResponse, error)
}

// Runs는 Temporal이 센 봇별 실행 수를 대사의 호출 수로 준다.
// 기록 코드가 스스로 세지 않으므로 기록을 부르지 않은 실행과 강제 종료된 실행도 불일치로 드러난다.
type Runs struct{ Temporal lister }

// CountCalls는 day에 시작해 끝난 실행을 센다. 아직 도는 실행은 기록이 없어 세지 않는다.
func (r Runs) CountCalls(ctx context.Context, day reconcile.Day) (map[string]int, error) {
	request := &workflowservice.ListWorkflowExecutionsRequest{Query: fmt.Sprintf(
		`WorkflowType = %q AND StartTime >= %q AND StartTime < %q AND ExecutionStatus != "Running" AND ExecutionStatus != "ContinuedAsNew"`,
		dispatch.WorkflowType, day.Start.Format(time.RFC3339), day.End.Format(time.RFC3339))}
	runs := map[string]int{}
	for {
		page, err := r.Temporal.ListWorkflow(ctx, request)
		if err != nil {
			return nil, fmt.Errorf("tally: %s의 실행 목록: %w", day.Label, err)
		}
		for _, e := range page.GetExecutions() {
			bot, _, _ := strings.Cut(e.GetExecution().GetWorkflowId(), ":") // 이벤트와 예약 모두 <bot_id>:로 시작한다
			runs[bot]++
		}
		if request.NextPageToken = page.GetNextPageToken(); len(request.NextPageToken) == 0 {
			return runs, nil
		}
	}
}

// Calls는 여러 곳에서 센 수를 합친다. 한 곳이라도 실패하면 오류다.
type Calls []reconcile.CallCounter

// CountCalls는 reconcile.CallCounter다.
func (c Calls) CountCalls(ctx context.Context, day reconcile.Day) (map[string]int, error) {
	sum := map[string]int{}
	var errs []error
	for _, counter := range c {
		calls, err := counter.CountCalls(ctx, day)
		errs = append(errs, err)
		for name, n := range calls {
			sum[name] += n
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return sum, nil
}
