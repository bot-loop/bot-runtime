// Package migrations는 마이그레이션 번호를 대조하는 워크플로를 검사한다.
package migrations

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

type step struct {
	Name  string            `yaml:"name"`
	Run   string            `yaml:"run"`
	Shell string            `yaml:"shell"`
	Env   map[string]string `yaml:"env"`
}

type job struct {
	Name        string            `yaml:"name"`
	Permissions map[string]string `yaml:"permissions"`
	Steps       []step            `yaml:"steps"`
}

type workflow struct {
	RunName string `yaml:"run-name"`
	On      struct {
		PullRequest map[string][]string `yaml:"pull_request"`
		Push        map[string][]string `yaml:"push"`
	} `yaml:"on"`
	Jobs map[string]job `yaml:"jobs"`
}

func readWorkflow(t *testing.T, name string, out any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("../../.github/workflows", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Load(data, out); err != nil {
		t.Fatal(err)
	}
}

// runJob은 job의 스크립트를 GitHub과 같은 bash 옵션으로 실행한다. env의 이름은 워크플로가 정한 것과 같아야 한다.
func runJob(t *testing.T, j job, dir string, env map[string]string, extra ...string) (string, error) {
	t.Helper()
	var out strings.Builder
	for _, s := range j.Steps {
		if s.Run == "" {
			continue
		}
		if s.Shell != "bash" {
			t.Errorf("단계 %q의 shell %q. bash로 적어야 pipefail이 켜짐", s.Name, s.Shell)
		}
		cmd := exec.Command("bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", s.Run)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), extra...)
		for key, expr := range s.Env {
			value, ok := env[expr]
			if !ok {
				t.Fatalf("단계 %q의 %s가 모르는 식 %q", s.Name, key, expr)
			}
			cmd.Env = append(cmd.Env, key+"="+value)
		}
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Run(); err != nil {
			return out.String(), err
		}
	}
	return out.String(), nil
}

func write(t *testing.T, file, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=test", "-c", "user.email=test@example.com",
		"-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %q: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// PR 이벤트의 병합 커밋을 체크아웃한 뒤 main이 앞서간 상태에서 실행한다. 다시 돌린 실행이 이 상태다.
func TestNumberAgainstLatestBase(t *testing.T) {
	const added = "SELECT 'added';\n"
	type files map[string]string // 빈 내용은 삭제
	cases := []struct {
		name           string
		base, pr, main files  // 처음 main에 더하는 것, PR의 변경, 그 뒤 main의 변경
		want           string // 출력에 나올 이유. 비어 있으면 통과
	}{
		{"새 파일 없음", nil, files{"README.md": "pr\n"}, files{"migrations/0002_a.sql": added}, ""},
		{"main에 새 파일 없음", nil, files{"migrations/0002_b.sql": added}, nil, ""},
		{"main과 같은 번호", nil, files{"migrations/0002_b.sql": "SELECT 'b';\n"}, files{"migrations/0002_a.sql": added},
			"0002_a.sql\n0002_b.sql\n::error::main 최신 커밋과 병합하면"},
		{"번호를 올림", nil, files{"migrations/0003_b.sql": "SELECT 'b';\n"}, files{"migrations/0002_a.sql": added}, ""},
		{"PR 안의 같은 번호", nil, files{"migrations/0002_a.sql": added, "migrations/0002_b.sql": "SELECT 'b';\n"}, nil,
			"번호가 겹침"},
		{"main의 중복을 고침", files{"migrations/0002_a.sql": added, "migrations/0002_b.sql": "SELECT 'b';\n"},
			files{"migrations/0002_b.sql": "", "migrations/0003_b.sql": "SELECT 'b';\n"}, files{"README.md": "main\n"}, ""},
		{"병합 충돌", nil, files{"migrations/0002_a.sql": "SELECT 'b';\n"}, files{"migrations/0002_a.sql": added},
			"::error::main 최신 커밋과 병합할 수 없어"},
		{"폴더 없음", nil, files{"migrations/0001_first.sql": "", "sql/0001_first.sql": added}, nil, "migrations"},
	}
	var w workflow
	readWorkflow(t, "migrations.yml", &w)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			temp := t.TempDir()
			origin, work := filepath.Join(temp, "origin"), filepath.Join(temp, "work")
			commit := func(changes files) {
				t.Helper()
				for name, content := range changes {
					if content != "" {
						write(t, filepath.Join(origin, name), content, 0o644)
					} else if err := os.Remove(filepath.Join(origin, name)); err != nil {
						t.Fatal(err)
					}
				}
				git(t, origin, "add", "-A")
				git(t, origin, "commit", "-q", "--allow-empty", "-m", "change")
			}
			if err := os.Mkdir(origin, 0o755); err != nil {
				t.Fatal(err)
			}
			git(t, origin, "init", "-q", "-b", "main")
			first := files{"README.md": "first\n", "migrations/0001_first.sql": "SELECT 1;\n"}
			maps.Copy(first, c.base)
			commit(first)
			git(t, origin, "checkout", "-q", "-b", "pr")
			commit(c.pr)
			head := git(t, origin, "rev-parse", "HEAD")
			git(t, origin, "checkout", "-q", "main")
			git(t, temp, "clone", "-q", origin, work)
			git(t, work, "merge", "-q", "--no-ff", "-m", "merge", head)
			commit(c.main)

			out, err := runJob(t, w.Jobs["number"], work, map[string]string{
				"${{ github.base_ref }}":                    "main",
				"${{ github.event.pull_request.head.sha }}": head,
			})
			if c.want == "" {
				if err != nil {
					t.Errorf("%v\n%s", err, out)
				}
				return
			}
			if err == nil || !strings.Contains(out, c.want) {
				t.Errorf("err %v, 출력 %q, want %q", err, out, c.want)
			}
		})
	}
}

