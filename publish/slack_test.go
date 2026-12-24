package publish

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bot-loop/bot-runtime/netout"
	"github.com/bot-loop/bot-runtime/task"
)

func copyAll(w io.Writer, r *http.Request) (int64, error) { return io.Copy(w, r.Body) }

func answerSlack(w http.ResponseWriter, body string) { _, _ = io.WriteString(w, body) }

func limited(w http.ResponseWriter, _ request) {
	w.Header().Set("Retry-After", "7")
	w.WriteHeader(http.StatusTooManyRequests)
	answerSlack(w, `{"ok":false,"error":"ratelimited"}`)
}

func TestSlack_Request(t *testing.T) {
	s := serve(t, func(w http.ResponseWriter, _ request) {
		answerSlack(w, `{"ok":true,"channel":"C0ROOM","ts":"2.000002"}`)
	})
	app := NewSlack(token, s.Client())
	app.url = s.URL
	ref, err := app.post(t.Context(), task.Target{Kind: "slack", App: "chat", Channel: room, ThreadTS: "1.000001"}, "답")
	if err != nil || ref != "C0ROOM/2.000002" {
		t.Fatalf("%q %v", ref, err)
	}
	want := request{"POST /", "Bearer test-token", `{"channel":"C0ROOM","thread_ts":"1.000001","text":"답","parse":"none","link_names":false,"unfurl_links":false,"unfurl_media":false}`}
	if got := s.posts(); len(got) != 1 || got[0] != want {
		t.Errorf("요청 %+v", got)
	}
}

// 보내지 않은 것이 확실한 실패만 sendError다. 나머지는 다시 보내면 두 번 올라갈 수 있다.
func TestSlack_Failures(t *testing.T) {
	status := func(code int, body string) func(http.ResponseWriter, request) {
		return func(w http.ResponseWriter, _ request) { w.WriteHeader(code); answerSlack(w, body) }
	}
	for name, c := range map[string]struct {
		answer  func(http.ResponseWriter, request)
		unknown bool
		retry   bool
		after   time.Duration
	}{
		"속도 제한":     {limited, false, true, 7 * time.Second},
		"본문의 속도 제한": {status(200, `{"ok":false,"error":"rate_limited"}`), false, true, 0},
		"거부":        {status(200, `{"ok":false,"error":"channel_not_found"}`), false, false, 0},
		"내부 오류":     {status(200, `{"ok":false,"error":"internal_error"}`), true, false, 0},
		"빈 응답":      {status(200, `{}`), true, false, 0},
		"깨진 응답":     {status(200, `<html>`), true, false, 0},
		"500":       {status(500, ``), true, false, 0},
		"302":       {func(w http.ResponseWriter, _ request) { w.Header().Set("Location", "/other"); w.WriteHeader(302) }, false, false, 0},
	} {
		t.Run(name, func(t *testing.T) {
			s := serve(t, c.answer)
			app := NewSlack(token, s.Client())
			app.url = s.URL
			ref, err := app.post(t.Context(), task.Target{Channel: room}, "답")
			var unsent *sendError
			if ref != "" || err == nil || errors.Is(err, errUnknown) != c.unknown || errors.As(err, &unsent) == c.unknown {
				t.Fatalf("%q %v", ref, err)
			}
			if unsent != nil && (unsent.retry != c.retry || unsent.after != c.after) {
				t.Errorf("%+v", unsent)
			}
			if len(s.requests) != 1 {
				t.Errorf("요청 %d개", len(s.requests))
			}
		})
	}
}

type failing struct{ err error }

func (f failing) RoundTrip(*http.Request) (*http.Response, error) { return nil, f.err }

func TestSlack_Transport(t *testing.T) {
	closed := serve(t, nil)
	closed.Close()
	for name, c := range map[string]struct {
		client         *http.Client
		unknown, retry bool
	}{
		"프록시 연결": {&http.Client{Transport: failing{&netout.ProxyError{StatusCode: 503, Err: errors.New("x")}}}, false, true},
		"프록시 거부": {&http.Client{Transport: failing{&netout.ProxyError{StatusCode: 404, Err: errors.New("x")}}}, false, false},
		"목록 밖":   {&http.Client{Transport: failing{netout.ErrNotAllowed}}, false, false},
		"연결 거부":  {closed.Client(), false, true},
		"도중 끊김":  {&http.Client{Transport: failing{io.ErrUnexpectedEOF}}, true, false},
	} {
		app := NewSlack(token, c.client)
		app.url = closed.URL
		_, err := app.post(t.Context(), task.Target{Channel: room}, "답")
		var unsent *sendError
		if errors.Is(err, errUnknown) != c.unknown || errors.As(err, &unsent) == c.unknown || unsent != nil && unsent.retry != c.retry {
			t.Errorf("%s: %v", name, err)
		}
	}
	app := NewSlack(func() (string, error) { return "", errors.New("파일 없음") }, closed.Client())
	if _, err := app.post(t.Context(), task.Target{}, ""); err == nil || !strings.Contains(err.Error(), "파일 없음") {
		t.Error(err)
	}
}
