package botdef

import (
	"os"
	"path/filepath"
	"testing"
)

// bot.yaml "id: a\n", prompt.md "p\n"의 버전. 계산법이 바뀌면 실행 기록의 bot.version이 끊긴다.
// printf 'bot.yaml\0006\000id: a\nprompt.md\0002\000p\n' | shasum -a 256
const pinnedVersion = "1a6a7522cb1ff66c"

func definition(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	write(t, dir, "bot.yaml", "id: a\n")
	write(t, dir, "prompt.md", "p\n")
	return dir
}

func version(t *testing.T, dir string) string {
	t.Helper()
	v, err := Version(dir)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestVersion(t *testing.T) {
	if got := version(t, definition(t)); got != pinnedVersion {
		t.Fatalf("got %s, want %s", got, pinnedVersion)
	}

	same := definition(t)
	write(t, same, "bot.yaml", "id: a\r\n")
	write(t, same, ".DS_Store", "x")
	write(t, same, ".cache/x", "x")
	if got := version(t, same); got != pinnedVersion {
		t.Errorf("CRLF와 점 파일: got %s, want %s", got, pinnedVersion)
	}

	for name, change := range map[string]func(string){
		"내용":   func(dir string) { write(t, dir, "prompt.md", "q\n") },
		"새 파일": func(dir string) { write(t, dir, "eval/case.yaml", "") },
		"이름": func(dir string) {
			if err := os.Rename(filepath.Join(dir, "prompt.md"), filepath.Join(dir, "other.md")); err != nil {
				t.Fatal(err)
			}
		},
	} {
		dir := definition(t)
		change(dir)
		if got := version(t, dir); got == pinnedVersion {
			t.Errorf("%s가 바뀌어도 버전이 같음", name)
		}
	}
}

// macOS는 한글 파일 이름을 NFD로 돌려줄 수 있다.
func TestVersionNormalizesPaths(t *testing.T) {
	composed, decomposed := definition(t), definition(t)
	write(t, composed, "\uac00.md", "x")
	write(t, decomposed, "\u1100\u1161.md", "x")
	if a, b := version(t, composed), version(t, decomposed); a != b {
		t.Errorf("NFC %s, NFD %s", a, b)
	}
}

func TestVersionRejects(t *testing.T) {
	linkedFile := definition(t)
	symlink(t, "prompt.md", filepath.Join(linkedFile, "link.md"))
	linkedDot := definition(t)
	symlink(t, "prompt.md", filepath.Join(linkedDot, ".link"))
	linkedRoot := filepath.Join(t.TempDir(), "a")
	symlink(t, definition(t), linkedRoot)

	for name, dir := range map[string]string{
		"파일 링크":       linkedFile,
		"점 파일 링크":     linkedDot,
		"디렉터리 링크":     linkedRoot,
		"디렉터리 링크/":    linkedRoot + "/",
		"디렉터리 링크/.":   linkedRoot + "/.",
		"빈 경로":        "",
		"bot.yaml 없음": t.TempDir(),
		"파일":          filepath.Join(definition(t), "bot.yaml"),
		"없는 경로":       filepath.Join(t.TempDir(), "none"),
	} {
		if v, err := Version(dir); err == nil {
			t.Errorf("%s: 통과함 %s", name, v)
		}
	}
}
