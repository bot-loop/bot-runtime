package budget

import (
	"context"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

// StartActivity는 Begin이 부르는 로컬 활동의 이름이다.
const StartActivity = "budget.start_run"

// Register는 Begin이 부르는 로컬 활동을 등록한다. Begin을 쓰는 워크플로의 워커에 등록한다.
func (d *Daily) Register(r worker.ActivityRegistry) {
	r.RegisterActivityWithOptions(func(ctx context.Context, botID, runID string) error {
		return d.Start(ctx, botID, runID)
	}, activity.RegisterOptions{Name: StartActivity})
}

// Begin은 워크플로에서 실행을 하루 실행 수에 넣는다. 오류는 Daily.Start의 것이다.
// until이 지나면 더 시도하지 않고, 이미 지났으면 부르지 않고 task_timeout이다.
func Begin(ctx workflow.Context, botID, runID string, until time.Time) error {
	left := until.Sub(workflow.Now(ctx))
	if left <= 0 { // 0 이하의 ScheduleToCloseTimeout은 상한이 없다는 뜻이 된다
		return temporal.NewNonRetryableApplicationError("실행을 세기 전에 deadline이 지남", "task_timeout", nil)
	}
	// 로컬 활동인 이유는 slotActivity와 같다
	ctx = workflow.WithLocalActivityOptions(ctx, workflow.LocalActivityOptions{
		StartToCloseTimeout:    slotCall,
		ScheduleToCloseTimeout: left,
		RetryPolicy:            &temporal.RetryPolicy{MaximumInterval: slotPollMax},
	})
	return workflow.ExecuteLocalActivity(ctx, StartActivity, botID, runID).Get(ctx, nil)
}
