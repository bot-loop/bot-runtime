package main

import (
	"fmt"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel/trace"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"github.com/bot-loop/bot-runtime/worker/agent"
)

// newAgentWorker는 agent 큐의 활동 워커를 만든다. bot-guard 런처나 정책 파일이 없으면 오류다.
func newAgentWorker(c client.Client, tracer trace.Tracer, getenv func(string) string) (worker.Worker, error) {
	values, err := require(getenv, "BOTS_DIR", "AGENT_LAUNCHER", "AGENT_POLICY_DIR", "AGENT_WORK_DIR")
	if err != nil {
		return nil, err
	}
	// 실행 하나가 메모리 상한까지 쓸 수 있어 여럿을 함께 돌리려면 호스트 메모리를 보고 정해야 한다
	concurrency, err := positive(getenv, "AGENT_MAX_CONCURRENT", 1)
	if err != nil {
		return nil, err
	}
	memory, err := positive(getenv, "AGENT_MEMORY_LIMIT_BYTES", agent.DefaultMemoryLimit)
	if err != nil {
		return nil, err
	}
	runner, err := agent.New(agent.Config{
		BotsDir:     values[0],
		Launcher:    values[1],
		PolicyDir:   values[2],
		WorkDir:     values[3],
		PassEnv:     strings.FieldsFunc(getenv("AGENT_PASS_ENV"), func(r rune) bool { return r == ',' || r == ' ' }),
		MemoryLimit: memory,
		Tracer:      tracer,
	})
	if err != nil {
		return nil, err
	}
	w := worker.New(c, agent.TaskQueue, worker.Options{
		DisableWorkflowWorker:              true,
		MaxConcurrentActivityExecutionSize: int(concurrency),
		WorkerStopTimeout:                  agent.StopTimeout,
	})
	runner.Register(w)
	return w, nil
}

// positive는 1 이상의 정수를 읽는다. 비어 있으면 fallback이다.
func positive(getenv func(string) string, name string, fallback int64) (int64, error) {
	text := getenv(name)
	if text == "" {
		return fallback, nil
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("%s는 1 이상의 정수여야 함: %q", name, text)
	}
	return n, nil
}
