package main

import (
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
}

func approvalSteps(t *testing.T) []step {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot, ".github/workflows/bots.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var w struct {
		Jobs map[string]struct {
			Steps []step `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Load(data, &w); err != nil {
		t.Fatal(err)
	}
	return w.Jobs["approval"].Steps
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
