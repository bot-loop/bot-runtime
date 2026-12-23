package registry

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

// pinScript는 registry.yml의 「ontology actions」 단계다. 예약 실행이 빠지면 뒤처져도 알 수 없어 함께 확인한다.
func pinScript(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("../.github/workflows/registry.yml")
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
