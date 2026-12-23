package github

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bot-loop/bot-runtime/event"
	"github.com/bot-loop/bot-runtime/gateway"
	"github.com/bot-loop/bot-runtime/inbox"
)

const secret = "test-secret"

// memory는 inbox처럼 같은 중복 키를 한 번만 저장한다.
type memory []event.Received

func (m *memory) Put(_ context.Context, r event.Received) (inbox.Result, error) {
	for _, old := range *m {
		if old.DedupeKey == r.DedupeKey {
			return inbox.Duplicate, nil
		}
	}
	*m = append(*m, r)
	return inbox.Stored, nil
}

func server(t *testing.T, store gateway.Store) http.Handler {
	t.Helper()
	hook, err := Webhook([]byte(secret), []string{"Example-Org/example-repo"})
	if err != nil {
		t.Fatal(err)
	}
	s, err := gateway.NewServer(store, slog.New(slog.DiscardHandler), hook)
	if err != nil {
		t.Fatal(err)
	}
	return s.Handler
}

func send(h http.Handler, name, delivery, body, signature string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/webhooks/github", strings.NewReader(body))
	for key, value := range map[string]string{
		"X-GitHub-Event": name, "X-GitHub-Delivery": delivery, "X-Hub-Signature-256": signature,
	} {
		if value != "" {
			r.Header.Set(key, value)
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func sign(body string) string { return gateway.Sign([]byte(secret), []byte(body)) }

func golden(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile("../../event/testdata/github-comment." + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestWebhook_StoresGoldenEventOnce(t *testing.T) {
	var want event.Event
	if err := json.Unmarshal([]byte(golden(t, "event")), &want); err != nil {
		t.Fatal(err)
	}
	var store memory
	h, body := server(t, &store), golden(t, "body")
	for _, reply := range []string{"stored\n", "duplicate\n"} {
		w := send(h, "issue_comment", want.DedupeKey, body, sign(body))
		if w.Code != 202 || w.Body.String() != reply {
			t.Errorf("응답 %d %q, 기대값 202 %q", w.Code, w.Body, reply)
		}
	}
	if len(store) != 1 {
		t.Fatalf("저장한 이벤트 %d개, 기대값 1개", len(store))
	}
	got, err := event.New(store[0], want.ReceivedAt)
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

func TestWebhook_NotStored(t *testing.T) {
	const allowed = `{"repository":{"full_name":"example-org/example-repo","owner":{"login":"example-org"}}}`
	for _, c := range []struct {
		name, event, body, signature string
		status                       int
		reply                        string
	}{
		{"서명 틀림", "push", allowed, sign(allowed + " "), 401, "서명이 맞지 않음"},
		{"서명 없음", "push", allowed, "", 401, "서명이 맞지 않음"},
		{"서명 틀린 ping", "ping", allowed, sign(""), 401, "서명이 맞지 않음"},
		{"ping", "ping", `{"zen":"Keep it logically awesome."}`, sign(`{"zen":"Keep it logically awesome."}`), 202, replyPong},
		{"허용 밖 저장소", "push", `{"repository":{"full_name":"example-org/other"}}`,
			sign(`{"repository":{"full_name":"example-org/other"}}`), 202, replyIgnored},
		{"소유자만 다름", "push", `{"repository":{"full_name":"other-org/example-repo"}}`,
			sign(`{"repository":{"full_name":"other-org/example-repo"}}`), 202, replyIgnored},
		{"저장소 없는 이벤트", "organization", `{"organization":{"login":"example-org"}}`,
			sign(`{"organization":{"login":"example-org"}}`), 202, replyIgnored},
		{"이벤트 헤더 없음", "", allowed, sign(allowed), 400, "X-GitHub-Event"},
		{"폼으로 보낸 본문", "push", "payload=%7B%7D", sign("payload=%7B%7D"), 400, "application/json"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var store memory
			w := send(server(t, &store), c.event, "delivery-1", c.body, c.signature)
			if w.Code != c.status || !strings.Contains(w.Body.String(), c.reply) {
				t.Errorf("응답 %d %q, 기대값 %d %q", w.Code, w.Body, c.status, c.reply)
			}
			if len(store) != 0 {
				t.Errorf("저장함: %+v", store)
			}
		})
	}
}

func TestReceive_Fields(t *testing.T) {
	const body = `{"ref":"refs/heads/main","repository":{"full_name":"Example-Org/Example-Repo","owner":{"login":"Example-Org"}}}`
	var store memory
	h := server(t, &store)
	send(h, "push", "", body, sign(body))
	if len(store) != 1 {
		t.Fatalf("저장한 이벤트 %d개, 기대값 1개", len(store))
	}
	got := store[0]
	if got.Type != "push" || got.Tenant != "Example-Org" {
		t.Errorf("type %q, tenant %q", got.Type, got.Tenant)
	}
	if want := inbox.GitHubKey(http.Header{}, []byte(body)); got.DedupeKey != want {
		t.Errorf("delivery 헤더가 없을 때의 중복 키 %q, 기대값 %q", got.DedupeKey, want)
	}
	if _, err := event.New(got, time.Now()); err != nil {
		t.Error(err)
	}
}

func TestWebhook_RejectsBadAllowlist(t *testing.T) {
	for _, repos := range [][]string{nil, {""}, {"*"}, {"example-org"}, {"example-org/*"}, {"example-org/a/b"}, {"example-org/a", "/b"}} {
		if _, err := Webhook([]byte(secret), repos); err == nil {
			t.Errorf("허용 목록 %q를 받음", repos)
		}
	}
}