// 가짜 gh는 fixture 폴더의 응답에 실제 --jq 식을 적용하고 다시 실행한 id를 기록한다.
const fakeGH = `#!/bin/bash
set -eu
[ "$1" = api ]; shift
method=GET filter=. url=
while [ $# -gt 0 ]; do
  case "$1" in
    -X) method=$2; shift 2 ;;
    --jq) filter=$2; shift 2 ;;
    --paginate) shift ;;
    *) url=$1; shift ;;
  esac
done
case "$method $url" in
  "GET repos/o/r/pulls?state=open&base=main&per_page=100") file=pulls.json ;;
  "GET repos/o/r/actions/workflows/migrations.yml/runs?event=pull_request&head_sha="*"&per_page=100")
    file=${url#*head_sha=}; file=${file%%&*}.json ;;
  "POST repos/o/r/actions/runs/"*"/rerun")
    id=${url#*/runs/}; id=${id%/rerun}
    [ ! -e "$FIXTURE/refuse-$id" ] || exit 1
    # GitHub은 끝나지 않은 실행을 다시 돌리지 않는다
    jq -es "any(.[] | objects | .workflow_runs[]; .id == $id and .status == \"completed\")" "$FIXTURE"/*.json > /dev/null
    echo "$id" >> "$FIXTURE/rerun"; exit ;;
  *) echo "모르는 요청 $method $url" >&2; exit 1 ;;
esac
jq -r "$filter" "$FIXTURE/$file"
`

// 가짜 sleep은 기다리는 동안 바뀐 응답을 next 폴더에서 가져온다.
const fakeSleep = `#!/bin/bash
if [ -d "$FIXTURE/next" ]; then cp "$FIXTURE"/next/* "$FIXTURE"/; fi
`

