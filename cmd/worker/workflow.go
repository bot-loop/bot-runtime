package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"time"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"

	"github.com/bot-loop/bot-runtime/botdef"
	"github.com/bot-loop/bot-runtime/budget"
	"github.com/bot-loop/bot-runtime/dispatch"
	"github.com/bot-loop/bot-runtime/publish"
	"github.com/bot-loop/bot-runtime/runrecord"
	"github.com/bot-loop/bot-runtime/schedule"
	"github.com/bot-loop/bot-runtime/worker/declarative"
	botworkflow "github.com/bot-loop/bot-runtime/workflow"
)

// mode가 비면 활동 워커이고 workflowMode면 task.v1 워크플로 워커다.
const (
	mode         = "WORKER_MODE"
	workflowMode = "workflow"
	budgetFile   = "WORKER_BUDGET_FILE"
)

// 워크플로 워커는 모델을 부르지도 게시하지도 않는다. 이 값이 있으면 배포가 비밀값 묶음을 잘못 붙인 것이다.
var activityOnly = []string{
	modelKeyFile, toolProxy,
	"AGENT_LAUNCHER", "AGENT_POLICY_DIR", "AGENT_WORK_DIR", "AGENT_PASS_ENV", "AGENT_MEMORY_LIMIT_BYTES", "AGENT_MAX_CONCURRENT",
	"PUBLISHER_SLACK_TOKEN_FILES", "PUBLISHER_GITHUB_TOKEN_FILE",
}

// workflowSettings는 Temporal에 연결하기 전에 확인하는 워크플로 워커의 설정이다.
type workflowSettings struct {
	queue, botsDir, password string
	budget                   *budget.Config
	options                  worker.Options
}

func readWorkflowSettings(getenv func(string) string, queue, botsDir string) (workflowSettings, error) {
	var errs []error
	for _, name := range activityOnly {
		if getenv(name) != "" {
			errs = append(errs, fmt.Errorf("워크플로 워커에 둘 수 없는 환경 변수 %s", name))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return workflowSettings{}, err
	}
	options, err := workflowOptions(queue, botsDir, getenv(buildID))
	if err != nil {
		return workflowSettings{}, err
	}
	config, err := budget.ReadConfig(getenv(budgetFile))
	if err != nil {
		return workflowSettings{}, err
	}
	password, err := readSecret(getenv(databasePasswordFile))
	if err != nil {
		return workflowSettings{}, err
	}
	return workflowSettings{queue, botsDir, password, config, options}, nil
}

// workflowOptions는 활동을 받지 않는 워커의 설정이다. 검사에 걸린 정의가 있거나 정의에서 나오지 않는 큐면 오류다.
func workflowOptions(queue, botsDir, buildID string) (worker.Options, error) {
	if slices.Contains([]string{runrecord.TaskQueue, publish.TaskQueue, schedule.TaskQueue}, queue) {
		return worker.Options{}, fmt.Errorf("워크플로 워커가 받을 수 없는 큐 %q", queue)
	}
	defs, invalid, err := botdef.Lint(botsDir)
	if err != nil {
		return worker.Options{}, err
	}
	var errs []error
	for _, e := range invalid {
		errs = append(errs, e)
	}
	if err := errors.Join(errs...); err != nil {
		return worker.Options{}, err
	}
	o, err := dispatch.WorkerOptions(defs, queue, buildID)
	if err != nil {
		return worker.Options{}, fmt.Errorf("워크플로 워커: %w", err)
	}
	o.LocalActivityWorkerOnly = true
	o.WorkerStopTimeout = 10 * time.Second
	return o, nil
}

// dailyLimits는 budget.OpenDaily에 넘길 함수다. 물을 때마다 정의를 다시 읽는다.
func dailyLimits(botsDir string) func(botID string) (botdef.Budget, error) {
	return func(botID string) (botdef.Budget, error) {
		defs, _, err := botdef.Lint(botsDir)
		if err != nil {
			return botdef.Budget{}, err
		}
		at := slices.IndexFunc(defs, func(d *botdef.Definition) bool { return d.ID == botID })
		if at < 0 {
			return botdef.Budget{}, temporal.NewNonRetryableApplicationError("정의에 없는 봇: "+botID, botworkflow.ErrTypeDefinition, nil)
		}
		return defs[at].Budget, nil
	}
}

// runWorkflowWorker는 interrupt를 받을 때까지 task.v1을 받는다.
func runWorkflowWorker(ctx context.Context, c client.Client, s workflowSettings, interrupt <-chan any) error {
	// 나머지 접속 정보는 pgx가 PGHOST 같은 libpq 환경 변수에서 읽는다.
	dsn := "postgres://?password=" + url.QueryEscape(s.password)
	slots, err := budget.OpenSlots(ctx, dsn, declarative.Limits(s.botsDir))
	if err != nil {
		return err
	}
	defer slots.Close()
	daily, err := budget.OpenDaily(ctx, dsn, s.budget, dailyLimits(s.botsDir))
	if err != nil {
		return err
	}
	defer daily.Close()
	w := worker.New(c, s.queue, s.options)
	botworkflow.Definitions{Dir: s.botsDir}.Register(w)
	slots.Register(w)
	daily.Register(w)
	return w.Run(interrupt)
}
