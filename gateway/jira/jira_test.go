package jira

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/bot-loop/bot-runtime/event"
	"github.com/bot-loop/bot-runtime/gateway"
	"github.com/bot-loop/bot-runtime/inbox"
)

const (
	secret = "test-secret"
	site   = "example.atlassian.net"
)

// memory는 inbox처럼 같은 중복 키를 한 번만 저장한다. err가 있으면 저장하지 않는다.
type memory struct {
	rows []event.Received
	err  error
}

func (m *memory) Put(_ context.Context, r event.Received) (inbox.Result, error) {
	if m.err != nil {
		return "", m.err
	}
	for _, old := range m.rows {
		if old.DedupeKey == r.DedupeKey {
			return inbox.Duplicate, nil
		}
	}
	m.rows = append(m.rows, r)
	return inbox.Stored, nil
}

func server(t *testing.T, store gateway.Store, log io.Writer) http.Handler {
	t.Helper()
	hook, err := Webhook([]byte(secret), site, []string{"DEMO", "OPS_2"})
	if err != nil {
		t.Fatal(err)
	}
	s, err := gateway.NewServer(store, slog.New(slog.NewJSONHandler(log, nil)), hook)
	if err != nil {
		t.Fatal(err)
	}
	return s.Handler
}

func request(id, retry, signature string, body io.Reader) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/webhooks/jira", body)
	for key, value := range map[string]string{
		"X-Atlassian-Webhook-Identifier": id, "X-Atlassian-Webhook-Retry": retry, "X-Hub-Signature": signature,
	} {
		if value != "" {
			r.Header.Set(key, value)
		}
	}
	return r
}

func send(h http.Handler, id, retry, body, signature string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, request(id, retry, signature, strings.NewReader(body)))
	return w
}

func sign(body string) string { return gateway.Sign([]byte(secret), []byte(body)) }

