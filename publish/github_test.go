package publish

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

func answerGitHub(w http.ResponseWriter, code int, body string) {
	w.WriteHeader(code)
	_, _ = io.WriteString(w, body)
}

func github(s *server) *GitHub {
	g := NewGitHub(token, s.Client())
	g.url = s.URL
	return g
}

func TestGitHub_Failures(t *testing.T) {
	reset := strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10)
	for name, c := range map[string]struct {
		code           int
		header         map[string]string
		body           string
		unknown, retry bool
		after          time.Duration // 이 값보다 길어야 한다
	}{
		"429":         {429, map[string]string{"Retry-After": "30"}, `{}`, false, true, 29 * time.Second},
		"403 두 번째 제한": {403, nil, `{"message":"You have exceeded a secondary rate limit"}`, false, true, 0},
		"403 남은 수 0":  {403, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": reset}, `{}`, false, true, 50 * time.Second},
		"403 권한":      {403, map[string]string{"X-RateLimit-Remaining": "10"}, `{"message":"Resource not accessible"}`, false, false, 0},
		"401":         {401, nil, `{}`, false, true, 0},
		"422":         {422, nil, `{"message":"line must be part of the diff"}`, false, false, 0},
		"옮긴 저장소":      {301, map[string]string{"Location": "/repositories/1"}, `{}`, false, false, 0},
		"502":         {502, nil, ``, true, false, 0},
		"id 없음":       {201, nil, `{}`, true, false, 0},
	} {
		t.Run(name, func(t *testing.T) {
			s := serve(t, func(w http.ResponseWriter, _ request) {
				for k, v := range c.header {
					w.Header().Set(k, v)
				}
				answerGitHub(w, c.code, c.body)
			})
			_, err := github(s).comment(t.Context(), repo, 24, "답")
			var unsent *sendError
			if err == nil || errors.Is(err, errUnknown) != c.unknown || errors.As(err, &unsent) == c.unknown {
				t.Fatal(err)
			}
			if unsent != nil && (unsent.retry != c.retry || unsent.after < c.after) {
				t.Errorf("%+v", unsent)
			}
			if c.code == 422 && !strings.Contains(err.Error(), "part of the diff") {
				t.Errorf("이유가 없음: %v", err)
			}
			if len(s.requests) != 1 {
				t.Errorf("요청 %d개", len(s.requests))
			}
		})
	}
}

func TestGitHub_RepositoryName(t *testing.T) {
	s := serve(t, func(http.ResponseWriter, request) { t.Error("요청을 보냄") })
	for _, name := range []string{"bot-loop/..", "bot-loop/.", "a/b/c", "bot-loop", ""} {
		if _, err := github(s).comment(t.Context(), name, 1, "답"); err == nil {
			t.Errorf("%q를 받음", name)
		}
	}
}

func TestGitHub_Readback(t *testing.T) {
	want := review{CommitID: "c1", Body: "요약", Comments: []reviewComment{{}, {}}}
	for name, c := range map[string]struct {
		review, comments string
		same             bool
	}{
		"같음":     {`{"state":"COMMENTED","commit_id":"c1","body":"요약\r\n"}`, `[{},{}]`, true},
		"지적이 빠짐": {`{"state":"COMMENTED","commit_id":"c1","body":"요약"}`, `[{}]`, false},
		"다른 커밋":  {`{"state":"COMMENTED","commit_id":"c2","body":"요약"}`, `[{},{}]`, false},
		"다른 요약":  {`{"state":"COMMENTED","commit_id":"c1","body":"요"}`, `[{},{}]`, false},
		"초안":     {`{"state":"PENDING","commit_id":"c1","body":"요약"}`, `[{},{}]`, false},
	} {
		s := serve(t, func(w http.ResponseWriter, r request) {
			if strings.Contains(r.line, "/comments") {
				answerGitHub(w, 200, c.comments)
			} else {
				answerGitHub(w, 200, c.review)
			}
		})
		if err := github(s).readback(t.Context(), repo, 24, "9", want); (err == nil) != c.same || err != nil && !errors.Is(err, errReadback) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// 읽기 실패는 게시 여부와 관계없어 다시 시도할 수 있다.
	s := serve(t, func(w http.ResponseWriter, _ request) { answerGitHub(w, 502, "") })
	if err := github(s).readback(t.Context(), repo, 24, "9", want); err == nil || errors.Is(err, errUnknown) || errors.Is(err, errReadback) {
		t.Error(err)
	}
}
