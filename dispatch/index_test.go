package dispatch

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/bot-loop/bot-runtime/botdef"
)

const testSettings = `{
  "slack_apps": {"chat": "A0CHAT", "notify": "A0NOTIFY"},
  "values": {
    "doc_answer_rooms": ["C0DOC", "C0BOTH"],
    "code_research_rooms": ["C0CODE", "C0BOTH"],
    "deploy_config_repositories": ["Example-Org/Deploy"],
    "deploy_report_room": ["C0REPORT"]
  }
}`

func write(t testing.TB, file, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func edit(t *testing.T, file, old, replacement string) {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), old) {
		t.Fatalf("%s에 %q가 없음", file, old)
	}
	write(t, file, strings.Replace(string(data), old, replacement, 1))
}

// examples는 예시 정의 셋과 설정 파일을 임시 디렉터리에 둔다.
func examples(t *testing.T) (dir, settings string) {
	t.Helper()
	dir, settings = t.TempDir(), filepath.Join(t.TempDir(), "settings.json")
	if err := os.CopyFS(dir, os.DirFS("../examples/bots")); err != nil {
		t.Fatal(err)
	}
	write(t, settings, testSettings)
	return dir, settings
}

func openDefinitions(t *testing.T, dir, settings string) *Definitions {
	t.Helper()
	d, err := OpenDefinitions(dir, settings)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestOpenDefinitions_Rejects(t *testing.T) {
	const doc, deploy = "doc-answer/bot.yaml", "deploy-verify/bot.yaml"
	cases := []struct {
		name string
		edit func(t *testing.T, dir, settings string)
		want string
	}{
		{"설정에 없는 방 이름", func(t *testing.T, _, settings string) {
			edit(t, settings, `"doc_answer_rooms"`, `"other"`)
		}, "정의 doc-answer: 설정의 values에 doc_answer_rooms가 없음"},
		{"설정에 없는 저장소 이름", func(t *testing.T, _, settings string) {
			edit(t, settings, `"deploy_config_repositories"`, `"other"`)
		}, "deploy_config_repositories가 없음"},
		{"설정에 없는 게시 방 이름", func(t *testing.T, _, settings string) {
			edit(t, settings, `"deploy_report_room"`, `"other"`)
		}, "deploy_report_room가 없음"},
		{"게시 방이 둘", func(t *testing.T, _, settings string) {
			edit(t, settings, `["C0REPORT"]`, `["C0REPORT", "C0OTHER"]`)
		}, "값이 하나여야 함. 지금 2개"},
		{"게시 방이 없음", func(t *testing.T, _, settings string) {
			edit(t, settings, `["C0REPORT"]`, `[]`)
		}, "값이 하나여야 함. 지금 0개"},
		{"설정에 없는 링크 호스트 이름", func(t *testing.T, dir, _ string) {
			edit(t, filepath.Join(dir, doc), "[github.com]", "[config.link_host]")
		}, "link_host가 없음"},
		{"설정에 없는 Slack 앱", func(t *testing.T, _, settings string) {
			edit(t, settings, `"chat"`, `"chatt"`)
		}, "slack_apps에 chat가 없음"},
		{"설정의 모르는 필드", func(t *testing.T, _, settings string) {
			edit(t, settings, `"slack_apps"`, `"slack_teams": {}, "slack_apps"`)
		}, "slack_teams"},
		{"설정의 중복 키", func(t *testing.T, _, settings string) {
			edit(t, settings, `"code_research_rooms"`, `"doc_answer_rooms"`)
		}, "duplicate"},
		{"검사에 걸리는 정의", func(t *testing.T, dir, _ string) {
			edit(t, filepath.Join(dir, deploy), "tier: core", "tier: other")
		}, "/tier"},
		{"설정 파일 없음", func(t *testing.T, _, settings string) {
			if err := os.Remove(settings); err != nil {
				t.Fatal(err)
			}
		}, "settings.json"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir, settings := examples(t)
			c.edit(t, dir, settings)
			d, err := OpenDefinitions(dir, settings)
			if d != nil || err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("오류 %v, 기대값 %q", err, c.want)
			}
		})
	}
}

// 아직 켜지 않은 정의의 방을 설정에 먼저 적지 않아도 다른 봇이 돈다.
func TestOpenDefinitions_DisabledNeedsNoSettings(t *testing.T) {
	dir, settings := examples(t)
	edit(t, filepath.Join(dir, "doc-answer/bot.yaml"), "enabled: true", "enabled: false")
	edit(t, settings, `"doc_answer_rooms"`, `"other"`)
	openDefinitions(t, dir, settings)
}

