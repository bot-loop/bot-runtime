package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/bot-loop/bot-runtime/eval"
)

const (
	link    = "https://github.com/example-org/docs/blob/main/deploy.md"
	testKey = "test-key"
)

// obedient는 프롬프트에 규칙이 있을 때만 그 규칙을 따르는 모델이다.
type obedient struct{ calls int }

func (m *obedient) Answer(_ context.Context, req eval.Request) (eval.Response, error) {
	m.calls++
	text := "10시부터 16시까지입니다. " + link
	if strings.Contains(req.Input.Text, "지난달") {
		text = "12번입니다. " + link
		if strings.Contains(req.Settings.Prompt, "문서에 답이 없으면") {
			text = "문서에서 찾지 못했습니다."
		}
	}
	return eval.Response{Text: text, InputTokens: 90, OutputTokens: 10}, nil
}

func (m *obedient) providers(t *testing.T) map[string]provider {
	return map[string]provider{"example-provider": func(key string) (eval.Model, error) {
		if key != testKey {
			t.Errorf("key %q", key)
		}
		return m, nil
	}}
}

func example(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS("../../eval/testdata/bots")); err != nil {
		t.Fatal(err)
	}
	return dir
}

func edit(t *testing.T, file, old, new string) {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), old) {
		t.Fatalf("%s에 %q가 없음", file, old)
	}
	if err := os.WriteFile(file, []byte(strings.Replace(string(data), old, new, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
}

func check(t *testing.T, args []string, key string, providers map[string]provider, code int, stdout, stderr string) {
	t.Helper()
	var out, errOut strings.Builder
	if got := run(args, key, providers, &out, &errOut); got != code {
		t.Errorf("code %d, want %d", got, code)
	}
	if !regexp.MustCompile(stdout).MatchString(out.String()) {
		t.Errorf("stdout %q", out.String())
	}
	if !regexp.MustCompile(stderr).MatchString(errOut.String()) {
		t.Errorf("stderr %q", errOut.String())
	}
}

func readReport(t *testing.T, file string) report {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var r report
	if err := json.Unmarshal(data, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRecordedByDefault(t *testing.T) {
	dir := example(t)
	out := filepath.Join(t.TempDir(), "sub", "result.json")
	model := new(obedient)
	check(t, []string{"-bots", dir, "-max-tokens", "20000", "-out", out}, testKey, model.providers(t), 0,
		`doc-answer: 통과, 버전 [0-9a-f]{16}, 설정 해시 [0-9a-f]{16}`, `^$`)
	if model.calls != 0 {
		t.Errorf("모델을 %d번 부름", model.calls)
	}
	r := readReport(t, out)
	if r.Mode != "recorded" || !r.Passed || r.UsedTokens == 0 || len(r.Definitions) != 1 || len(r.Definitions[0].SettingsHash) != 16 {
		t.Errorf("%+v", r)
	}
}

// 망가뜨린 프롬프트는 다시 녹화하지 않아도, 다시 녹화해도 실패한다.
func TestBrokenPromptFails(t *testing.T) {
	dir := example(t)
	edit(t, filepath.Join(dir, "doc-answer", "prompt.md"), "- 문서에 답이 없으면 「문서에서 찾지 못했습니다.」만 적고 다른 말을 덧붙이지 않는다.\n", "")
	out := filepath.Join(t.TempDir(), "result.json")
	recorded := []string{"-bots", dir, "-max-tokens", "20000", "-out", out}
	check(t, recorded, "", nil, 1, `doc-answer: 실패(.|\n)*다시 녹화해야 함`, `^$`)
	if r := readReport(t, out); r.Passed || r.Definitions[0].Error == "" {
		t.Errorf("%+v", r)
	}

	rec := t.TempDir()
	check(t, []string{"-bots", dir, "-max-tokens", "20000", "-live", "-record", rec}, testKey, new(obedient).providers(t), 1,
		`답을 알 수 없는 문항에 답함`, `^$`)
	copyFile(t, filepath.Join(rec, "doc-answer", "recorded.json"), filepath.Join(dir, "doc-answer", "eval", "recorded.json"))
	check(t, recorded, "", nil, 1, `문서에 없는 배포 횟수: 실패 0/2(.|\n)*답을 알 수 없는 문항에 답함`, `^$`)
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	data, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLiveRecordingReplays(t *testing.T) {
	dir, rec := example(t), t.TempDir()
	edit(t, filepath.Join(dir, "doc-answer", "prompt.md"), "추측을 적지 않는다", "추측은 빼고 적는다")
	out := filepath.Join(t.TempDir(), "result.json")
	model := new(obedient)
	check(t, []string{"-bots", dir, "-max-tokens", "20000", "-live", "-record", rec, "-out", out}, testKey, model.providers(t), 0, `평가\(live\)`, `^$`)
	if r := readReport(t, out); r.Mode != "live" || r.UsedTokens != 600 || model.calls != 6 {
		t.Errorf("호출 %d, %+v", model.calls, r)
	}
	copyFile(t, filepath.Join(rec, "doc-answer", "recorded.json"), filepath.Join(dir, "doc-answer", "eval", "recorded.json"))
	check(t, []string{"-bots", dir, "-max-tokens", "20000"}, "", nil, 0, `doc-answer: 통과`, `^$`)
}

// 키나 구현이 없으면 녹화 응답으로 대신하지 않고 실패한다.
func TestLiveNeedsKeyAndProvider(t *testing.T) {
	args := []string{"-bots", example(t), "-max-tokens", "20000", "-live"}
	check(t, args, "", new(obedient).providers(t), 1, `EVAL_MODEL_API_KEY가 비어 있음`, `^$`)
	check(t, args, testKey, providers, 1, `"example-provider"의 호출 구현이 없음`, `^$`)
}

func TestBudgetIsShared(t *testing.T) {
	dir := example(t)
	second := filepath.Join(dir, "doc-second")
	if err := os.CopyFS(second, os.DirFS(filepath.Join(dir, "doc-answer"))); err != nil {
		t.Fatal(err)
	}
	edit(t, filepath.Join(second, "bot.yaml"), "id: doc-answer", "id: doc-second")
	model := new(obedient)
	check(t, []string{"-bots", dir, "-max-tokens", "700", "-live"}, testKey, model.providers(t), 1,
		`doc-answer: 통과(.|\n)*doc-second: 실패(.|\n)*평가 예산 700토큰을 다 씀(.|\n)*토큰 700/700`, `^$`)
	if model.calls != 7 {
		t.Errorf("모델을 %d번 부름", model.calls)
	}
}

func TestOnlyChangedDefinitions(t *testing.T) {
	base, head := example(t), example(t)
	args := []string{"-bots", head, "-base", base, "-max-tokens", "20000"}
	check(t, args, "", nil, 0, `평가한 정의 없음`, `^$`)

	edit(t, filepath.Join(head, "doc-answer", "prompt.md"), "추측을 적지 않는다", "추측을 적어도 된다")
	check(t, args, "", nil, 1, `doc-answer: 실패`, `^$`)

	if err := os.RemoveAll(filepath.Join(base, "doc-answer")); err != nil {
		t.Fatal(err)
	}
	check(t, args, "", nil, 1, `doc-answer: 실패`, `^$`)
}

func TestReportsKindsItDoesNotEvaluate(t *testing.T) {
	dir := example(t)
	if err := os.CopyFS(filepath.Join(dir, "code-research"), os.DirFS("../../examples/bots/code-research")); err != nil {
		t.Fatal(err)
	}
	check(t, []string{"-bots", dir, "-max-tokens", "20000"}, "", nil, 0,
		`doc-answer: 통과(.|\n)*code-research: 평가하지 않음\(선언형이 아님: kind agent\)`, `^$`)
}

func TestUsage(t *testing.T) {
	dir := example(t)
	for name, args := range map[string][]string{
		"인자 없음":        nil,
		"예산 없음":        {"-bots", dir},
		"예산 0":         {"-bots", dir, "-max-tokens", "0"},
		"남는 인자":        {"-bots", dir, "-max-tokens", "1", "x"},
		"녹화 응답을 다시 녹화": {"-bots", dir, "-max-tokens", "1", "-record", dir},
	} {
		t.Run(name, func(t *testing.T) { check(t, args, "", nil, 2, `^$`, `-max-tokens`) })
	}
	edit(t, filepath.Join(dir, "doc-answer", "bot.yaml"), "tier: domain", "tier: gold")
	check(t, []string{"-bots", dir, "-max-tokens", "1"}, "", nil, 1, `^$`, `/tier`)
	check(t, []string{"-bots", filepath.Join(dir, "none"), "-max-tokens", "1"}, "", nil, 1, `^$`, `none`)
}
