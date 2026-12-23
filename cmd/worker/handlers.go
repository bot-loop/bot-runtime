package main

import (
	"time"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"github.com/bot-loop/bot-runtime/handler"
	"github.com/bot-loop/bot-runtime/handler/example"
)

// handlers는 정의의 entry가 가리키는 Go 처리기다. 새 처리기는 여기에 한 줄을 더한다.
var handlers = map[string]handler.Handler{
	"pr-size": example.PRSize{},
}

// newHandlerWorker는 처리기 활동을 받는 워커를 만든다. 켜진 정의의 처리기가 handlers에 없으면 오류다.
func newHandlerWorker(c client.Client, queue, botsDir string) (worker.Worker, error) {
	runner, err := handler.New(botsDir, handlers)
	if err != nil {
		return nil, err
	}
	w := worker.New(c, queue, worker.Options{
		DisableWorkflowWorker: true,
		WorkerStopTimeout:     10 * time.Second, // 이 안에 끝나지 않은 실행은 다른 워커가 다시 받는다
	})
	runner.Register(w)
	return w, nil
}