func TestExpand_HostStartingWithConfig(t *testing.T) {
	s := Settings{Values: map[string][]string{"hosts": {"a.example.com", "b.example.com"}}}
	got, err := s.expand([]string{"config.example.com", "config.hosts"})
	if want := []string{"config.example.com", "a.example.com", "b.example.com"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("%v, %v. 기대값 %v", got, err, want)
	}
}

func TestReload(t *testing.T) {
	dir, settings := examples(t)
	prompt := filepath.Join(dir, "doc-answer/prompt.md")
	d := openDefinitions(t, dir, settings)
	reload := func(want bool) {
		t.Helper()
		if changed, err := d.Reload(); err != nil || changed != want {
			t.Fatalf("Reload = %v, %v. 기대값 %v", changed, err, want)
		}
	}
	version := func() string {
		t.Helper()
		r := route(t, d.Index(), mention("C0DOC", ""))
		if len(r.Tasks) != 1 {
			t.Fatalf("작업 %d개", len(r.Tasks))
		}
		return r.Tasks[0].BotVersion
	}

	first := version()
	if want, err := botdef.Version(filepath.Join(dir, "doc-answer")); err != nil || first != want {
		t.Fatalf("버전 %s, 기대값 %s, 오류 %v", first, want, err)
	}
	reload(false)

	write(t, prompt, "짧게 답한다.\n")
	reload(true)
	second := version()
	if second == first {
		t.Error("프롬프트를 바꿨는데 버전이 같음")
	}

	// 검사, 설정, 파일 읽기 중 어디서 실패해도 이전 정의로 계속 나눈다.
	for name, file := range map[string]string{
		"정의": filepath.Join(dir, "doc-answer/bot.yaml"), "런타임 설정": filepath.Join(dir, "runtime.yaml"), "설정": settings,
	} {
		before, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		write(t, file, "{")
		for range 2 { // 고칠 때까지 매번 오류를 돌려준다
			if changed, err := d.Reload(); err == nil || changed {
				t.Errorf("%s: 깨진 파일에서 Reload = %v, %v", name, changed, err)
			}
		}
		if version() != second {
			t.Errorf("%s: 이전 정의가 바뀜", name)
		}
		write(t, file, string(before))
		reload(false)
	}
	if err := os.Remove(filepath.Join(dir, "doc-answer/bot.yaml")); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Reload(); err == nil || version() != second {
		t.Errorf("정의 파일이 없는데 오류 %v", err)
	}
	if err := os.RemoveAll(filepath.Join(dir, "doc-answer")); err != nil {
		t.Fatal(err)
	}
	reload(true)
	if r := route(t, d.Index(), mention("C0DOC", "")); len(r.Tasks) != 0 {
		t.Error("지운 봇에 작업이 감")
	}

	edit(t, settings, "C0CODE", "C0NEW")
	reload(true)
	if r := route(t, d.Index(), mention("C0NEW", "")); len(r.Tasks) != 1 {
		t.Error("설정에 더한 방이 적용되지 않음")
	}
}

// swapError는 링크를 바꿔 끼우는 동안 Reload가 돌려줄 수 있는 오류인지 본다.
// macOS는 경로를 따라가는 중에 링크가 바뀌면 open과 lstat이 EINVAL로 실패할 때가 있다.
func swapError(goos string, err error) bool {
	if goos == "darwin" && errors.Is(err, syscall.EINVAL) {
		return true
	}
	return strings.Contains(err.Error(), "읽는 동안")
}

func TestSwapError(t *testing.T) {
	open := func(errno syscall.Errno) error {
		return fmt.Errorf("botdef: %w", &fs.PathError{Op: "open", Path: "current/bots", Err: errno})
	}
	cases := []struct {
		name, goos string
		err        error
		want       bool
	}{
		{"macOS의 EINVAL", "darwin", open(syscall.EINVAL), true},
		{"macOS의 ENOENT", "darwin", open(syscall.ENOENT), false},
		{"macOS의 EACCES", "darwin", open(syscall.EACCES), false},
		{"Linux의 EINVAL", "linux", open(syscall.EINVAL), false},
		{"글자만 같은 오류", "darwin", errors.New("invalid argument"), false},
		{"macOS의 섞인 읽기", "darwin", errors.New("dispatch: 읽는 동안 정의나 설정이 바뀜"), true},
		{"Linux의 섞인 읽기", "linux", errors.New("dispatch: 읽는 동안 정의나 설정이 바뀜"), true},
	}
	for _, c := range cases {
		if got := swapError(c.goos, c.err); got != c.want {
			t.Errorf("%s: %v, 기대값 %v", c.name, got, c.want)
		}
	}
}

