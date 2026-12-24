package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/trace/noop"

	"github.com/bot-loop/bot-runtime/codec"
	"github.com/bot-loop/bot-runtime/handler"
)

func getenv(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

// 큐를 정하지 않으면 시작하지 않고, 고른 워커가 쓰지 않는 설정은 요구하지 않는다.
func TestRun_MissingSettings(t *testing.T) {
	const agentOnly = "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"
	for queue, want := range map[string][]string{
		"":      {"TEMPORAL_ADDRESS", "WORKER_TASK_QUEUE", "BOTS_DIR", "TEMPORAL_CODEC_KEYRING_FILE"},
		"core":  {"TEMPORAL_ADDRESS", "BOTS_DIR", "TEMPORAL_CODEC_KEYRING_FILE"},
		"agent": {"TEMPORAL_ADDRESS", "BOTS_DIR", "TEMPORAL_CODEC_KEYRING_FILE", agentOnly},
	} {
		err := run(t.Context(), getenv(map[string]string{"TEMPORAL_NAMESPACE": "x", "WORKER_TASK_QUEUE": queue}), nil)
		if err == nil {
			t.Fatalf("큐 %q: 설정 없이 시작함", queue)
		}
		for _, name := range []string{"TEMPORAL_ADDRESS", "TEMPORAL_NAMESPACE", "WORKER_TASK_QUEUE", "BOTS_DIR", "TEMPORAL_CODEC_KEYRING_FILE", agentOnly} {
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

const definitionTail = `owner: platform-team
tier: domain
triggers: [{source: schedule, name: daily, cron: "0 9 * * *", timezone: UTC, missed_run: skip}]
models: []
tools: []
actions: []
output: {publish: none}
data_scope: internal
budget: {max_concurrency: 2, max_runs_per_day: 1, max_tokens_per_run: 0, timeout: 1m, max_cost_per_day: 0}
`

// 처리기 워커는 처리기 정의의 큐만 받는다. 외부 워커의 큐를 받으면 그 작업을 가로챈다.
func TestHandlerWorker_Queue(t *testing.T) {
	dir := t.TempDir()
	for id, head := range map[string]string{
		"on-bot":  "enabled: true\nkind: handler\nentry: pr-size\n",
		"off-bot": "enabled: false\nkind: handler\nentry: unregistered\n",
		"browser": "enabled: true\nkind: external\nexternal: {runs_on: temporal}\n",
	} {
		if err := os.Mkdir(filepath.Join(dir, id), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, id, "bot.yaml"), []byte("id: "+id+"\n"+head+definitionTail), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "runtime.yaml"), []byte("max_total_concurrency: 6\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, queue := range []string{"domain-platform-taem", "agent", "external-browser"} {
		if _, err := newHandlerWorker(nil, queue, dir); err == nil || !strings.Contains(err.Error(), strconv.Quote(queue)) {
			t.Errorf("%s: 오류 %v", queue, err)
		}
	}
	// 꺼진 정의의 상한도 더한다.
	o, err := handlerOptions("domain-platform-team", dir)
	if err != nil || o.MaxConcurrentActivityExecutionSize != 4 {
		t.Errorf("동시 활동 상한 %d, %v", o.MaxConcurrentActivityExecutionSize, err)
	}
}

func TestRun_RejectsKeyring(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keyring.json")
	values := map[string]string{
		"TEMPORAL_ADDRESS": "127.0.0.1:1", "TEMPORAL_NAMESPACE": "x", "WORKER_TASK_QUEUE": "agent", "BOTS_DIR": "../../bots",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": "http://127.0.0.1:1/v1/traces", "TEMPORAL_CODEC_KEYRING_FILE": path,
	}
	if err := run(t.Context(), getenv(values), nil); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("없는 파일: 오류 %v", err)
	}
	if err := os.WriteFile(path, []byte(`{"write":"a","keys":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	err := run(t.Context(), getenv(values), nil)
	if _, ok := errors.AsType[*codec.KeyringError](err); !ok {
		t.Errorf("빈 keys: 오류 %v, 기대값은 *codec.KeyringError", err)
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
