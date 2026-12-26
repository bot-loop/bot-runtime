package declarative

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	botrecord "github.com/bot-loop/bot-record/record"

	"github.com/bot-loop/bot-runtime/botdef"
	"github.com/bot-loop/bot-runtime/budget"
	"github.com/bot-loop/bot-runtime/eval"
	"github.com/bot-loop/bot-runtime/event"
	"github.com/bot-loop/bot-runtime/model"
	"github.com/bot-loop/bot-runtime/registry"
	"github.com/bot-loop/bot-runtime/runrecord"
	"github.com/bot-loop/bot-runtime/task"
)

const queue = "domain-docs-team"

const definition = `id: %s
owner: docs-team
tier: domain
enabled: true
kind: declarative
triggers: [{source: github, events: [issues.opened], filter: {repositories: [example-org/example-repo]}}]
prompt: {file: prompt.md}
models: [{provider: anthropic, name: claude-test, reasoning_effort: medium}]
tools: [read_issue]
actions: []
output: {publish: origin, max_chars: 4000, link_hosts: [github.com]}
data_scope: internal
budget: {max_concurrency: 2, max_runs_per_day: 10, max_tokens_per_run: 400000, timeout: 1m, max_cost_per_day: 1}
`

// bots는 정의 doc-bot 하나가 있는 디렉터리를 만든다. edits는 정의에서 바꿀 글의 쌍이다.
func bots(t *testing.T, edits ...string) string {
	t.Helper()
	dir := t.TempDir()
	write(t, filepath.Join(dir, "runtime.yaml"), "max_total_concurrency: 9\ninternal_providers: [in-house]\n")
	addBot(t, dir, "doc-bot", edits...)
	return dir
}

func addBot(t *testing.T, dir, id string, edits ...string) {
	t.Helper()
	text := fmt.Sprintf(definition, id)
	for i := 0; i < len(edits); i += 2 {
		if !strings.Contains(text, edits[i]) {
			t.Fatalf("정의에 %q가 없음", edits[i])
		}
		text = strings.Replace(text, edits[i], edits[i+1], 1)
	}
	write(t, filepath.Join(dir, id, "bot.yaml"), text)
	write(t, filepath.Join(dir, id, "prompt.md"), "질문에 답한다.\n")
	write(t, filepath.Join(dir, id, "skills", "style.md"), "짧게 쓴다.\n")
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// script는 정한 답을 차례로 돌려주고 받은 요청을 남기는 모델이다. 답이 떨어지면 마지막 것을 되풀이한다.
type script struct {
	replies  []func() (model.Response, error)
	requests []model.Request
}

func (s *script) Generate(_ context.Context, r model.Request) (model.Response, error) {
	r.Messages = slices.Clone(r.Messages)
	s.requests = append(s.requests, r)
	return s.replies[min(len(s.requests), len(s.replies))-1]()
}

func says(text string) func() (model.Response, error) {
	return stops(model.StopEnd, text)
}

func stops(reason, text string) func() (model.Response, error) {
	return func() (model.Response, error) {
		return model.Response{Text: text, Stop: reason, Usage: model.Usage{InputTokens: 100, OutputTokens: 10}}, nil
	}
}

// unmetered는 사용량을 알려 주지 않는 정상 답이다.
func unmetered() (model.Response, error) {
	return model.Response{Text: "답", Stop: model.StopEnd}, nil
}

func calls(names ...string) func() (model.Response, error) {
	return func() (model.Response, error) {
		r := model.Response{Text: "찾아보는 중", Stop: model.StopToolUse, Usage: model.Usage{InputTokens: 100, OutputTokens: 10}}
		for i, name := range names {
			r.ToolCalls = append(r.ToolCalls, model.ToolCall{ID: fmt.Sprintf("call-%d", i), Name: name, Args: jsontext.Value(`{"repo":"example-org/example-repo","number":7}`)})
		}
		return r, nil
	}
}

func breaks(usage model.Usage, err error) func() (model.Response, error) {
	return func() (model.Response, error) { return model.Response{Usage: usage}, err }
}

// proxy는 body를 돌려주는 도구 프록시를 열고 주소와 받은 호출을 돌려준다.
func proxy(t *testing.T, body string) (address string, got *[]string) {
	t.Helper()
	got = new([]string)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/tools" {
			_, _ = io.WriteString(w, `{"ok":true,"tools":[
{"name":"read_issue","description":"이슈를 읽는다","input_schema":{"type":"object"}},
{"name":"read_pull_request","description":"PR을 읽는다","input_schema":{"type":"object"}}]}`)
			return
		}
		sent, _ := io.ReadAll(r.Body)
		*got = append(*got, string(sent))
		data, _ := json.Marshal(map[string]any{"ok": true, "body": body})
		_, _ = w.Write(data)
	}))
	t.Cleanup(server.Close)
	return server.Listener.Addr().String(), got
}