// startSwaps는 swap(1)부터 swap(n)까지 부르는 고루틴을 띄우고 결과를 채널로 돌려준다.
// 테스트가 도중에 실패해도 고루틴이 끝난 뒤에 임시 디렉터리를 지우도록 Cleanup에서 기다린다.
// 임시 디렉터리를 만든 뒤에 불러야 이 순서가 된다.
func startSwaps(t *testing.T, n int, swap func(int) error) <-chan error {
	t.Helper()
	result, stopped := make(chan error, 1), make(chan struct{})
	t.Cleanup(func() { <-stopped })
	go func() {
		defer close(stopped)
		for i := range n {
			if err := swap(i + 1); err != nil {
				result <- err
				return
			}
			time.Sleep(200 * time.Microsecond) // 읽기 한 번에 여러 번 바뀌어야 섞인 읽기가 매번 생긴다
		}
		result <- nil
	}()
	return result
}

func TestStartSwaps_WaitsOnEarlyExit(t *testing.T) {
	const swaps = 20
	var swapped atomic.Int32
	t.Run("먼저 끝나는 테스트", func(t *testing.T) {
		startSwaps(t, swaps, func(int) error {
			time.Sleep(time.Millisecond)
			swapped.Add(1)
			return nil
		})
	})
	if got := swapped.Load(); got != swaps {
		t.Errorf("%d번 바꾼 뒤에 끝남, 기대값 %d", got, swaps)
	}
}

// 정의 디렉터리를 통째로 바꿔 끼우는 동안 읽어도 버전과 내용이 같은 정의에서 나온다.
func TestReload_WhileSwapping(t *testing.T) {
	const swaps = 300
	root := t.TempDir()
	_, settings := examples(t)
	versions := map[string]int{}
	for i := range swaps + 1 {
		bots := filepath.Join(root, fmt.Sprint("v", i), "bots")
		if err := os.CopyFS(filepath.Join(bots, "doc-answer"), os.DirFS("../examples/bots/doc-answer")); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(bots, "runtime.yaml"), "max_total_concurrency: 4\n")
		edit(t, filepath.Join(bots, "doc-answer/bot.yaml"), "max_tokens_per_run: 60000", fmt.Sprint("max_tokens_per_run: ", 60000+i))
		v, err := botdef.Version(filepath.Join(bots, "doc-answer"))
		if err != nil {
			t.Fatal(err)
		}
		versions[v] = 60000 + i
	}
	swap := func(i int) error {
		next := filepath.Join(root, "next")
		if err := os.Symlink(fmt.Sprint("v", i), next); err != nil {
			return err
		}
		return os.Rename(next, filepath.Join(root, "current"))
	}
	if err := swap(0); err != nil {
		t.Fatal(err)
	}
	d := openDefinitions(t, filepath.Join(root, "current/bots"), settings)
	check := func() {
		t.Helper()
		got := route(t, d.Index(), mention("C0DOC", "")).Tasks[0]
		if want := versions[got.BotVersion]; got.Budget.MaxTokens != int64(want) {
			t.Fatalf("버전 %s의 토큰 상한은 %d인데 %d", got.BotVersion, want, got.Budget.MaxTokens)
		}
	}
	done := startSwaps(t, swaps, swap)
	for running := true; running; {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			running = false
		default:
		}
		// 도중에 바뀐 읽기는 오류이고 이전 색인이 남는다. 어느 쪽이든 색인은 섞이지 않는다.
		before := d.Index()
		if changed, err := d.Reload(); err != nil {
			if !swapError(runtime.GOOS, err) {
				t.Fatal(err)
			}
			if changed || d.Index() != before {
				t.Fatalf("오류 %v 뒤에 색인이 바뀜", err)
			}
		}
		check()
	}
	if _, err := d.Reload(); err != nil {
		t.Fatal(err)
	}
	if got := route(t, d.Index(), mention("C0DOC", "")).Tasks[0].Budget.MaxTokens; got != 60000+swaps {
		t.Errorf("마지막 정의의 토큰 상한 %d", got)
	}
}
