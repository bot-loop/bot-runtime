package main

import (
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/trace/noop"

	"github.com/bot-loop/bot-runtime/handler"
)

func getenv(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

// 큐를 정하지 않으면 시작하지 않고, 고른 워커가 쓰지 않는 설정은 요구하지 않는다.
func TestRun_MissingSettings(t *testing.T) {
	const agentOnly = "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"
	for queue, want := range map[string][]string{
		"":      {"TEMPORAL_ADDRESS", "WORKER_TASK_QUEUE", "BOTS_DIR"},
		"core":  {"TEMPORAL_ADDRESS", "BOTS_DIR"},
		"agent": {"TEMPORAL_ADDRESS", "BOTS_DIR", agentOnly},
	} {
		err := run(t.Context(), getenv(map[string]string{"TEMPORAL_NAMESPACE": "x", "WORKER_TASK_QUEUE": queue}), nil)
		if err == nil {
			t.Fatalf("큐 %q: 설정 없이 시작함", queue)
		}
		for _, name := range []string{"TEMPORAL_ADDRESS", "TEMPORAL_NAMESPACE", "WORKER_TASK_QUEUE", "BOTS_DIR", agentOnly} {
			if strings.Contains(err.Error(), name) != slices.Contains(want, name) {
				t.Errorf("큐 %q, %s: 오류 %v", queue, name, err)
			}
		}
	}
}

// 켜진 정의가 이 바이너리에 없는 처리기를 가리키면 워커가 시작하지 않는다. 병합 전에 여기서 잡는다.
func TestHandlers_CoverDefinitions(t *testing.T) {
	for _, dir := range []string{"../../bots", "../../handler/example/bots"} {
		if _, err := handler.New(dir, handlers); err != nil {
			t.Errorf("%s: %v", dir, err)
		}
	}
}

func TestNewHandlerWorker_RejectsQueue(t *testing.T) {
	for _, queue := range []string{"cores", "agent", "external-ui-qa"} { // external-ui-qa는 bots/의 외부 워커가 받는 큐
		if _, err := newHandlerWorker(nil, queue, "../../bots"); err == nil || !strings.Contains(err.Error(), strconv.Quote(queue)) {
			t.Errorf("%s: 오류 %v", queue, err)
		}
	}
}

func TestHandlerOptions_Concurrency(t *testing.T) {
	o, err := handlerOptions("domain-platform-team", "../../handler/example/bots")
	if err != nil || o.MaxConcurrentActivityExecutionSize != 1 { // pr-size의 budget.max_concurrency
		t.Errorf("동시 활동 상한 %d, %v", o.MaxConcurrentActivityExecutionSize, err)
	}
}

func TestNewAgentWorker_Rejects(t *testing.T) {
	for name, c := range map[string]struct{ key, value, want string }{
		"런처 설정 없음":  {"AGENT_LAUNCHER", "", "AGENT_LAUNCHER"},
		"런처 파일 없음":  {"AGENT_LAUNCHER", filepath.Join(t.TempDir(), "bot-guard"), "런처가 없음"},
		"동시 실행 0":   {"AGENT_MAX_CONCURRENT", "0", "AGENT_MAX_CONCURRENT"},
		"넘길 변수 없음":  {"AGENT_PASS_ENV", "HOME, AGENT_TEST_UNSET", "변수 AGENT_TEST_UNSET가 없음"},
		"메모리 상한 글자": {"AGENT_MEMORY_LIMIT_BYTES", "2GiB", "AGENT_MEMORY_LIMIT_BYTES"},
	} {
		values := map[string]string{"BOTS_DIR": "../../bots", "AGENT_LAUNCHER": "/bin/sh", "AGENT_POLICY_DIR": t.TempDir(), "AGENT_WORK_DIR": t.TempDir()}
		values[c.key] = c.value
		if _, err := newAgentWorker(nil, noop.Tracer{}, getenv(values)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: 오류 %v, 기대값 %q", name, err, c.want)
		}
	}
}
