package botdef

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const testRuntime = "max_total_concurrency: 7\ninternal_providers: [in-house]\n"

// copyExamples는 예시 정의 셋(동시 실행 합 7)을 임시 디렉터리에 복사하고 runtime.yaml을 둔다.
func copyExamples(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(examplesDir)); err != nil {
		t.Fatal(err)
	}
	write(t, dir, "runtime.yaml", testRuntime)
	return dir
}

func write(t *testing.T, dir, name, text string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func edit(t *testing.T, dir, name, old, replacement string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), old) {
		t.Fatalf("%s에 %q가 없음", name, old)
	}
	write(t, dir, name, strings.Replace(string(data), old, replacement, 1))
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

// findings는 "파일 경로 규칙" 목록이다.
func findings(t *testing.T, dir string) []string {
	t.Helper()
	_, invalid, err := Lint(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range invalid {
		file, err := filepath.Rel(dir, e.File)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range e.Problems {
			out = append(out, filepath.ToSlash(file)+" "+p.Path+" "+p.Keyword)
		}
	}
	return out
}

func TestLint(t *testing.T) {
	const (
		doc    = "doc-answer/bot.yaml"
		agent  = "code-research/bot.yaml"
		deploy = "deploy-verify/bot.yaml"
	)
	customer := func(t *testing.T, dir string) {
		edit(t, dir, doc, "data_scope: internal", "data_scope: customer")
	}
	cases := []struct {
		name   string
		change func(*testing.T, string)
		want   []string
	}{
		{"예시 통과", func(*testing.T, string) {}, nil},
		{"id가 디렉터리 이름과 다름", func(t *testing.T, dir string) { edit(t, dir, doc, "id: doc-answer", "id: other-bot") },
			[]string{doc + " /id dir_name"}},
		{"id 중복", func(t *testing.T, dir string) { edit(t, dir, doc, "id: doc-answer", "id: code-research") },
			[]string{agent + " /id duplicate_id", doc + " /id dir_name", doc + " /id duplicate_id"}},
		{"프롬프트 파일 없음", func(t *testing.T, dir string) { edit(t, dir, doc, "file: prompt.md", "file: none.md") },
			[]string{doc + " /prompt/file prompt_file"}},
		{"프롬프트 경로의 대소문자가 다름", func(t *testing.T, dir string) { edit(t, dir, doc, "file: prompt.md", "file: Prompt.md") },
			[]string{doc + " /prompt/file prompt_file"}},
		{"customer 자료의 외부 모델", customer, []string{doc + " /models/0/provider external_model"}},
		{"customer 자료의 사내 모델 통과", func(t *testing.T, dir string) {
			customer(t, dir)
			edit(t, dir, doc, "provider: example-provider", "provider: in-house")
		}, nil},
		{"agent timeout 30분 통과", func(t *testing.T, dir string) { edit(t, dir, agent, "timeout: 20m", "timeout: 30m") }, nil},
		{"agent timeout 30분 초과", func(t *testing.T, dir string) { edit(t, dir, agent, "timeout: 20m", "timeout: 1801s") },
			[]string{agent + " /budget/timeout agent_timeout"}},
		{"agent가 아니면 30분 넘게 통과", func(t *testing.T, dir string) { edit(t, dir, doc, "timeout: 2m", "timeout: 2h") }, nil},
		// 예시 합은 7이고 상한도 7이라 통과 쪽은 첫 사례가 확인한다.
		{"동시 실행 합 초과", func(t *testing.T, dir string) { edit(t, dir, doc, "max_concurrency: 4", "max_concurrency: 5") },
			[]string{"runtime.yaml /max_total_concurrency total_concurrency"}},
		{"꺼진 봇도 합에 넣음", func(t *testing.T, dir string) {
			edit(t, dir, doc, "enabled: true", "enabled: false")
			edit(t, dir, doc, "max_concurrency: 4", "max_concurrency: 5")
		}, []string{"runtime.yaml /max_total_concurrency total_concurrency"}},
		{"schedule 이름 중복", func(t *testing.T, dir string) {
			edit(t, dir, deploy, "models: []", "  - {source: schedule, name: weekly-report, cron: \"0 1 * * *\", timezone: UTC, missed_run: skip}\nmodels: []")
		}, []string{deploy + " /triggers/2/name duplicate_schedule_name"}},
		{"cron 범위 밖", func(t *testing.T, dir string) { edit(t, dir, deploy, "0 9 * * 1", "99 * * * *") },
			[]string{deploy + " /triggers/1/cron cron"}},
		{"cron에 맞는 날짜 없음", func(t *testing.T, dir string) { edit(t, dir, deploy, "0 9 * * 1", "0 0 30 2 *") },
			[]string{deploy + " /triggers/1/cron cron"}},
		{"없는 시간대", func(t *testing.T, dir string) { edit(t, dir, deploy, "Asia/Seoul", "Asia/Nowhere") },
			[]string{deploy + " /triggers/1/timezone timezone"}},
		{"내장 등록부에 없는 도구", func(t *testing.T, dir string) { edit(t, dir, doc, "tools: []", "tools: [search_docs]") },
			[]string{doc + " /tools/0 unknown_tool"}},
		{"내장 등록부의 proposers에 없는 봇", func(t *testing.T, dir string) { edit(t, dir, agent, "actions: []", "actions: [create_issue]") },
			[]string{agent + " /actions/0 action_proposer"}},
		{"스키마 위반", func(t *testing.T, dir string) { edit(t, dir, doc, "tier: domain", "tier: other") },
			[]string{doc + " /tier enum"}},
		{"bot.yaml 없는 디렉터리", func(t *testing.T, dir string) {
			if err := os.Mkdir(filepath.Join(dir, "empty-bot"), 0o755); err != nil {
				t.Fatal(err)
			}
		}, []string{"empty-bot/bot.yaml  missing"}},
		{"runtime.yaml 없음", func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, "runtime.yaml")); err != nil {
				t.Fatal(err)
			}
		}, []string{"runtime.yaml  missing"}},
		{"runtime.yaml의 모르는 필드", func(t *testing.T, dir string) { write(t, dir, "runtime.yaml", testRuntime+"skip_budget: true\n") },
			[]string{"runtime.yaml  missing"}},
		{"runtime.yaml의 상한 없음", func(t *testing.T, dir string) { write(t, dir, "runtime.yaml", "internal_providers: []\n") },
			[]string{"runtime.yaml  missing"}},
		{"정의 디렉터리 심볼릭 링크", func(t *testing.T, dir string) {
			symlink(t, "doc-answer", filepath.Join(dir, "linked-bot"))
		}, []string{"linked-bot  symlink"}},
		{"프롬프트 심볼릭 링크", func(t *testing.T, dir string) {
			link := filepath.Join(dir, "doc-answer", "prompt.md")
			if err := os.Remove(link); err != nil {
				t.Fatal(err)
			}
			symlink(t, "../code-research/prompt.md", link)
		}, []string{"doc-answer/bot.yaml /prompt/file prompt_file", "doc-answer/prompt.md  symlink"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := copyExamples(t)
			c.change(t, dir)
			got := findings(t, dir)
			slices.Sort(got)
			slices.Sort(c.want)
			if !slices.Equal(got, c.want) {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

// 내장한 actions.json의 proposers에 있는 봇은 그 동작을 정의에 적을 수 있다.
func TestLintAllowsRegisteredAction(t *testing.T) {
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS("../bots")); err != nil {
		t.Fatal(err)
	}
	edit(t, dir, "work-bot/bot.yaml", "actions: []", "actions: [create_issue]")
	if got := findings(t, dir); len(got) != 0 {
		t.Errorf("got %q", got)
	}
}

func TestLintReturnsDefinitions(t *testing.T) {
	defs, invalid, err := Lint(copyExamples(t))
	if err != nil || len(invalid) != 0 {
		t.Fatal(invalid, err)
	}
	var ids []string
	for _, d := range defs {
		ids = append(ids, d.ID)
	}
	if want := []string{"code-research", "deploy-verify", "doc-answer"}; !slices.Equal(ids, want) {
		t.Errorf("got %q, want %q", ids, want)
	}
}

func TestLintRejectsEmptyAndLinkedRoot(t *testing.T) {
	empty := t.TempDir()
	write(t, empty, "runtime.yaml", testRuntime)
	if got, want := findings(t, empty), []string{".  missing"}; !slices.Equal(got, want) {
		t.Errorf("empty: got %q, want %q", got, want)
	}

	link := filepath.Join(t.TempDir(), "bots")
	symlink(t, copyExamples(t), link)
	// filepath.Join은 끝의 "/"를 지우므로 문자열로 붙인다.
	for _, dir := range []string{link, link + "/", link + "/."} {
		if got, want := findings(t, dir), []string{".  symlink"}; !slices.Equal(got, want) {
			t.Errorf("%s: got %q, want %q", dir, got, want)
		}
		if defs, _, err := Lint(dir); err != nil || len(defs) != 0 {
			t.Errorf("%s: defs %d, err %v", dir, len(defs), err)
		}
	}

	for _, dir := range []string{filepath.Join(empty, "none"), ""} {
		if _, _, err := Lint(dir); err == nil {
			t.Errorf("없는 디렉터리 %q가 통과", dir)
		}
	}
}
