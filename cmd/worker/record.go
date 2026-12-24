package main

import (
	"time"

	"go.opentelemetry.io/otel/trace"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"github.com/bot-loop/bot-runtime/runrecord"
)

// newRecordWorker는 모든 큐의 실행 기록을 내보내는 활동 워커를 만든다. 모델 키와 데이터베이스가 필요 없다.
func newRecordWorker(c client.Client, tracer trace.Tracer, botsDir string) (worker.Worker, error) {
	recorder, err := runrecord.New(botsDir, tracer)
	if err != nil {
		return nil, err
	}
	w := worker.New(c, runrecord.TaskQueue, worker.Options{
		DisableWorkflowWorker: true,
		WorkerStopTimeout:     30 * time.Second, // 내보내는 중에 멈추면 같은 기록이 두 번 남을 수 있다
	})
	recorder.Register(w)
	return w, nil
}
