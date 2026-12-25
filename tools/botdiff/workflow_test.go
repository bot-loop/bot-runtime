package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

const repoRoot = "../.."

type step struct {
	Name string            `yaml:"name"`
	Uses string            `yaml:"uses"`
	Run  string            `yaml:"run"`
	With map[string]string `yaml:"with"`
	If   string            `yaml:"if"`
}

type job struct {
	Name  string `yaml:"name"`
	If    string `yaml:"if"`
	Needs any    `yaml:"needs"`
	Steps []step `yaml:"steps"`
}

type workflow struct {
	On struct {
		PullRequest map[string][]string `yaml:"pull_request"`
	} `yaml:"on"`
	Jobs map[string]job `yaml:"jobs"`
}

func readWorkflow(t *testing.T, name string) workflow {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot, ".github/workflows", name))
	if err != nil {
		t.Fatal(err)
	}
	var w workflow
	if err := yaml.Load(data, &w); err != nil {
		t.Fatal(err)
	}
	return w
}

func approvalSteps(t *testing.T) []step {
	t.Helper()
	return readWorkflow(t, "bots.yml").Jobs["approval"].Steps
}

func stepIndex(t *testing.T, steps []step, match func(step) bool) int {
	t.Helper()
	i := slices.IndexFunc(steps, match)
	if i < 0 {
		t.Fatal("approval에 찾는 단계가 없음")
	}
	return i
}

// 검사 코드를 고친 PR을 저장소로 만들어 approval의 스크립트를 그대로 실행한다.
func TestWorkflowRunsBaseCode(t *testing.T) {
	const (
		alwaysPass = "package main\n\nfunc main() {}\n"
		bot        = "bots/work-bot/bot.yaml"
	)
	cases := []struct {
		name string
		edit func(t *testing.T, repo string)
		want string // stderr에 나올 이유. 비어 있으면 통과
	}{
		{"상향 없음", func(*testing.T, string) {}, ""},
		{"상향과 항상 통과하는 botdiff", func(t *testing.T, repo string) {
			raise(t, filepath.Join(repo, bot))
			removeGo(t, filepath.Join(repo, "tools/botdiff"))
			writeFile(t, filepath.Join(repo, "tools/botdiff/main.go"), alwaysPass)
		}, "bots/work-bot: 상향 변경인데"},
		{"상향과 정의를 돌려주지 않는 botdef", func(t *testing.T, repo string) {
			raise(t, filepath.Join(repo, bot))
			removeGo(t, filepath.Join(repo, "botdef"))
			writeFile(t, filepath.Join(repo, "botdef/botdef.go"), `package botdef

import "time"

type Definition struct {
	ID, Owner, Tier, DataScope string
	Actions                    []string
	Budget                     struct {
		MaxConcurrency, MaxRunsPerDay, MaxTokensPerRun int
		Timeout                                        struct{ time.Duration }
		MaxCostPerDay                                  float64
	}
}

func Lint(string) ([]*Definition, []error, error) { return nil, nil, nil }
func Version(string) (string, error)              { return "", nil }
`)
		}, "bots/work-bot: 상향 변경인데"},
	}
	steps := approvalSteps(t)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			repo, temp := t.TempDir(), t.TempDir()
			git := func(args ...string) {
				t.Helper()
				cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=test", "-c", "user.email=test@example.com",
					"-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %q: %v\n%s", args, err, out)
				}
			}
			for _, name := range []string{".github", "botdef", "bots", "registry", "schema", "tools", "go.mod", "go.sum"} {
				copyTree(t, filepath.Join(repoRoot, name), filepath.Join(repo, name))
			}
			git("init", "-q", "-b", "main")
			git("add", "-A")
			git("commit", "-q", "-m", "base")
			git("checkout", "-q", "-b", "pr")
			c.edit(t, repo)
			git("add", "-A")
			git("commit", "-q", "--allow-empty", "-m", "pr")
			git("checkout", "-q", "main")
			git("merge", "-q", "--no-ff", "-m", "merge", "pr") // PR 이벤트의 체크아웃은 base가 첫 부모인 병합 커밋

			writeFile(t, filepath.Join(temp, "reviews.json"), "[[]]")
			var stderr strings.Builder
			var err error
			for _, s := range steps {
				if !strings.Contains(s.Run, "worktree") && !strings.Contains(s.Run, "tools/botdiff") {
					continue
				}
				cmd := exec.Command("bash", "-e", "-c", s.Run)
				cmd.Dir = repo
				cmd.Env = append(os.Environ(), "RUNNER_TEMP="+temp, "GITHUB_WORKSPACE="+repo, "HEAD_SHA="+headSHA,
					"GITHUB_STEP_SUMMARY="+filepath.Join(temp, "summary.md"))
				cmd.Stderr = &stderr
				if err = cmd.Run(); err != nil {
					break
				}
			}
			summary, readErr := os.ReadFile(filepath.Join(temp, "summary.md"))
			if readErr != nil {
				t.Fatalf("%v\n%s", readErr, stderr.String())
			}
			if !strings.Contains(string(summary), "## 봇 정의 변경") {
				t.Errorf("요약 %q", summary)
			}
			if c.want == "" {
				if err != nil {
					t.Errorf("%v\n%s", err, stderr.String())
				}
				return
			}
			if err == nil || !strings.Contains(stderr.String(), c.want) {
				t.Errorf("err %v, stderr %q", err, stderr.String())
			}
		})
	}
}