func golden(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile("../../event/testdata/jira-created." + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// Jira 문서의 검증용 값이다.
// https://developer.atlassian.com/cloud/jira/platform/webhooks/#testing-the-webhook-payload-validation
func TestSign_JiraExample(t *testing.T) {
	const want = "sha256=a4771c39fbe90f317c7824e83ddef3caae9cb3d976c214ace1f2937e133263c9"
	if got := gateway.Sign([]byte("It's a Secret to Everybody"), []byte("Hello World!")); got != want {
		t.Errorf("서명 %s, 기대값 %s", got, want)
	}
}

func TestWebhook_StoresGoldenEventOnce(t *testing.T) {
	var want event.Event
	if err := json.Unmarshal([]byte(golden(t, "event")), &want); err != nil {
		t.Fatal(err)
	}
	var store memory
	h, body := server(t, &store, io.Discard), golden(t, "body")
	for _, c := range []struct{ retry, reply string }{{"", "stored\n"}, {"1", "duplicate\n"}} {
		w := send(h, want.DedupeKey, c.retry, body, sign(body))
		if w.Code != 200 || w.Body.String() != c.reply {
			t.Errorf("응답 %d %q, 기대값 200 %q", w.Code, w.Body, c.reply)
		}
	}
	if len(store.rows) != 1 {
		t.Fatalf("저장한 이벤트 %d개, 기대값 1개", len(store.rows))
	}
	got, err := event.New(store.rows[0], want.ReceivedAt)
	if err != nil {
		t.Fatal(err)
	}
	if string(got.Body) != body {
		t.Error("저장한 본문이 받은 바이트와 다름")
	}
	got.Body, want.Body = nil, nil
	if !reflect.DeepEqual(got, want) {
		t.Errorf("이벤트 %+v, 기대값 %+v", got, want)
	}
}

// 서버판은 식별 헤더를 보내지 않을 수 있다. 본문의 timestamp가 같은 이벤트인지 가른다.
func TestWebhook_WithoutIdentifier(t *testing.T) {
	var store memory
	h, body := server(t, &store, io.Discard), golden(t, "body")
	next := strings.Replace(body, "1798000000000", "1798000000001", 1)
	for _, c := range []struct{ body, reply string }{
		{body, "stored\n"}, {body, "duplicate\n"}, {next, "stored\n"},
	} {
		if w := send(h, "", "", c.body, sign(c.body)); w.Code != 200 || w.Body.String() != c.reply {
			t.Errorf("응답 %d %q, 기대값 200 %q", w.Code, w.Body, c.reply)
		}
	}
	if len(store.rows) != 2 {
		t.Fatalf("저장한 이벤트 %d개, 기대값 2개", len(store.rows))
	}
	if got, want := store.rows[0].DedupeKey, inbox.JiraKey(http.Header{}, []byte(body)); got != want {
		t.Errorf("중복 키 %q, 기대값 %q", got, want)
	}
}

// Jira는 408, 409, 425, 429, 5xx에만 다시 보낸다. 저장하지 못한 이벤트를 다시 받으려면 이 코드로 답해야 한다.
func TestWebhook_FailureIsRetried(t *testing.T) {
	store := memory{err: errors.New("DB 연결 실패")}
	var log bytes.Buffer
	h, body := server(t, &store, &log), golden(t, "body")

	w := httptest.NewRecorder()
	h.ServeHTTP(w, request("id-1", "", sign(body), io.MultiReader(strings.NewReader(body[:10]), iotest.ErrReader(io.ErrUnexpectedEOF))))
	if w.Code != 408 {
		t.Errorf("본문이 끊겼을 때의 응답 %d, 기대값 408", w.Code)
	}
	if w := send(h, "id-1", "1", body, sign(body)); w.Code != 503 {
		t.Errorf("저장하지 못했을 때의 응답 %d, 기대값 503", w.Code)
	}
	store.err = nil
	if w := send(h, "id-1", "2", body, sign(body)); w.Code != 200 || w.Body.String() != "stored\n" {
		t.Errorf("재시도의 응답 %d %q, 기대값 200 stored", w.Code, w.Body)
	}
	if w := send(h, "id-1", "3", body, sign(body)); w.Code != 200 || w.Body.String() != "duplicate\n" {
		t.Errorf("저장한 뒤 온 재시도의 응답 %d %q, 기대값 200 duplicate", w.Code, w.Body)
	}
	send(h, "id-2", "", body, sign(body))

	type line struct {
		Msg    string `json:"msg"`
		Key    string `json:"dedupe_key"`
		Retry  string `json:"retry"`
		Result string `json:"result"`
	}
	var got []line
	for decoder := json.NewDecoder(&log); decoder.More(); {
		var l line
		if err := decoder.Decode(&l); err != nil {
			t.Fatal(err)
		}
		got = append(got, l)
	}
	want := []line{
		{Msg: "웹훅 거절"},
		{"저장 실패", "id-1", "1", ""},
		{"재시도 수신", "id-1", "2", "stored"},
		{"재시도 수신", "id-1", "3", "duplicate"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("로그 %+v, 기대값 %+v", got, want)
	}
}

func issue(project string) string {
	return `{"webhookEvent":"comment_created","issue":{"key":"DEMO-1","fields":{"project":{"key":"` + project + `"}}}}`
}

func TestWebhook_Allowlist(t *testing.T) {
	for _, c := range []struct {
		name, body string
		stored     bool
	}{
		{"허용한 프로젝트", issue("DEMO"), true},
		{"밑줄이 든 프로젝트", issue("OPS_2"), true},
		{"허용 밖 프로젝트", issue("OTHER"), false},
		{"앞부분만 같은 프로젝트", issue("DEMO2"), false},
		{"프로젝트가 빈 이슈", issue(""), false},
		{"이슈가 없는 이벤트", `{"webhookEvent":"sprint_started","sprint":{"id":1}}`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			var store memory
			w := send(server(t, &store, io.Discard), "id-1", "", c.body, sign(c.body))
			reply := replyIgnored + "\n"
			if c.stored {
				reply = "stored\n"
			}
			if w.Code != 200 || w.Body.String() != reply {
				t.Errorf("응답 %d %q, 기대값 200 %q", w.Code, w.Body, reply)
			}
			if (len(store.rows) == 1) != c.stored {
				t.Errorf("저장한 이벤트 %+v", store.rows)
			}
		})
	}
}

func TestWebhook_Rejects(t *testing.T) {
	allowed := issue("DEMO")
	noEvent := strings.Replace(allowed, "webhookEvent", "transition", 1)
	for _, c := range []struct {
		name, body, signature string
		status                int
		reply                 string
	}{
		{"다른 비밀값", allowed, gateway.Sign([]byte("other"), []byte(allowed)), 401, "서명이 맞지 않음"},
		{"다른 본문의 서명", allowed, sign(allowed + " "), 401, "서명이 맞지 않음"},
		{"서명 없음", allowed, "", 401, "서명이 맞지 않음"},
		{"webhookEvent 없음", noEvent, sign(noEvent), 400, "webhookEvent"},
		{"본문 제외 설정", "", sign(""), 400, "Exclude body"},
		{"객체가 아닌 본문", "[]", sign("[]"), 400, "JSON"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var store memory
			w := send(server(t, &store, io.Discard), "id-1", "", c.body, c.signature)
			if w.Code != c.status || !strings.Contains(w.Body.String(), c.reply) {
				t.Errorf("응답 %d %q, 기대값 %d %q", w.Code, w.Body, c.status, c.reply)
			}
			if len(store.rows) != 0 {
				t.Errorf("저장함: %+v", store.rows)
			}
		})
	}
}

func TestWebhook_RejectsBadConfig(t *testing.T) {
	good := []string{"DEMO"}
	for _, c := range []struct {
		site     string
		projects []string
	}{
		{"", good}, {"https://example.atlassian.net", good}, {"Example.atlassian.net", good},
		{"example.atlassian.net/", good}, {strings.Repeat("a", 254), good},
		{site, nil}, {site, []string{""}}, {site, []string{"*"}}, {site, []string{"demo"}},
		{site, []string{"DEMO-1"}}, {site, []string{"DEMO", "1A"}},
	} {
		if _, err := Webhook([]byte(secret), c.site, c.projects); err == nil {
			t.Errorf("사이트 %q, 허용 목록 %q를 받음", c.site, c.projects)
		}
	}
}