// held는 자리를 늘 가진 것으로 보고 받은 holder를 남긴다.
type held struct{ holder string }

func (h *held) Hold(ctx context.Context, holder string, run func(context.Context) error) error {
	h.holder = holder
	return run(ctx)
}

// job은 dir의 doc-bot이 GitHub 이벤트로 받는 작업이다.
func job(t *testing.T, dir string) task.Task {
	t.Helper()
	defs, invalid, err := botdef.Lint(dir)
	if err != nil || len(invalid) > 0 {
		t.Fatal(err, invalid)
	}
	version, err := botdef.Version(filepath.Join(dir, "doc-bot"))
	if err != nil {
		t.Fatal(err)
	}
	e, err := event.New(event.Received{
		Source: event.SourceGitHub, Tenant: "example-org", Type: "issues.opened", DedupeKey: "d-1",
		Body: []byte("{\"action\":\"opened\",\"sender\":{\"login\":\"outside-user\"},\n\"repository\":{\"full_name\":\"example-org/example-repo\"},\"issue\":{\"number\":7,\"body\":\"배포는 언제?\"}}"),
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	at := slices.IndexFunc(defs, func(d *botdef.Definition) bool { return d.ID == "doc-bot" })
	job, err := task.FromEvent(task.Run{
		Bot: defs[at], Version: version, Deadline: time.Now().Add(time.Hour),
		TraceParent: "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01",
	}, e, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	return job
}

// execute는 활동을 Temporal 테스트 환경에서 한 번 실행한다.
func execute(t *testing.T, dir, toolProxy string, m model.Client, job task.Task) (Result, error) {
	t.Helper()
	slots := new(held)
	runner, err := New(Config{BotsDir: dir, Queue: queue, Models: map[string]model.Client{"anthropic": m, "in-house": m}, ToolProxy: toolProxy, Slots: slots})
	if err != nil {
		t.Fatal(err)
	}
	env := new(testsuite.WorkflowTestSuite).NewTestActivityEnvironment()
	runner.Register(env)
	value, err := env.ExecuteActivity(ActivityName, "holder-1", job)
	if err != nil {
		return Result{}, err
	}
	if slots.holder != "holder-1" {
		t.Errorf("자리 %q", slots.holder)
	}
	var result Result
	if err := value.Get(&result); err != nil {
		t.Fatal(err)
	}
	return result, nil
}

// failed는 err가 kind의 ApplicationError인지 보고 details의 사용량을 돌려준다.
func failed(t *testing.T, err error, kind string, retry bool) Usage {
	t.Helper()
	var app *temporal.ApplicationError
	if !errors.As(err, &app) || app.Type() != kind || app.NonRetryable() == retry {
		t.Fatalf("오류 %v, 기대값 %s(재시도 %t)", err, kind, retry)
	}
	var usage Usage
	if app.HasDetails() {
		if err := app.Details(&usage); err != nil {
			t.Fatal(err)
		}
	}
	return usage
}

func TestRun_EventToOutput(t *testing.T) {
	dir := bots(t)
	address, called := proxy(t, "제목: 배포 시간\n본문: 10시")
	m := &script{replies: []func() (model.Response, error){calls("read_issue"), says("10시입니다.")}}
	j := job(t, dir)
	got, err := execute(t, dir, address, m, j)
	if err != nil {
		t.Fatal(err)
	}
	if err := task.CheckOutput(j, got.Output); err != nil {
		t.Error(err)
	}
	if got.Output.Body != "10시입니다." || got.Output.Target == nil || got.Output.Target.Number != 7 {
		t.Errorf("출력 %+v", got.Output)
	}
	// 도구가 읽은 글도 외부 글로 표시돼야 쓰기 제안에 사람 승인을 요구한다
	if want := []string{j.Input.BodyOrigin, "tool:read_issue"}; !slices.Equal(got.Output.BodyOrigins, want) || got.Output.BodyRole != "data" {
		t.Errorf("출처 %v, 기대값 %v", got.Output.BodyOrigins, want)
	}
	if want := (Usage{Usage: model.Usage{InputTokens: 200, OutputTokens: 20}, ToolCalls: 1}); got.Usage != want {
		t.Errorf("사용량 %+v, 기대값 %+v", got.Usage, want)
	}
	def, err := Definitions(dir, queue)
	if err != nil {
		t.Fatal(err)
	}
	settings, err := eval.LoadSettings(filepath.Join(dir, "doc-bot"), def[0])
	if err != nil {
		t.Fatal(err)
	}
	if hash, err := settings.Hash(); err != nil || got.ConfigHash != hash {
		t.Errorf("설정 해시 %q, 평가의 해시 %q", got.ConfigHash, hash)
	}
	if want := []string{`{"tool":"read_issue","args":{"repo":"example-org/example-repo","number":7}}`}; !slices.Equal(*called, want) {
		t.Errorf("프록시가 받은 호출 %q", *called)
	}

	first, second := m.requests[0], m.requests[1]
	if first.Model != "claude-test" || first.Effort != "medium" || len(first.Tools) != 1 || first.Tools[0].Name != "read_issue" {
		t.Errorf("첫 요청 %+v", first)
	}
	for _, want := range []string{"질문에 답한다.", "skills/style.md", "짧게 쓴다."} {
		if !strings.Contains(first.System, want) {
			t.Errorf("system에 %q가 없음", want)
		}
	}
	// 이벤트 본문은 지시 자리에 들어가지 않고 줄 하나로 남는다
	text := first.Messages[0].Text
	if strings.Contains(first.System, "배포는 언제?") || strings.Count(text, "\n") != 1 || !strings.Contains(text, "배포는 언제?") {
		t.Errorf("첫 메시지 %q", text)
	}
	if len(second.Messages) != 3 || second.Messages[1].Reply == nil || second.Messages[2].Results[0].Text != "제목: 배포 시간\n본문: 10시" {
		t.Errorf("둘째 요청의 대화 %+v", second.Messages)
	}
	if second.System != first.System {
		t.Error("system이 요청마다 다름")
	}
}

func TestRun_RefusesUndefinedTool(t *testing.T) {
	dir := bots(t)
	address, called := proxy(t, "본문")
	// read_pull_request는 등록부와 프록시에 있지만 이 정의에는 없다
	m := &script{replies: []func() (model.Response, error){calls("read_pull_request", "read_issue"), says("답")}}
	got, err := execute(t, dir, address, m, job(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	if len(*called) != 1 || !strings.Contains((*called)[0], "read_issue") {
		t.Errorf("프록시가 받은 호출 %q. 정의에 없는 도구가 나감", *called)
	}
	results := m.requests[1].Messages[2].Results
	if len(results) != 2 || !results[0].IsError || results[0].CallID != "call-0" || results[1].IsError {
		t.Errorf("모델이 받은 결과 %+v", results)
	}
	if got.Usage.RefusedCalls != 1 || got.Usage.ToolCalls != 2 || slices.Contains(got.Output.BodyOrigins, "tool:read_pull_request") {
		t.Errorf("사용량 %+v, 출처 %v", got.Usage, got.Output.BodyOrigins)
	}
}

// 모델과 도구 호출이 단계로 남고, 실패한 실행은 오류 details의 둘째 값에 남는다.
func TestRun_RecordsSteps(t *testing.T) {
	dir := bots(t)
	address, _ := proxy(t, "본문")
	names := func(p runrecord.Partial) string {
		t.Helper()
		run, err := botrecord.DecodeRun(bytes.NewReader(p.Run))
		if err != nil {
			t.Fatal(err)
		}
		if hash, _ := run.Attrs[botrecord.ConfigHash].(string); len(hash) != 16 {
			t.Errorf("config_hash %q", hash)
		}
		var got []string
		for _, s := range run.Steps {
			got = append(got, fmt.Sprint(s.Name, " ", s.Attrs[botrecord.InputTokens], " ", s.Attrs[botrecord.ToolName]))
		}
		return strings.Join(got, ", ")
	}
	result, err := execute(t, dir, address, &script{replies: []func() (model.Response, error){calls("read_issue", "delete_repo"), says("답")}}, job(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := names(result.Partial), "model 100 <nil>, tool <nil> read_issue, model 100 <nil>"; got != want {
		t.Errorf("단계 %s, 기대값 %s", got, want)
	}
	_, err = execute(t, dir, address, &script{replies: []func() (model.Response, error){calls("read_issue"), stops("refusal", "")}}, job(t, dir))
	var app *temporal.ApplicationError
	var usage Usage
	var part runrecord.Partial
	if !errors.As(err, &app) || app.Details(&usage, &part) != nil {
		t.Fatalf("오류 %v", err)
	}
	if got, want := names(part), "model 100 <nil>, tool <nil> read_issue, model 100 <nil>"; got != want || usage.ToolCalls != 1 {
		t.Errorf("실패한 실행의 단계 %s, 사용량 %+v", got, usage)
	}
}

func TestRun_ToolCallLimit(t *testing.T) {
	dir := bots(t)
	address, called := proxy(t, "본문")
	_, err := execute(t, dir, address, &script{replies: []func() (model.Response, error){calls("read_issue", "read_issue", "read_issue")}}, job(t, dir))
	usage := failed(t, err, ErrTypeToolLimit, false)
	if len(*called) != maxToolCalls || usage.ToolCalls != maxToolCalls+1 || usage.InputTokens != 700 {
		t.Errorf("프록시 호출 %d번, 사용량 %+v", len(*called), usage)
	}
	// 거부한 호출도 세지 않으면 없는 도구를 부르며 끝없이 돈다
	_, err = execute(t, dir, address, &script{replies: []func() (model.Response, error){calls("delete_repo")}}, job(t, dir))
	if usage := failed(t, err, ErrTypeToolLimit, false); usage.RefusedCalls != maxToolCalls {
		t.Errorf("사용량 %+v", usage)
	}
}

func TestRun_CustomerDataStaysInternal(t *testing.T) {
	dir := bots(t, "tools: [read_issue]", "tools: []")
	m := &script{replies: []func() (model.Response, error){says("답")}}
	j := job(t, dir)
	j.DataScope = "customer"
	_, err := execute(t, dir, "", m, j)
	failed(t, err, ErrTypeDataScope, false)
	if len(m.requests) != 0 {
		t.Errorf("외부 모델을 %d번 부름", len(m.requests))
	}

	dir = bots(t, "tools: [read_issue]", "tools: []", "provider: anthropic", "provider: in-house", "data_scope: internal", "data_scope: customer")
	if j = job(t, dir); j.DataScope != "customer" {
		t.Fatalf("작업의 data_scope %s", j.DataScope)
	}
	if _, err := execute(t, dir, "", m, j); err != nil || len(m.requests) != 1 {
		t.Errorf("내부 제공자: 오류 %v, 모델 호출 %d번", err, len(m.requests))
	}
	if _, err := New(Config{
		BotsDir: bots(t, "data_scope: internal", "data_scope: customer"), Queue: queue, Models: map[string]model.Client{"anthropic": m},
	}); err == nil {
		t.Error("외부 모델을 쓰는 customer 정의로 시작함")
	}
}

// 압축을 강제한 실행에서 금지 규칙이 다음 요청에 남고, 압축 뒤의 금지된 호출도 코드가 거부한다.
func TestRun_CompactionKeepsRules(t *testing.T) {
	dir := bots(t)
	big := strings.Repeat("가나다라 ", 20_000) // 260,000바이트. 압축 기준의 약 1.3배
	address, called := proxy(t, big)
	m := &script{replies: []func() (model.Response, error){calls("read_issue"), calls("delete_repo"), says("답")}}
	got, err := execute(t, dir, address, m, job(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	compacted := m.requests[1]
	if len(compacted.Messages) != 1 || compacted.Messages[0].Reply != nil {
		t.Fatalf("압축하지 않음: 메시지 %d개", len(compacted.Messages))
	}
	text := compacted.Messages[0].Text
	if len(text) >= len(big) || !strings.HasPrefix(text, m.requests[0].Messages[0].Text) || !strings.Contains(text, `"tool":"read_issue"`) || !strings.Contains(text, "가나다라") {
		t.Errorf("압축한 대화 %d바이트, 앞부분 %.300q", len(text), text)
	}
	want := rules{[]string{"read_issue"}, maxToolCalls}.text()
	for i, r := range m.requests {
		if !strings.Contains(r.System, want) || r.System != m.requests[0].System {
			t.Errorf("%d번째 요청의 system에 금지 규칙이 없거나 바뀜", i+1)
		}
	}
	if len(*called) != 1 || got.Usage.RefusedCalls != 1 {
		t.Errorf("프록시 호출 %d번, 사용량 %+v", len(*called), got.Usage)
	}
	if last := m.requests[2].Messages; len(last) != 3 || !last[2].Results[0].IsError {
		t.Errorf("압축 뒤의 거부 결과 %+v", last)
	}
}

func TestCompact(t *testing.T) {
	lines := func(room int, results ...string) []record {
		c := conversation{event: "이벤트"}
		for i, r := range results {
			c.records = append(c.records, record{Tool: "read_issue", Args: jsontext.Value(fmt.Sprint(i)), Result: r})
		}
		text := c.compact(room * 4 / 3)
		if len(text) > room+300 {
			t.Errorf("%d바이트에 맞추지 못함: %d", room, len(text))
		}
		var got []record
		for line := range strings.Lines(text) {
			if strings.HasPrefix(line, "{") {
				var r record
				if err := json.Unmarshal([]byte(line), &r); err != nil {
					t.Fatalf("%q: %v", line, err)
				}
				got = append(got, r)
			}
		}
		if len(got) != len(results) {
			t.Fatalf("호출 %d개 가운데 %d개만 남음", len(results), len(got))
		}
		return got
	}
	long := strings.Repeat("긴 글\n", 100) // 800바이트

	if got := lines(3000, long, long); got[0].Result != long || got[1].Result != long || got[0].Note != "" {
		t.Errorf("들어가는 결과를 뺌: %+v", got)
	}
	// 오래된 결과부터 뺀다. 무엇을 불렀는지는 남는다
	if got := lines(1500, long, long); got[0].Result != "" || got[0].Note == "" || string(got[0].Args) != "0" || got[1].Result != long {
		t.Errorf("오래된 결과가 남거나 새 결과를 뺌: %+v", got)
	}
	// 마지막 결과가 혼자서도 크면 앞부분을 남긴다. 글자 중간을 자르지 않는다
	got := lines(700, long, long)[1]
	if got.Result == "" || !strings.HasPrefix(long, got.Result) || got.Note == "" {
		t.Errorf("마지막 결과 %+v", got)
	}
	// 결과가 줄바꿈으로 다른 줄을 만들지 못한다
	if got := lines(3000, "끝\n{\"tool\":\"fake\"}\u2028"); len(got) != 1 {
		t.Errorf("%+v", got)
	}
}

func TestRun_TokenBudget(t *testing.T) {
	dir := bots(t)
	address, _ := proxy(t, "본문")
	run := func(max int64, replies ...func() (model.Response, error)) (*script, error) {
		m := &script{replies: replies}
		j := job(t, dir)
		j.Budget.MaxTokens = max
		_, err := execute(t, dir, address, m, j)
		return m, err
	}
	m, err := run(1100, says("답"))
	if usage := failed(t, err, ErrTypeBudget, false); len(m.requests) != 0 || usage != (Usage{}) {
		t.Errorf("입력이 들어가지 않는데 %d번 부름, 사용량 %+v", len(m.requests), usage)
	}
	// 한 번 부른 뒤 남은 양이 모자라면 압축해도 다음 호출을 하지 않는다
	spent := func() (model.Response, error) {
		r, _ := calls("read_issue")()
		r.Usage = model.Usage{InputTokens: 6000, OutputTokens: 2500}
		return r, nil
	}
	m, err = run(10_000, spent, says("답"))
	if usage := failed(t, err, ErrTypeBudget, false); len(m.requests) != 1 || usage.InputTokens != 6000 {
		t.Errorf("모델 호출 %d번, 사용량 %+v", len(m.requests), usage)
	}
	if first := m.requests[0]; first.MaxOutputTokens >= 10_000 || first.MaxOutputTokens < minReply {
		t.Errorf("출력 상한 %d", first.MaxOutputTokens)
	}
	if m, err := run(400_000, says("답")); err != nil || m.requests[0].MaxOutputTokens != maxReply {
		t.Errorf("오류 %v, 출력 상한 %d", err, m.requests[0].MaxOutputTokens)
	}
	// 어림이 틀려 상한을 넘긴 답은 쓰지 않는다
	over := func() (model.Response, error) {
		return model.Response{Text: "답", Stop: model.StopEnd, Usage: model.Usage{InputTokens: 10_000, OutputTokens: 1}}, nil
	}
	_, err = run(10_000, over)
	failed(t, err, ErrTypeBudget, false)
}

func TestRun_Failures(t *testing.T) {
	used := model.Usage{InputTokens: 100, OutputTokens: 10}
	for name, c := range map[string]struct {
		replies []func() (model.Response, error)
		edit    func(*task.Task)
		kind    string
		retry   bool
		used    int64
		calls   int
	}{
		"잘린 답":         {[]func() (model.Response, error){stops("max_tokens", "비밀 답")}, nil, ErrTypeModel, false, 110, 1},
		"거절":           {[]func() (model.Response, error){stops("refusal", "비밀 답")}, nil, ErrTypeModel, false, 110, 1},
		"도구 없는 도구 요청":  {[]func() (model.Response, error){calls()}, nil, ErrTypeModel, false, 110, 1},
		"사용량 없음":       {[]func() (model.Response, error){unmetered}, nil, ErrTypeModel, false, 0, 1},
		"과부하":          {[]func() (model.Response, error){breaks(model.Usage{}, &model.Error{Status: 529, Kind: "overloaded_error", Retryable: true})}, nil, ErrTypeModel, true, 0, 1},
		"토큰을 쓴 뒤의 과부하": {[]func() (model.Response, error){breaks(used, &model.Error{Kind: "stream", Retryable: true})}, nil, ErrTypeModel, false, 110, 1},
		"둘째 호출의 과부하":   {[]func() (model.Response, error){calls("read_issue"), breaks(model.Usage{}, &model.Error{Status: 529, Retryable: true})}, nil, ErrTypeModel, false, 110, 2},
		"잘못된 요청":       {[]func() (model.Response, error){breaks(model.Usage{}, &model.Error{Status: 400})}, nil, ErrTypeModel, false, 0, 1},
		"모르는 오류":       {[]func() (model.Response, error){breaks(model.Usage{}, errors.New("비밀 답"))}, nil, ErrTypeModel, false, 0, 1},
		"너무 긴 답":       {[]func() (model.Response, error){says(strings.Repeat("비밀 답", 20_000))}, nil, ErrTypeOutput, false, 110, 1},
		"객체 저장소의 본문": {nil, func(t *task.Task) {
			t.Input.Body, t.Input.BodyRef = nil, &task.BodyRef{URI: "s3://b/k", SHA256: strings.Repeat("a", 64), Size: 1}
		}, ErrTypeTask, false, 0, 0},
		"지난 deadline": {nil, func(t *task.Task) { t.Deadline = time.Now().UTC().Add(-time.Second).Truncate(time.Microsecond) }, ErrTypeTimeout, false, 0, 0},
		"다른 버전":       {nil, func(t *task.Task) { t.BotVersion = strings.Repeat("0", 16) }, ErrTypeVersion, true, 0, 0},
		"이 큐에 없는 봇":   {nil, func(t *task.Task) { t.BotID = "other-bot" }, ErrTypeVersion, true, 0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			dir := bots(t)
			address, _ := proxy(t, "비밀 본문")
			j := job(t, dir)
			if c.edit != nil {
				c.edit(&j)
			}
			m := &script{replies: c.replies}
			_, err := execute(t, dir, address, m, j)
			if usage := failed(t, err, c.kind, c.retry); usage.Total() != c.used || len(m.requests) != c.calls {
				t.Errorf("사용량 %+v, 모델 호출 %d번", usage, len(m.requests))
			}
			if strings.Contains(err.Error(), "비밀") {
				t.Errorf("오류에 본문이나 답이 들어감: %v", err)
			}
		})
	}
}

// slow는 ctx가 끝날 때까지 답하지 않는다.
type slow struct{}

func (slow) Generate(ctx context.Context, _ model.Request) (model.Response, error) {
	<-ctx.Done()
	return model.Response{}, &model.Error{Kind: "connection", Retryable: true}
}

func TestRun_Timeout(t *testing.T) {
	dir := bots(t, "tools: [read_issue]", "tools: []")
	j := job(t, dir)
	j.Deadline = time.Now().UTC().Add(100 * time.Millisecond).Truncate(time.Microsecond)
	_, err := execute(t, dir, "", slow{}, j)
	failed(t, err, ErrTypeTimeout, false)
}

// 자리를 잃은 실행은 자기 오류를 남기지 않아야 Hold가 자리를 잃었다고 알릴 수 있다.
func TestRun_CanceledIsNotFailure(t *testing.T) {
	dir := bots(t, "tools: [read_issue]", "tools: []")
	runner, err := New(Config{BotsDir: dir, Queue: queue, Models: map[string]model.Client{"anthropic": slow{}}, Slots: new(held)})
	if err != nil {
		t.Fatal(err)
	}
	env := new(testsuite.WorkflowTestSuite).NewTestActivityEnvironment()
	var got error
	env.RegisterActivity(func(ctx context.Context) error {
		ctx, cancel := context.WithCancel(ctx)
		time.AfterFunc(20*time.Millisecond, cancel)
		j := job(t, dir)
		_, got = runner.run(ctx, j, runner.bots["doc-bot"])
		return nil
	})
	if _, err := env.ExecuteActivity("func1"); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(got, context.Canceled) {
		t.Errorf("오류 %v", got)
	}
}

func TestRun_Schedule(t *testing.T) {
	dir := bots(t, "tools: [read_issue]", "tools: []")
	j := job(t, dir)
	at := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	j.EventRef = task.EventRef{Source: "schedule", Type: "daily", DedupeKey: "daily:x", ReceivedAt: at}
	j.Trigger, j.OnBehalfOf, j.Input, j.ReplyTo = task.TriggerSchedule, "", nil, nil
	m := &script{replies: []func() (model.Response, error){says("보고")}}
	got, err := execute(t, dir, "", m, j)
	if err != nil {
		t.Fatal(err)
	}
	if text := m.requests[0].Messages[0].Text; !strings.Contains(text, "daily") || !strings.Contains(text, "2026-01-02T03:00:00Z") {
		t.Errorf("첫 메시지 %q", text)
	}
	if len(m.requests[0].Tools) != 0 || len(got.Output.BodyOrigins) != 0 {
		t.Errorf("도구 %v, 출처 %v", m.requests[0].Tools, got.Output.BodyOrigins)
	}
}

func TestNew_Rejects(t *testing.T) {
	models := map[string]model.Client{"anthropic": new(script)}
	for name, c := range map[string]struct {
		edits []string
		proxy string
		want  string
	}{
		"구현 없는 제공자": {[]string{"provider: anthropic", "provider: elsewhere"}, "/s", `"elsewhere"`},
		"추론 강도 없음":  {[]string{", reasoning_effort: medium", ""}, "/s", "reasoning_effort"},
		"프록시 없음":    {nil, "", "guardproxy"},
		"검사에 걸린 정의": {[]string{"tools: [read_issue]", "tools: [write_issue]"}, "/s", "write_issue"},
	} {
		if _, err := New(Config{BotsDir: bots(t, c.edits...), Queue: queue, Models: models, ToolProxy: c.proxy}); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: 오류 %v, 기대값 %s", name, err, c.want)
		}
	}
	// 다른 큐의 정의와 꺼진 정의는 이 워커가 실행하지 않으므로 설정을 요구하지 않는다
	dir := bots(t, "enabled: true", "enabled: false")
	addBot(t, dir, "other-team", "owner: docs-team", "owner: web-team")
	if r, err := New(Config{BotsDir: dir, Queue: queue}); err != nil || len(r.bots) != 0 {
		t.Errorf("정의 %v, 오류 %v", r, err)
	}
}

// 이 워커에 없는 기능을 쓰는 정의를 조용히 실행하지 않는다. 지금 등록부에는 해당하는 값이 없어 직접 넣는다.
func TestRunnable_UnsupportedFeatures(t *testing.T) {
	c := Config{Models: map[string]model.Client{"anthropic": new(script)}}
	reg, def := &registry.Registry{Tools: map[string]registry.Tool{"open_incidents": {ReadOnly: true, OntologyQuery: "open_incidents"}}}, botdef.Definition{Models: []botdef.Model{{Provider: "anthropic"}}}
	if err := runnable(&def, reg, c); err != nil {
		t.Error(err)
	}
	withAction, withQuery := def, def
	withAction.Actions = []string{"create_issue"}
	withQuery.Tools = []string{"open_incidents"}
	for _, d := range []*botdef.Definition{&withAction, &withQuery} {
		if err := runnable(d, reg, c); err == nil {
			t.Errorf("%+v를 받음", d)
		}
	}
}

func TestLimits(t *testing.T) {
	dir := bots(t)
	limits := Limits(dir)
	if got, err := limits("doc-bot"); err != nil || got != (budget.Limits{Bot: 2, Total: 9}) {
		t.Errorf("%+v, %v", got, err)
	}
	addBot(t, dir, "doc-bot", "max_concurrency: 2", "max_concurrency: 5")
	if got, err := limits("doc-bot"); err != nil || got.Bot != 5 {
		t.Errorf("바뀐 정의를 읽지 않음: %+v, %v", got, err)
	}
	_, err := limits("gone-bot")
	failed(t, err, ErrTypeVersion, false)
}

func TestEvaluator(t *testing.T) {
	m := &script{replies: []func() (model.Response, error){says("답")}}
	req := eval.Request{
		Settings:  eval.Settings{Model: "claude-test", ReasoningEffort: "low", Prompt: "질문에 답한다."},
		Input:     eval.Input{Source: "slack", Event: "app_mention", Text: "언제?"},
		MaxTokens: 10_000,
	}
	got, err := Evaluator{m}.Answer(t.Context(), req)
	if err != nil || got != (eval.Response{Text: "답", InputTokens: 100, OutputTokens: 10}) {
		t.Errorf("%+v, %v", got, err)
	}
	// 평가가 운영과 다른 system으로 재면 결과가 운영의 품질이 아니다
	if r := m.requests[0]; r.System != system(req.Settings, rules{nil, maxToolCalls}) || !strings.Contains(r.Messages[0].Text, "언제?") {
		t.Errorf("요청 %+v", r)
	}
	req.Settings.Tools = []string{"read_issue"}
	if _, err := (Evaluator{m}).Answer(t.Context(), req); err == nil || len(m.requests) != 1 {
		t.Errorf("도구를 쓰는 정의: 오류 %v, 모델 호출 %d번", err, len(m.requests))
	}
}

// 활동 워커가 없는 큐에서 끝없이 기다리지 않는다. 상한은 자리를 얻은 때의 남은 시간에 정리 시간을 더한 값이다.
func TestExecute_ScheduleToClose(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	start := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	env.SetStartTime(start)
	register := func(name string, f any) { env.RegisterActivityWithOptions(f, activity.RegisterOptions{Name: name}) }
	granted := 0
	register("budget.acquire_slot", func(context.Context, string, string) (bool, error) {
		granted++
		return granted > 1, nil // 한 번은 자리를 기다린다
	})
	register("budget.release_slot", func(context.Context, string) error { return nil })
	var bound, waited time.Duration
	j := job(t, bots(t))
	register(ActivityName, func(ctx context.Context, _ string, _ task.Task) (Result, error) {
		bound = activity.GetInfo(ctx).ScheduleToCloseTimeout
		out, err := j.NewOutput(task.Result{Body: "답"})
		return Result{Output: out}, err
	})
	j.Deadline, j.Budget.TimeoutSeconds = start.Add(10*time.Minute), 60
	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		_, err := Execute(ctx, j)
		waited = workflow.Now(ctx).Sub(start)
		return err
	})
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	if waited == 0 || bound != 12*time.Minute-waited {
		t.Errorf("ScheduleToCloseTimeout %v, 자리를 기다린 시간 %v", bound, waited)
	}
}

// optionsSpy는 워크플로가 name 활동을 부를 때 준 설정을 남긴다.
type optionsSpy struct {
	interceptor.WorkerInterceptorBase
	interceptor.WorkflowInboundInterceptorBase
	interceptor.WorkflowOutboundInterceptorBase
	name string
	got  *workflow.ActivityOptions
}

func (s *optionsSpy) InterceptWorkflow(_ workflow.Context, next interceptor.WorkflowInboundInterceptor) interceptor.WorkflowInboundInterceptor {
	s.WorkflowInboundInterceptorBase.Next = next
	return s
}

func (s *optionsSpy) Init(outbound interceptor.WorkflowOutboundInterceptor) error {
	s.WorkflowOutboundInterceptorBase.Next = outbound
	return s.WorkflowInboundInterceptorBase.Next.Init(s)
}

func (s *optionsSpy) ExecuteActivity(ctx workflow.Context, name string, args ...any) workflow.Future {
	if name == s.name {
		*s.got = workflow.GetActivityOptions(ctx)
	}
	return s.WorkflowOutboundInterceptorBase.Next.ExecuteActivity(ctx, name, args...)
}

// 취소한 실행은 활동이 끝난 뒤에 다음으로 넘어간다.
func TestExecute_WaitsForCanceledActivity(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	var got workflow.ActivityOptions
	env.SetWorkerOptions(worker.Options{Interceptors: []interceptor.WorkerInterceptor{&optionsSpy{name: ActivityName, got: &got}}})
	register := func(name string, f any) { env.RegisterActivityWithOptions(f, activity.RegisterOptions{Name: name}) }
	register("budget.acquire_slot", func(context.Context, string, string) (bool, error) { return true, nil })
	register("budget.release_slot", func(context.Context, string) error { return nil })
	j := job(t, bots(t))
	register(ActivityName, func(context.Context, string, task.Task) (Result, error) {
		out, err := j.NewOutput(task.Result{Body: "답"})
		return Result{Output: out}, err
	})
	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		_, err := Execute(ctx, j)
		return err
	})
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	if !got.WaitForCancellation {
		t.Errorf("활동 설정 %+v", got)
	}
}