// Go 버전과 빌드 캐시도 PR이 정하지 못해야 한다. 캐시는 같은 PR의 다른 job이 PR 코드를 실행한 뒤 저장한다.
func TestWorkflowGoSetup(t *testing.T) {
	steps := approvalSteps(t)
	worktree := stepIndex(t, steps, func(s step) bool { return strings.Contains(s.Run, "git worktree add") })
	setup := stepIndex(t, steps, func(s step) bool { return strings.HasPrefix(s.Uses, "actions/setup-go@") })
	if setup < worktree {
		t.Error("base 체크아웃보다 setup-go가 먼저 실행됨")
	}
	if got, want := steps[setup].With["go-version-file"], "${{ runner.temp }}/base/go.mod"; got != want {
		t.Errorf("go-version-file %q, want %q", got, want)
	}
	if got := steps[setup].With["cache"]; got != "false" {
		t.Errorf("cache %q, want false", got)
	}
}

// 필수 검사는 base를 바꾼 PR에서도 다시 실행되어야 한다. 건너뛴 job은 통과로 처리되므로 job 조건을 두지 않는다.
func TestWorkflowRerunsOnBaseChange(t *testing.T) {
	const pullRequest = "github.event_name == 'pull_request'"
	cases := []struct {
		file, job string
		stepIfs   []string // 허용하는 단계 조건. edited를 걸러 검사 없이 통과하는 조건을 막는다
	}{
		{"bots.yml", "approval", []string{pullRequest, "github.event_name == 'pull_request_review'"}},
		{"ci.yml", "check", []string{"", "hashFiles('cmd/botdef/main.go') != ''"}},
	}
	for _, c := range cases {
		t.Run(c.job, func(t *testing.T) {
			w := readWorkflow(t, c.file)
			for _, event := range []string{"opened", "synchronize", "reopened", "edited"} {
				if !slices.Contains(w.On.PullRequest["types"], event) {
					t.Errorf("pull_request %s에서 실행하지 않음", event)
				}
			}
			if len(w.On.PullRequest) != 1 {
				t.Errorf("types 밖의 조건이 있음: %v", w.On.PullRequest)
			}
			j, ok := w.Jobs[c.job]
			if !ok {
				t.Fatal("job이 없음")
			}
			if j.If != "" || j.Needs != nil {
				t.Errorf("건너뛸 수 있는 job: if %q, needs %v", j.If, j.Needs)
			}
			for _, s := range j.Steps {
				if !slices.Contains(c.stepIfs, s.If) {
					t.Errorf("단계 %q의 조건 %q", s.Name+s.Uses, s.If)
				}
				if strings.Contains(s.Run, "tools/botdiff") && s.If != pullRequest {
					t.Errorf("botdiff의 조건 %q", s.If)
				}
			}
		})
	}
}

// 다시 돌린 실행은 처음 이벤트의 base로 검사한다. base를 바꾸기 전 실행이 approval 결과를 내면 안 된다.
func TestApprovalNameOnlyForDefaultBranch(t *testing.T) {
	const want = "${{ github.event_name == 'pull_request_review' && 'approval-recheck'" +
		" || github.base_ref == github.event.repository.default_branch && 'approval'" +
		" || 'approval-other-base' }}"
	if got := readWorkflow(t, "bots.yml").Jobs["approval"].Name; got != want {
		t.Errorf("name %q, want %q", got, want)
	}
}

// continueOnError는 approval job과 그 단계 가운데 continue-on-error 키가 있는 곳을 찾는다.
// 값이 식일 수 있어 false를 포함해 키 자체를 받지 않는다. 구조체로 읽으면 값이 빈 키를 구분하지 못해 맵으로 읽는다.
func continueOnError(data []byte) (found []string, err error) {
	var w struct {
		Jobs map[string]map[string]any `yaml:"jobs"`
	}
	if err := yaml.Load(data, &w); err != nil {
		return nil, err
	}
	hasKey := func(m map[string]any) bool {
		for key := range m {
			if strings.EqualFold(key, "continue-on-error") {
				return true
			}
		}
		return false
	}
	approval := w.Jobs["approval"]
	if hasKey(approval) {
		found = append(found, "job")
	}
	steps, _ := approval["steps"].([]any)
	if len(steps) == 0 {
		return nil, errors.New("approval에 단계가 없음")
	}
	for i, s := range steps {
		m, ok := s.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("단계 %d를 읽을 수 없음: %v", i, s)
		}
		if hasKey(m) {
			found = append(found, fmt.Sprintf("단계 %d", i))
		}
	}
	return found, nil
}