func TestRerunOpenPullRequests(t *testing.T) {
	var number, rerun workflow
	readWorkflow(t, "migrations.yml", &number)
	readWorkflow(t, "migrations-rerun.yml", &rerun)
	title := func(pr, base string) string {
		s := strings.NewReplacer("${{ github.event.pull_request.number }}", pr, "${{ github.base_ref }}", base).Replace(number.RunName)
		if strings.Contains(s, "${{") || !strings.Contains(s, pr) || !strings.Contains(s, base) {
			t.Fatalf("run-name %q", number.RunName)
		}
		return s
	}
	run := func(id, status, title string) string {
		return `{"id":` + id + `,"status":"` + status + `","display_title":"` + title + `"}`
	}
	runs := func(list ...string) string { return `{"workflow_runs":[` + strings.Join(list, ",") + `]}` }
	const two = `[{"number":1,"head":{"sha":"aaa"}},{"number":2,"head":{"sha":"bbb"}}]`
	const one = `[{"number":1,"head":{"sha":"aaa"}}]`
	done := func(id, pr string) string { return runs(run(id, "completed", title(pr, "main"))) }

	cases := []struct {
		name    string
		fixture map[string]string
		want    []string // 다시 실행한 id
		err     string   // 실패할 때 출력에 나올 이유
	}{
		{"열린 PR 없음", map[string]string{"pulls.json": "[]"}, nil, ""},
		{"열린 PR 전부", map[string]string{"pulls.json": two, "aaa.json": done("11", "1"), "bbb.json": done("22", "2")}, []string{"11", "22"}, ""},
		{"가장 최근 실행", map[string]string{"pulls.json": one,
			"aaa.json": runs(run("12", "completed", title("1", "main")), run("11", "completed", title("1", "main")))}, []string{"12"}, ""},
		{"같은 커밋의 다른 PR과 다른 base", map[string]string{"pulls.json": one,
			"aaa.json": runs(run("14", "completed", title("9", "main")), run("13", "completed", title("1", "release")),
				run("11", "completed", title("1", "main")))}, []string{"11"}, ""},
		{"실행 중이면 끝난 뒤", map[string]string{"pulls.json": one,
			"aaa.json": runs(run("11", "in_progress", title("1", "main"))), "next/aaa.json": done("11", "1")}, []string{"11"}, ""},
		{"실행이 아직 없으면 생긴 뒤", map[string]string{"pulls.json": one,
			"aaa.json": runs(), "next/aaa.json": done("11", "1")}, []string{"11"}, ""},
		{"끝까지 실행이 없어도 다음 PR은 실행", map[string]string{"pulls.json": two, "aaa.json": runs(), "bbb.json": done("22", "2")},
			[]string{"22"}, "::error::#1 "},
		{"거부되어도 다음 PR은 실행", map[string]string{"pulls.json": two, "aaa.json": done("11", "1"), "refuse-11": "", "bbb.json": done("22", "2")},
			[]string{"22"}, "::error::#1 "},
		{"실행 조회 실패", map[string]string{"pulls.json": two, "bbb.json": done("22", "2")}, []string{"22"}, "::error::#1 "},
		{"PR 목록 조회 실패", nil, nil, "pulls.json"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fixture, bin := t.TempDir(), t.TempDir()
			for name, content := range c.fixture {
				write(t, filepath.Join(fixture, name), content, 0o644)
			}
			write(t, filepath.Join(bin, "gh"), fakeGH, 0o755)
			write(t, filepath.Join(bin, "sleep"), fakeSleep, 0o755)
			out, err := runJob(t, rerun.Jobs["rerun"], fixture, map[string]string{"${{ github.token }}": "token"},
				"FIXTURE="+fixture, "GITHUB_REPOSITORY=o/r", "GITHUB_REF_NAME=main",
				"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			if (err != nil) != (c.err != "") || !strings.Contains(out, c.err) {
				t.Errorf("err %v, 출력 %q, want %q", err, out, c.err)
			}
			log, readErr := os.ReadFile(filepath.Join(fixture, "rerun"))
			if readErr != nil && !os.IsNotExist(readErr) {
				t.Fatal(readErr)
			}
			if got := strings.Fields(string(log)); !slices.Equal(got, c.want) {
				t.Errorf("다시 실행 %q, want %q\n%s", got, c.want, out)
			}
		})
	}
}

func TestWorkflowTriggers(t *testing.T) {
	var number, rerun workflow
	readWorkflow(t, "migrations.yml", &number)
	readWorkflow(t, "migrations-rerun.yml", &rerun)

	types := number.On.PullRequest["types"]
	for _, event := range []string{"opened", "synchronize", "reopened", "edited"} {
		if !slices.Contains(types, event) {
			t.Errorf("pull_request %s에서 실행하지 않음", event)
		}
	}
	if len(number.On.PullRequest) != 1 {
		t.Errorf("types 밖의 조건이 있음: %v", number.On.PullRequest)
	}
	// 다시 돌린 실행은 처음 이벤트의 base로 검사하므로 다른 base의 결과는 이름을 나눈다.
	const name = "${{ github.base_ref == github.event.repository.default_branch && 'migration-number' || 'migration-number-other-base' }}"
	if got := number.Jobs["number"].Name; got != name {
		t.Errorf("name %q, want %q", got, name)
	}

	push := map[string][]string{"branches": {"main"}, "paths": {"migrations/**"}}
	if !maps.EqualFunc(rerun.On.Push, push, slices.Equal) {
		t.Errorf("push %v, want %v", rerun.On.Push, push)
	}
	permissions := map[string]string{"actions": "write", "pull-requests": "read"}
	if got := rerun.Jobs["rerun"].Permissions; !maps.Equal(got, permissions) {
		t.Errorf("permissions %v, want %v", got, permissions)
	}
}

// 건너뛴 job과 continue-on-error가 있는 job은 대조하지 않았거나 실패했어도 통과로 표시된다.
func TestFailureIsNotIgnored(t *testing.T) {
	for file, name := range map[string]string{"migrations.yml": "number", "migrations-rerun.yml": "rerun"} {
		var w struct {
			Jobs map[string]map[string]any `yaml:"jobs"`
		}
		readWorkflow(t, file, &w)
		steps, _ := w.Jobs[name]["steps"].([]any)
		if len(steps) == 0 {
			t.Fatalf("%s의 %s에 단계가 없음", file, name)
		}
		nodes := []any{w.Jobs[name]}
		for _, node := range append(nodes, steps...) {
			m, ok := node.(map[string]any)
			if !ok {
				t.Fatalf("%s: 읽을 수 없는 단계 %v", file, node)
			}
			for key := range m {
				if slices.Contains([]string{"continue-on-error", "if", "needs"}, strings.ToLower(key)) {
					t.Errorf("%s: %s가 있음: %v", file, key, m)
				}
			}
		}
	}
}
