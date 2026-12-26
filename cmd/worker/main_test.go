package main

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace/noop"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/bot-loop/bot-runtime/codec"
	"github.com/bot-loop/bot-runtime/handler"
	"github.com/bot-loop/bot-runtime/worker/agent"
)

func getenv(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

// 큐를 정하지 않으면 시작하지 않고, 고른 워커가 쓰지 않는 설정은 요구하지 않는다.
func TestRun_MissingSettings(t *testing.T) {
	for queue, want := range map[string][]string{
		"":       {"TEMPORAL_ADDRESS", "WORKER_TASK_QUEUE", "BOTS_DIR", "TEMPORAL_CODEC_KEYRING_FILE", buildID},
		"core":   {"TEMPORAL_ADDRESS", "BOTS_DIR", "TEMPORAL_CODEC_KEYRING_FILE", buildID},
		"agent":  {"TEMPORAL_ADDRESS", "BOTS_DIR", "TEMPORAL_CODEC_KEYRING_FILE", tracesEndpoint, buildID},
		"record": {"TEMPORAL_ADDRESS", "BOTS_DIR", "TEMPORAL_CODEC_KEYRING_FILE", tracesEndpoint},
	} {
		err := run(t.Context(), getenv(map[string]string{"TEMPORAL_NAMESPACE": "x", "WORKER_TASK_QUEUE": queue}), nil)
		if err == nil {
			t.Fatalf("큐 %q: 설정 없이 시작함", queue)
		}
		for _, name := range []string{"TEMPORAL_ADDRESS", "TEMPORAL_NAMESPACE", "WORKER_TASK_QUEUE", "BOTS_DIR", "TEMPORAL_CODEC_KEYRING_FILE", tracesEndpoint, buildID} {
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

// 이 워커는 처리기나 선언형 정의의 큐만 받는다. 외부 워커의 큐를 받으면 그 작업을 가로챈다.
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
		if _, err := newHandlerWorker(nil, queue, dir, "b1"); err == nil || !strings.Contains(err.Error(), strconv.Quote(queue)) {
			t.Errorf("%s: 오류 %v", queue, err)
		}
	}
	// 꺼진 정의의 상한도 더한다.
	o, err := handlerOptions("domain-platform-team", dir, "b1")
	if err != nil || o.MaxConcurrentActivityExecutionSize != 4 {
		t.Errorf("동시 활동 상한 %d, %v", o.MaxConcurrentActivityExecutionSize, err)
	}
	checkOptions(t, o, "domain-platform-team", "b1")
	if _, err := handlerOptions("domain-platform-team", dir, ""); err == nil {
		t.Error("빈 빌드 id로 워커를 만듦")
	}
}

// checkOptions는 활동만 받고 배포 이름이 큐인 버전에 고정됐는지 확인한다.
func checkOptions(t *testing.T, o worker.Options, queue, buildID string) {
	t.Helper()
	want := worker.WorkerDeploymentVersion{DeploymentName: queue, BuildID: buildID}
	if d := o.DeploymentOptions; !d.UseVersioning || d.Version != want {
		t.Errorf("배포 설정 %+v, 기대값 %+v", d, want)
	}
	if !o.DisableWorkflowWorker || o.WorkerStopTimeout == 0 {
		t.Errorf("워크플로 끔 %t, 멈추는 시간 %v", o.DisableWorkflowWorker, o.WorkerStopTimeout)
	}
}

// 동시 활동 수는 정의의 합과 호스트가 정한 값 중 작은 쪽이다. 에이전트 정의가 없으면 받을 작업이 없다.
func TestAgentOptions(t *testing.T) {
	bots := t.TempDir()
	if err := os.CopyFS(bots, os.DirFS("../../examples/bots")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(bots, "code-research", "bot.yaml") // 예제의 유일한 에이전트 정의
	text, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Replace(text, []byte("max_concurrency: 1"), []byte("max_concurrency: 2"), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	for concurrency, want := range map[int64]int{1: 1, 5: 2} {
		o, err := agentOptions(bots, "b1", concurrency)
		if err != nil {
			t.Fatal(err)
		}
		if got := o.MaxConcurrentActivityExecutionSize; got != want {
			t.Errorf("호스트 상한 %d: 동시 활동 %d, 기대값 %d", concurrency, got, want)
		}
		checkOptions(t, o, "agent", "b1")
	}
	if _, err := agentOptions(bots, "", 1); err == nil {
		t.Error("빈 빌드 id로 워커를 만듦")
	}
	if _, err := agentOptions("../../handler/example/bots", "b1", 1); err == nil || !strings.Contains(err.Error(), `"agent"`) {
		t.Errorf("에이전트 정의 없음: 오류 %v", err)
	}
}

// declarativeBots는 처리기 하나와 선언형 둘이 있는 정의 디렉터리를 만든다. 선언형 하나는 꺼져 있다.
func declarativeBots(t *testing.T) string {
	t.Helper()
	declarative := strings.NewReplacer("models: []", "prompt: {file: prompt.md}\nmodels: [{provider: anthropic, name: claude-test, reasoning_effort: medium}]",
		"max_tokens_per_run: 0", "max_tokens_per_run: 1000", "max_cost_per_day: 0", "max_cost_per_day: 1").Replace(definitionTail)
	dir := t.TempDir()
	for path, text := range map[string]string{
		"runtime.yaml":      "max_total_concurrency: 6\n",
		"size-bot/bot.yaml": "id: size-bot\nenabled: true\nkind: handler\nentry: pr-size\n" + definitionTail,
		"doc-bot/bot.yaml":  "id: doc-bot\nenabled: true\nkind: declarative\n" + declarative,
		"doc-bot/prompt.md": "답한다.\n",
		"off-bot/bot.yaml":  "id: off-bot\nenabled: false\nkind: declarative\n" + strings.Replace(declarative, "platform-team", "web-team", 1),
		"off-bot/prompt.md": "답한다.\n",
	} {
		path = filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// 켜진 선언형 정의가 있는 큐만 모델 키와 DB를 요구한다. 없는 채로 뜨면 그 봇의 작업이 모두 모르는 활동으로 실패한다.
func TestRegisterDeclarative_Settings(t *testing.T) {
	dir := declarativeBots(t)
	for _, queue := range []string{"domain-web-team", "core"} {
		stop, err := registerDeclarative(t.Context(), nil, getenv(nil), queue, dir)
		if err != nil {
			t.Fatalf("%s: %v", queue, err)
		}
		stop()
	}
	const queue = "domain-platform-team"
	_, err := registerDeclarative(t.Context(), nil, getenv(nil), queue, dir)
	if err == nil || !strings.Contains(err.Error(), modelKeyFile) || !strings.Contains(err.Error(), databasePasswordFile) {
		t.Errorf("설정 없음: 오류 %v", err)
	}
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = registerDeclarative(t.Context(), nil, getenv(map[string]string{modelKeyFile: empty, databasePasswordFile: "none"}), queue, dir)
	if err == nil || !strings.Contains(err.Error(), "비어 있음") || !strings.Contains(err.Error(), "none") {
		t.Errorf("빈 키 파일과 없는 비밀번호 파일: 오류 %v", err)
	}
	// 두 kind가 한 워커를 함께 쓰므로 동시 활동 상한도 합친다
	if o, err := handlerOptions(queue, dir, "b1"); err != nil || o.MaxConcurrentActivityExecutionSize != 4 {
		t.Errorf("동시 활동 상한 %d, %v", o.MaxConcurrentActivityExecutionSize, err)
	}
}

func TestRun_RejectsKeyring(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keyring.json")
	values := map[string]string{
		"TEMPORAL_ADDRESS": "127.0.0.1:1", "TEMPORAL_NAMESPACE": "x", "WORKER_TASK_QUEUE": "agent", "BOTS_DIR": "../../bots",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": "http://127.0.0.1:1/v1/traces", "TEMPORAL_CODEC_KEYRING_FILE": path, buildID: "b1",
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

func TestRun_RejectsPartialTLS(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keyring.json")
	if err := os.WriteFile(path, []byte(`{"write":"a","keys":{"a":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	err := run(t.Context(), getenv(map[string]string{
		"TEMPORAL_ADDRESS": "127.0.0.1:1", "TEMPORAL_NAMESPACE": "x", "WORKER_TASK_QUEUE": "core", "BOTS_DIR": "../../examples/bots",
		"TEMPORAL_CODEC_KEYRING_FILE": path, buildID: "b1", metricsAddress: "127.0.0.1:0", codec.TLSServerNameEnv: "temporal-frontend",
	}), nil)
	if err == nil || !strings.Contains(err.Error(), codec.TLSCertEnv) {
		t.Errorf("오류 %v", err)
	}
}

// 환경 변수 하나라도 실행 설정에 닿지 않으면 상한이나 정책이 기본값으로 바뀐 채 실행된다.
func TestAgentConfig(t *testing.T) {
	values := map[string]string{
		"BOTS_DIR": "/bots", "AGENT_LAUNCHER": "/bot-guard", "AGENT_POLICY_DIR": "/policies", "AGENT_WORK_DIR": "/work",
		"AGENT_PASS_ENV": "HOME, LANG", "AGENT_MEMORY_LIMIT_BYTES": "268435456",
	}
	want := agent.Config{
		BotsDir: "/bots", Launcher: "/bot-guard", PolicyDir: "/policies", WorkDir: "/work",
		PassEnv: []string{"HOME", "LANG"}, MemoryLimit: 268435456,
	}
	if got, err := agentConfig(getenv(values)); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("설정 %+v, %v\n기대값 %+v", got, err, want)
	}
	delete(values, "AGENT_MEMORY_LIMIT_BYTES")
	if got, err := agentConfig(getenv(values)); err != nil || got.MemoryLimit != 2147483648 {
		t.Errorf("기본 메모리 상한 %d, %v. 기대값은 2GiB", got.MemoryLimit, err)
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

const budgetConfig = "max_steps_per_run: 10\nspike: {days: 7, multiplier: 3, min_tokens: 1000}\n"

// 워크플로 워커의 설정. 서버에 연결하기 전에 거부하는 것만 여기서 본다.
func workflowEnv(t *testing.T) map[string]string {
	t.Helper()
	dir := t.TempDir()
	write := func(name, text string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	return map[string]string{
		mode: workflowMode, "TEMPORAL_ADDRESS": "127.0.0.1:1", "TEMPORAL_NAMESPACE": "x", "WORKER_TASK_QUEUE": "core",
		"BOTS_DIR": "../../examples/bots", "TEMPORAL_CODEC_KEYRING_FILE": write("keyring.json", "{}"), buildID: "b1",
		databasePasswordFile: write("password", "secret\n"), budgetFile: write("budget.yaml", budgetConfig),
	}
}

func TestRun_WorkflowModeRejects(t *testing.T) {
	// 설정이 모두 맞으면 다음 단계인 키 파일까지 간다
	err := run(t.Context(), getenv(workflowEnv(t)), nil)
	if _, ok := errors.AsType[*codec.KeyringError](err); !ok {
		t.Fatalf("오류 %v, 기대값은 *codec.KeyringError", err)
	}
	broken := t.TempDir()
	if err := os.CopyFS(broken, os.DirFS("../../examples/bots")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(broken, "doc-answer", "bot.yaml"), []byte("id: doc-answer\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct{ key, value, want string }{
		"모르는 모드":     {mode, "workflows", mode},
		"activity":   {mode, "activity", mode},
		"기록 큐":       {"WORKER_TASK_QUEUE", "record", `받을 수 없는 큐 "record"`},
		"게시 큐":       {"WORKER_TASK_QUEUE", "publisher", `받을 수 없는 큐 "publisher"`},
		"디스패처 큐":     {"WORKER_TASK_QUEUE", "dispatcher", `받을 수 없는 큐 "dispatcher"`},
		"모르는 큐":      {"WORKER_TASK_QUEUE", "cor", `모르는 작업 큐 "cor"`},
		"검사에 걸린 정의":  {"BOTS_DIR", broken, "doc-answer"},
		"DB 비밀번호 없음": {databasePasswordFile, "", databasePasswordFile},
		"예산 설정 없음":   {budgetFile, "", budgetFile},
		"빌드 id 없음":   {buildID, "", buildID},
	}
	for _, name := range []string{
		modelKeyFile, toolProxy, "AGENT_LAUNCHER", "AGENT_POLICY_DIR", "AGENT_WORK_DIR", "AGENT_PASS_ENV",
		"AGENT_MEMORY_LIMIT_BYTES", "AGENT_MAX_CONCURRENT", "PUBLISHER_SLACK_TOKEN_FILES", "PUBLISHER_GITHUB_TOKEN_FILE",
	} {
		cases[name] = struct{ key, value, want string }{name, "x", name}
	}
	for name, c := range cases {
		values := workflowEnv(t)
		values[c.key] = c.value
		err := run(t.Context(), getenv(values), nil)
		if _, ok := errors.AsType[*codec.KeyringError](err); ok || err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: 오류 %v, 기대값 %q", name, err, c.want)
		}
	}
}

// 워크플로 워커는 활동을 받지 않고 빌드에 고정된다. agent와 전용 워커의 큐도 받는다.
func TestWorkflowOptions(t *testing.T) {
	for _, queue := range []string{"core", "agent", "domain-docs-team"} {
		o, err := workflowOptions(queue, "../../examples/bots", "b1")
		if err != nil {
			t.Fatal(err)
		}
		want := worker.WorkerDeploymentVersion{DeploymentName: queue, BuildID: "b1"}
		if !o.LocalActivityWorkerOnly || o.DisableWorkflowWorker || o.WorkerStopTimeout != 10*time.Second ||
			!o.DeploymentOptions.UseVersioning || o.DeploymentOptions.Version != want ||
			o.DeploymentOptions.DefaultVersioningBehavior != workflow.VersioningBehaviorPinned {
			t.Errorf("%s: 설정 %+v", queue, o)
		}
	}
}