// botdiff가 실패해도 approval이 성공으로 표시되면 상향 변경이 승인 없이 통과한다.
func TestApprovalFailureIsNotIgnored(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot, ".github/workflows/bots.yml"))
	if err != nil {
		t.Fatal(err)
	}
	found, err := continueOnError(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) > 0 {
		t.Errorf("continue-on-error가 있음: %q", found)
	}

	const (
		jobLine  = "  approval:\n"
		stepLine = "      - name: botdiff\n"
	)
	steps := approvalSteps(t)
	botdiff := fmt.Sprintf("단계 %d", stepIndex(t, steps, func(s step) bool { return s.Name == "botdiff" }))
	cases := []struct{ name, after, add, want string }{
		{"job", jobLine, "    continue-on-error: true\n", "job"},
		{"job의 식", jobLine, "    continue-on-error: ${{ github.actor != '' }}\n", "job"},
		{"단계", stepLine, "        continue-on-error: true\n", botdiff},
		{"단계의 식", stepLine, "        continue-on-error: ${{ github.actor != '' }}\n", botdiff},
		{"false", stepLine, "        continue-on-error: false\n", botdiff},
		{"빈 값", stepLine, "        continue-on-error:\n", botdiff},
		{"대소문자", stepLine, "        Continue-On-Error: true\n", botdiff},
		{"첫 단계", "      - uses: actions/checkout@v4\n", "        continue-on-error: true\n", "단계 0"},
		{"마지막 단계", "      - name: rerun approval\n", "        continue-on-error: true\n", fmt.Sprintf("단계 %d", len(steps)-1)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if strings.Count(string(data), c.after) != 1 {
				t.Fatalf("%q가 한 번 나오지 않음", c.after)
			}
			found, err := continueOnError([]byte(strings.Replace(string(data), c.after, c.after+c.add, 1)))
			if err != nil || !slices.Equal(found, []string{c.want}) {
				t.Errorf("found %q, err %v, want %q", found, err, c.want)
			}
		})
	}

	// 검사할 자리를 찾지 못하면 통과시키지 않는다.
	for _, broken := range []string{
		"jobs: {other: {steps: [{run: a}]}}",
		"jobs: {approval: {steps: []}}",
		"jobs: {approval: {steps: [a]}}",
	} {
		if found, err := continueOnError([]byte(broken)); err == nil {
			t.Errorf("%s: 오류 없이 %q", broken, found)
		}
	}
}

// 검사와 평가 코드의 변경은 런타임 담당이 리뷰한다.
func TestCodeownersCoverChecks(t *testing.T) {
	teams, err := readTeams(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	rules, problems, err := readCodeowners(repoRoot)
	if err != nil || len(problems) > 0 {
		t.Fatal(problems, err)
	}
	for _, path := range []string{"/.github/", "/tools/", "/botdef/", "/cmd/botdef/", "/registry/", "/schema/", "/go.mod", "/go.sum", "/eval/", "/cmd/boteval/"} {
		i := slices.IndexFunc(rules, func(r rule) bool { return r.path == path })
		if i < 0 {
			t.Errorf("%s 줄이 없음", path)
			continue
		}
		if len(rules[i].owners) == 0 {
			t.Errorf("%s 줄에 소유자가 없음", path)
		}
		for _, o := range rules[i].owners {
			if !teams.has(teams.Runtime, strings.TrimPrefix(o, "@")) {
				t.Errorf("%s의 소유자 %s가 런타임 담당이 아님", path, o)
			}
		}
	}
}

func raise(t *testing.T, file string) {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	const key = "max_runs_per_day: "
	if !strings.Contains(string(data), key) {
		t.Fatalf("%s에 %q가 없음", file, key)
	}
	writeFile(t, file, strings.Replace(string(data), key, key+"9", 1))
}

func removeGo(t *testing.T, dir string) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("%s의 Go 파일 %q, %v", dir, files, err)
	}
	for _, f := range files {
		if err := os.Remove(f); err != nil {
			t.Fatal(err)
		}
	}
}

func writeFile(t *testing.T, file, content string) {
	t.Helper()
	if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func copyTree(t *testing.T, from, to string) {
	t.Helper()
	info, err := os.Stat(from)
	if err != nil {
		t.Fatal(err)
	}
	if info.IsDir() {
		err = os.CopyFS(to, os.DirFS(from))
	} else {
		var data []byte
		if data, err = os.ReadFile(from); err == nil {
			err = os.WriteFile(to, data, 0o644)
		}
	}
	if err != nil {
		t.Fatal(err)
	}
}
