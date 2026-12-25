package registry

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

const registryWorkflow = "../.github/workflows/registry.yml"

// pinScript는 registry.yml의 「ontology actions」 단계다. 예약 실행이 빠지면 뒤처져도 알 수 없어 함께 확인한다.
func pinScript(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(registryWorkflow)
	if err != nil {
		t.Fatal(err)
	}
	var w struct {
		On struct {
			Schedule []struct{ Cron string } `yaml:"schedule"`
		} `yaml:"on"`
		Jobs map[string]struct {
			Steps []struct{ Name, Run string }
		}
	}
	if err := yaml.Load(data, &w); err != nil {
		t.Fatal(err)
	}
	if len(w.On.Schedule) == 0 {
		t.Fatal("예약 실행이 없음")
	}
	for _, s := range w.Jobs["pin"].Steps {
		if s.Name == "ontology actions" {
			return s.Run
		}
	}
	t.Fatal("ontology actions 단계가 없음")
	return ""
}

// 임시 저장소를 ontology 자리에 두고 워크플로의 스크립트를 그대로 실행한다.
func TestPinnedCommitBehind(t *testing.T) {
	script := pinScript(t)
	ontology := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		args = append([]string{"-C", ontology, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false"}, args...)
		out, err := exec.Command("git", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	commit := func(file, content string) string {
		t.Helper()
		path := filepath.Join(ontology, file)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", ".")
		git("commit", "-qm", file)
		return git("rev-parse", "HEAD")
	}
	git("init", "-qb", "main")
	old := commit("actions/a.yaml", "1")
	pinned := commit("actions/a.yaml", "2")
	commit("README.md", "actions 밖의 변경")

	run := func(t *testing.T, pin string) (string, error) {
		t.Helper()
		repo := t.TempDir()
		if err := os.Mkdir(filepath.Join(repo, "registry"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "registry/actions.json"), []byte(`{"ontology_commit": "`+pin+`"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", script)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "RUNNER_TEMP="+t.TempDir(),
			"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=url."+ontology+".insteadOf", "GIT_CONFIG_VALUE_0=https://github.com/bot-loop/ontology")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	t.Run("actions가 같음", func(t *testing.T) {
		if out, err := run(t, pinned); err != nil {
			t.Errorf("%v\n%s", err, out)
		}
	})
	t.Run("actions가 앞섬", func(t *testing.T) {
		out, err := run(t, old)
		if err == nil || !strings.Contains(out, "actions/a.yaml") || !strings.Contains(out, "::error::") {
			t.Errorf("%v\n%s", err, out)
		}
	})
	t.Run("없는 커밋", func(t *testing.T) {
		if out, err := run(t, strings.Repeat("0", 40)); err == nil {
			t.Errorf("통과함\n%s", out)
		}
	})
}

// pinContinueOnError는 pin job과 그 단계 가운데 continue-on-error 키가 있는 곳을 찾는다.
// 값이 식일 수 있어 false를 포함해 키 자체를 받지 않는다. 구조체로 읽으면 값이 빈 키를 구분하지 못해 맵으로 읽는다.
func pinContinueOnError(data []byte) (found []string, err error) {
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
	pin := w.Jobs["pin"]
	if hasKey(pin) {
		found = append(found, "job")
	}
	steps, _ := pin["steps"].([]any)
	if len(steps) == 0 {
		return nil, errors.New("pin에 단계가 없음")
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

// 고정 커밋이 뒤처졌는데 pin이 성공으로 표시되면 알림이 가지 않는다.
func TestPinFailureIsNotIgnored(t *testing.T) {
	data, err := os.ReadFile(registryWorkflow)
	if err != nil {
		t.Fatal(err)
	}
	found, err := pinContinueOnError(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) > 0 {
		t.Errorf("continue-on-error가 있음: %q", found)
	}

	const (
		jobLine      = "  pin:\n"
		checkoutLine = "      - uses: actions/checkout@v4\n"
		pinLine      = "      - name: ontology actions\n"
	)
	cases := []struct{ name, after, add, want string }{
		{"job", jobLine, "    continue-on-error: true\n", "job"},
		{"job의 식", jobLine, "    continue-on-error: ${{ github.actor != '' }}\n", "job"},
		{"checkout 단계", checkoutLine, "        continue-on-error: true\n", "단계 0"},
		{"비교 단계", pinLine, "        continue-on-error: true\n", "단계 1"},
		{"비교 단계의 식", pinLine, "        continue-on-error: ${{ github.actor != '' }}\n", "단계 1"},
		{"false", pinLine, "        continue-on-error: false\n", "단계 1"},
		{"빈 값", pinLine, "        continue-on-error:\n", "단계 1"},
		{"대소문자", pinLine, "        Continue-On-Error: true\n", "단계 1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if strings.Count(string(data), c.after) != 1 {
				t.Fatalf("%q가 한 번 나오지 않음", c.after)
			}
			found, err := pinContinueOnError([]byte(strings.Replace(string(data), c.after, c.after+c.add, 1)))
			if err != nil || !slices.Equal(found, []string{c.want}) {
				t.Errorf("found %q, err %v, want %q", found, err, c.want)
			}
		})
	}

	// 검사할 자리를 찾지 못하면 통과시키지 않는다.
	for _, broken := range []string{
		"jobs: {other: {steps: [{run: a}]}}",
		"jobs: {pin: {steps: []}}",
		"jobs: {pin: {steps: [a]}}",
	} {
		if found, err := pinContinueOnError([]byte(broken)); err == nil {
			t.Errorf("%s: 오류 없이 %q", broken, found)
		}
	}
}
