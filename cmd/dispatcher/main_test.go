package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bot-loop/bot-runtime/dispatch"
	"github.com/bot-loop/bot-runtime/event"
	"github.com/bot-loop/bot-runtime/inbox"
)

// keyringJSON은 테스트용 페이로드 암호화 키 파일이다. 키는 0으로 채운 32바이트다.
const keyringJSON = `{"write":"a","keys":{"a":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}}`

// files는 예시 정의와 설정 파일을 임시 디렉터리에 둔다. push를 받는 봇은 deploy-verify 하나다.
func files(t *testing.T) (bots, settings string) {
	t.Helper()
	bots, settings = t.TempDir(), filepath.Join(t.TempDir(), "settings.json")
	if err := os.CopyFS(bots, os.DirFS("../../examples/bots")); err != nil {
		t.Fatal(err)
	}
	write(t, settings, `{"slack_apps": {"chat": "A0CHAT"}, "values": {"doc_answer_rooms": [], "code_research_rooms": [],
		"deploy_config_repositories": ["example-org/deploy"], "deploy_report_room": ["C0REPORT"]}}`)
	return bots, settings
}

func write(t *testing.T, file, text string) {
	t.Helper()
	if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func push(key, repository string) event.Received {
	return event.Received{Source: event.SourceGitHub, DedupeKey: key, Tenant: "example-org", Type: "push",
		Body: fmt.Appendf(nil, `{"repository":{"full_name":%q}}`, repository)}
}

func TestRun_Usage(t *testing.T) {
	const db = "postgres://127.0.0.1/none"
	cases := []struct {
		name string
		args []string
		db   string
	}{
		{"인자 없음", nil, db},
		{"모르는 명령", []string{"start", "-bots", "b", "-settings", "s"}, db},
		{"모르는 플래그", []string{"preview", "-bots", "b", "-settings", "s", "-x"}, db},
		{"남는 인자", []string{"preview", "-bots", "b", "-settings", "s", "x"}, db},
		{"실행할 정의 디렉터리 없음", []string{"run", "-settings", "s"}, db},
		{"실행할 설정 파일 없음", []string{"run", "-bots", "b"}, db},
		{"실행할 DB 주소 없음", []string{"run", "-bots", "b", "-settings", "s"}, ""},
		{"정의 디렉터리 없음", []string{"preview", "-settings", "s"}, db},
		{"설정 파일 없음", []string{"preview", "-bots", "b"}, db},
		{"DB 주소 없음", []string{"preview", "-bots", "b", "-settings", "s"}, ""},
		{"건 사람 없음", []string{"block", "-bot", "a", "-scope", "start", "-reason", "r", "-bots", "b"}, db},
		{"정의 디렉터리 없는 차단", []string{"block", "-bot", "a", "-scope", "start", "-by", "u", "-reason", "r"}, db},
		{"푼 사람 없음", []string{"unblock", "-bot", "a", "-scope", "start"}, db},
		{"취소한 이유 없음", []string{"cancel", "-bot", "a", "-by", "u"}, db},
		{"봇 없는 취소", []string{"cancel", "-by", "u", "-reason", "r"}, db},
		{"다른 명령의 플래그", []string{"blocks", "-bot", "a"}, db},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var stderr strings.Builder
			if code := run(t.Context(), c.args, c.db, &stderr); code != 2 || stderr.String() != usage {
				t.Errorf("종료 코드 %d, 출력 %q", code, stderr.String())
			}
		})
	}
}

func TestRun_BadDefinitions(t *testing.T) {
	bots, settings := files(t)
	write(t, settings, `{}`)
	for _, command := range []string{"run", "preview"} {
		var stderr strings.Builder
		code := run(t.Context(), []string{command, "-bots", bots, "-settings", settings}, "postgres://127.0.0.1/none", &stderr)
		if code != 1 || !strings.Contains(stderr.String(), "doc_answer_rooms") {
			t.Errorf("%s: 종료 코드 %d, 출력 %q", command, code, stderr.String())
		}
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// fakeReader는 Read가 받은 after를 남기고 answers를 차례로 돌려준다. 다 쓰면 새 행이 없다고 답한다.
type fakeReader struct {
	mu      sync.Mutex
	afters  []int64
	answers []func() (inbox.Page, error)
}

func (f *fakeReader) Read(_ context.Context, after int64, _ int) (inbox.Page, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.afters = append(f.afters, after)
	if len(f.answers) == 0 {
		return inbox.Page{Next: after}, nil
	}
	answer := f.answers[0]
	f.answers = f.answers[1:]
	return answer()
}

func (f *fakeReader) add(answer func() (inbox.Page, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers = append(f.answers, answer)
}

func (f *fakeReader) positions() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.afters)
}

func TestFollow(t *testing.T) {
	bots, settings := files(t)
	defs, err := dispatch.OpenDefinitions(bots, settings)
	if err != nil {
		t.Fatal(err)
	}
	page := func(id int64, repository string) func() (inbox.Page, error) {
		return func() (inbox.Page, error) {
			e, err := event.New(push(fmt.Sprint("k", id), repository), time.Now())
			return inbox.Page{Rows: []inbox.Row{{ID: id, Event: e}}, Next: id + 1}, err
		}
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var out lockedBuffer
		store := &fakeReader{answers: []func() (inbox.Page, error){
			page(5, "example-org/deploy"),
			func() (inbox.Page, error) { return inbox.Page{}, errors.New("DB 멈춤") },
			page(7, "example-org/other"),
		}}
		done := make(chan error, 1)
		go func() { done <- follow(ctx, defs, store, 3, slog.New(slog.NewTextHandler(&out, nil))) }()
		expect := func(lines ...string) {
			t.Helper()
			synctest.Wait()
			for _, want := range lines {
				if !strings.Contains(out.String(), want) {
					t.Errorf("로그에 %q가 없음\n%s", want, out.String())
				}
			}
		}
		time.Sleep(3 * pollEvery / 2)
		expect("msg=routed task_id=deploy-verify:github:k5 ", "DB 멈춤", "msg=unrouted source=github type=push count=1")
		// 오류 뒤에는 같은 자리부터 다시 읽는다.
		if want := []int64{3, 6, 6, 8}; !slices.Equal(store.positions(), want) {
			t.Errorf("읽은 자리 %v, 기대값 %v", store.positions(), want)
		}

		write(t, settings, `{`)
		store.add(page(9, "example-org/deploy"))
		time.Sleep(reloadEvery)
		expect("이전 정의를 씀", "task_id=deploy-verify:github:k9 ")

		write(t, settings, `{"slack_apps": {"chat": "A0CHAT"}, "values": {"doc_answer_rooms": [], "code_research_rooms": [],
			"deploy_config_repositories": ["example-org/other"], "deploy_report_room": ["C0REPORT"]}}`)
		time.Sleep(reloadEvery + pollEvery)
		expect("바뀐 정의를 읽음")
		store.add(page(11, "example-org/other"))
		time.Sleep(pollEvery)
		expect("task_id=deploy-verify:github:k11 ")

		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
}
