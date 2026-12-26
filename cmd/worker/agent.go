package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/trace"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"github.com/bot-loop/bot-record/otelrecord"

	"github.com/bot-loop/bot-runtime/botdef"
	"github.com/bot-loop/bot-runtime/dispatch"
	"github.com/bot-loop/bot-runtime/worker/agent"
)

// tracesEndpoint는 에이전트 실행의 span과 실행 기록을 보낼 주소를 담은 환경 변수다.
const tracesEndpoint = "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"

// runTraced는 interrupt를 받을 때까지 span을 내보내는 워커를 돌리고, 끝나면 남은 span을 내보낸다.
func runTraced(ctx context.Context, getenv func(string) string, interrupt <-chan any, build func(trace.Tracer) (worker.Worker, error)) (err error) {
	provider, err := otelrecord.NewProvider(ctx, otelrecord.ExportConfig{EndpointURL: getenv(tracesEndpoint), ServiceName: "bot-runtime-worker"})
	if err != nil {
		return err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		err = errors.Join(err, provider.Shutdown(ctx))
	}()
	w, err := build(provider.Tracer("github.com/bot-loop/bot-runtime/worker"))
	if err != nil {
		return err
	}
	return w.Run(interrupt)
}

// newAgentWorker는 agent 큐의 활동 워커를 만든다. bot-guard 런처나 정책 파일이 없으면 오류다.
func newAgentWorker(c client.Client, tracer trace.Tracer, getenv func(string) string) (worker.Worker, error) {
	config, err := agentConfig(getenv)
	if err != nil {
		return nil, err
	}
	config.Tracer = tracer
	// 실행 하나가 메모리 상한까지 쓸 수 있어 여럿을 함께 돌리려면 호스트 메모리를 보고 정해야 한다
	concurrency, err := positive(getenv, "AGENT_MAX_CONCURRENT", 1)
	if err != nil {
		return nil, err
	}
	runner, err := agent.New(config)
	if err != nil {
		return nil, err
	}
	options, err := agentOptions(config.BotsDir, getenv(buildID), concurrency)
	if err != nil {
		return nil, err
	}
	w := worker.New(c, agent.TaskQueue, options)
	runner.Register(w)
	return w, nil
}

// agentConfig는 환경 변수에서 Tracer를 뺀 실행 설정을 읽는다.
func agentConfig(getenv func(string) string) (agent.Config, error) {
	values, err := require(getenv, "BOTS_DIR", "AGENT_LAUNCHER", "AGENT_POLICY_DIR", "AGENT_WORK_DIR")
	if err != nil {
		return agent.Config{}, err
	}
	memory, err := positive(getenv, "AGENT_MEMORY_LIMIT_BYTES", agent.DefaultMemoryLimit)
	if err != nil {
		return agent.Config{}, err
	}
	return agent.Config{
		BotsDir:     values[0],
		Launcher:    values[1],
		PolicyDir:   values[2],
		WorkDir:     values[3],
		PassEnv:     strings.FieldsFunc(getenv("AGENT_PASS_ENV"), func(r rune) bool { return r == ',' || r == ' ' }),
		MemoryLimit: memory,
	}, nil
}

// agentOptions는 에이전트 정의가 없으면 오류다. 동시 활동 수는 정의의 합과 호스트가 정한 concurrency 중 작은 쪽이다.
func agentOptions(botsDir, buildID string, concurrency int64) (worker.Options, error) {
	defs, _, err := botdef.Lint(botsDir) // 검사에 걸린 정의는 agent.New가 거부했다
	if err != nil {
		return worker.Options{}, err
	}
	o, err := dispatch.WorkerOptions(defs, agent.TaskQueue, buildID)
	if err != nil {
		return worker.Options{}, err
	}
	o.DisableWorkflowWorker = true
	o.MaxConcurrentActivityExecutionSize = int(min(concurrency, int64(o.MaxConcurrentActivityExecutionSize)))
	o.WorkerStopTimeout = agent.StopTimeout
	return o, nil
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
