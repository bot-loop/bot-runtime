package schedule

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/bot-loop/bot-runtime/budget"
	"github.com/bot-loop/bot-runtime/dispatch"
	"github.com/bot-loop/bot-runtime/task"
)

const (
	// TaskQueue는 디스패처만 받는 작업 큐다. 봇 워커가 받으면 다른 봇의 작업을 지어낼 수 있다.
	TaskQueue = "dispatcher"
	// Activity는 예약 실행의 작업을 만드는 활동의 이름이다. 결과는 task.v1이다.
	Activity = "scheduled_task"
)

// Task는 예약이 시작한 워크플로가 가장 먼저 불러 자기 작업을 받는다.
func Task(ctx workflow.Context) (task.Task, error) {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		TaskQueue:              TaskQueue,
		StartToCloseTimeout:    10 * time.Second,
		ScheduleToCloseTimeout: dispatch.MaxWait,
		RetryPolicy:            &temporal.RetryPolicy{MaximumInterval: time.Minute},
	})
	var t task.Task
	err := workflow.ExecuteActivity(ctx, Activity).Get(ctx, &t)
	return t, err
}

// Register는 작업을 만드는 활동을 TaskQueue의 워커에 등록한다.
func (s *Scheduler) Register(r worker.ActivityRegistry) {
	r.RegisterActivityWithOptions(s.task, activity.RegisterOptions{Name: Activity})
}

// task는 자기를 부른 실행의 시작 이벤트에서 예약과 시각을 읽는다. 워커가 인자로 다른 봇을 고를 수 없다.
func (s *Scheduler) task(ctx context.Context) (task.Task, error) {
	run := activity.GetInfo(ctx).WorkflowExecution
	event, err := s.client.GetWorkflowHistory(ctx, run.ID, run.RunID, false, enums.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT).Next()
	if err != nil {
		return task.Task{}, err
	}
	id, at, err := origin(event.GetWorkflowExecutionStartedEventAttributes())
	if err != nil {
		return task.Task{}, temporal.NewNonRetryableApplicationError(err.Error(), "not_scheduled", nil)
	}
	s.mu.RLock()
	d, ok := s.current[id]
	s.mu.RUnlock()
	if !ok { // 배포 중에는 다른 레플리카가 먼저 읽은 정의일 수 있어 다시 시도한다
		return task.Task{}, fmt.Errorf("schedule: 예약 %s가 정의에 없음", id)
	}
	if s.config.Blocked(ctx, d.Bot.ID) { // Temporal이 시작한 예약 실행은 디스패처의 확인을 거치지 않는다
		return task.Task{}, temporal.NewNonRetryableApplicationError("새 실행이 차단된 봇: "+d.Bot.ID, budget.Blocked, nil)
	}
	return task.FromSchedule(task.Run{
		Bot: d.Bot, Version: d.Version, TraceParent: dispatch.NewTraceParent(),
		// 늦게 따라잡은 실행도 시작한 때부터 기다린다.
		Deadline: event.GetEventTime().AsTime().Add(dispatch.MaxWait + d.Bot.Budget.Timeout.Duration),
	}, d.Trigger.Name, at, d.Trigger.PostTo)
}

// origin은 Schedule이 시작할 때 서버가 적은 Schedule ID와 예약 시각이다.
func origin(started *historypb.WorkflowExecutionStartedEventAttributes) (id string, at time.Time, err error) {
	// 자식과 Continue-As-New의 시작 값은 워커가 쓴다.
	if started.GetParentWorkflowExecution() != nil || started.GetContinuedExecutionRunId() != "" {
		return "", time.Time{}, errors.New("schedule: Schedule이 직접 시작한 실행이 아님")
	}
	fields := started.GetSearchAttributes().GetIndexedFields()
	for name, v := range map[string]any{"TemporalScheduledById": &id, "TemporalScheduledStartTime": &at} {
		if fields[name] == nil {
			return "", time.Time{}, fmt.Errorf("schedule: 시작 이벤트에 %s가 없음", name)
		}
		if err := converter.GetDefaultDataConverter().FromPayload(fields[name], v); err != nil {
			return "", time.Time{}, fmt.Errorf("schedule: 시작 이벤트의 %s: %w", name, err)
		}
	}
	return id, at, nil
}
