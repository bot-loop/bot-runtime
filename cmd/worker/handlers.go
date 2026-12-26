package main

import (
	"fmt"
	"slices"
	"time"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"github.com/bot-loop/bot-runtime/botdef"
	"github.com/bot-loop/bot-runtime/dispatch"
	"github.com/bot-loop/bot-runtime/handler"
	"github.com/bot-loop/bot-runtime/handler/example"
)

// handlers는 정의의 entry가 가리키는 Go 처리기다. 새 처리기는 여기에 한 줄을 더한다.
var handlers = map[string]handler.Handler{
	"pr-size": example.PRSize{},
}

// newHandlerWorker는 queue의 처리기 활동을 받는 워커를 만든다. 켜진 정의의 처리기가 handlers에 없으면 오류다.
func newHandlerWorker(c client.Client, queue, botsDir, buildID string) (worker.Worker, error) {
	runner, err := handler.New(botsDir, handlers)
	if err != nil {
		return nil, err
	}
	options, err := handlerOptions(queue, botsDir, buildID)
	if err != nil {
		return nil, err
	}
	w := worker.New(c, queue, options)
	runner.Register(w)
	return w, nil
}

// handlerOptions는 queue를 쓰는 처리기나 선언형 정의가 없으면 오류다. 두 kind는 큐와 워커를 함께 쓴다.
// 오타가 난 큐에는 작업이 오지 않고, 외부 워커의 큐를 받으면 그 작업을 가로채 실패시킨다.
func handlerOptions(queue, botsDir, buildID string) (worker.Options, error) {
	defs, _, err := botdef.Lint(botsDir) // 검사에 걸린 정의는 handler.New가 거부했다
	if err != nil {
		return worker.Options{}, err
	}
	defs = slices.DeleteFunc(defs, func(d *botdef.Definition) bool { return d.Kind != "handler" && d.Kind != "declarative" })
	o, err := dispatch.WorkerOptions(defs, queue, buildID)
	if err != nil {
		return worker.Options{}, fmt.Errorf("처리기와 선언형 정의의 워커: %w", err)
	}
	o.DisableWorkflowWorker = true
	o.WorkerStopTimeout = 10 * time.Second // 이 안에 끝나지 않은 실행은 다른 워커가 다시 받는다
	return o, nil
}
