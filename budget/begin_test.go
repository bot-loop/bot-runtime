package budget

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

func TestBegin(t *testing.T) {
	for name, c := range map[string]struct {
		left  time.Duration
		err   error
		want  string
		calls int
	}{
		"시작":           {left: time.Minute, calls: 1},
		"상한":           {left: time.Minute, err: temporal.NewNonRetryableApplicationError("상한", Exceeded, nil), want: Exceeded, calls: 1},
		"지난 deadline":  {left: -time.Second, want: "task_timeout"},
		"남은 시간이 없는 실행": {left: 0, want: "task_timeout"},
	} {
		t.Run(name, func(t *testing.T) {
			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestWorkflowEnvironment()
			var got []string
			env.RegisterActivityWithOptions(func(_ context.Context, botID, runID string) error {
				got = append(got, botID+" "+runID)
				return c.err
			}, activity.RegisterOptions{Name: StartActivity})
			env.ExecuteWorkflow(func(ctx workflow.Context) error {
				return Begin(ctx, "helper", "helper:github:d-1", workflow.Now(ctx).Add(c.left))
			})
			err := env.GetWorkflowError()
			app, _ := errors.AsType[*temporal.ApplicationError](err)
			if c.want == "" && err != nil || c.want != "" && (app == nil || app.Type() != c.want) {
				t.Errorf("오류 %v, 기대값 %q", err, c.want)
			}
			if len(got) != c.calls || c.calls == 1 && got[0] != "helper helper:github:d-1" {
				t.Errorf("부른 인자 %q", got)
			}
		})
	}
}
