package locate

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bot-loop/bot-runtime/botdef"
)

func TestCommit_FindsPastDefinitions(t *testing.T) {
	root := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", root, "-c", "user.name=test", "-c", "user.email=test@example.com"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	dir := filepath.Join(root, "bots", "doc-answer")
	if err := os.CopyFS(dir, os.DirFS("../../examples/bots/doc-answer")); err != nil {
		t.Fatal(err)
	}
	commit := func(prompt string) (version, id string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "prompt.md"), []byte(prompt), 0o600); err != nil {
			t.Fatal(err)
		}
		version, err := botdef.Version(dir)
		if err != nil {
			t.Fatal(err)
		}
		git("add", ".")
		git("commit", "-qm", prompt)
		return version, git("rev-parse", "HEAD")
	}
	git("init", "-q")
	want := map[string]string{}
	for _, prompt := range []string{"첫 글", "둘째 글"} {
		version, id := commit(prompt)
		want[version] = id
	}
	git("rm", "-rq", "bots/doc-answer") // 지운 정의도 찾는다
	git("commit", "-qm", "지움", "--allow-empty")
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	for version, id := range want {
		if got, err := Commit(t.Context(), dir, version); err != nil || got != id {
			t.Errorf("버전 %s: 커밋 %q, %v. 기대값 %s", version, got, err, id)
		}
	}
	if got, err := Commit(t.Context(), dir, "0000000000000000"); err == nil || !strings.Contains(err.Error(), "이력에 버전") {
		t.Errorf("없는 버전: %q, %v", got, err)
	}
	if got, err := Commit(t.Context(), filepath.Join(t.TempDir(), "bots", "a"), "0000000000000000"); err == nil {
		t.Errorf("저장소가 아닌 곳: %q", got)
	}
}
