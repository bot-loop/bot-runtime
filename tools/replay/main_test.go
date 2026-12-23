package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bot-loop/bot-runtime/event"
	"github.com/bot-loop/bot-runtime/gateway"
	"github.com/bot-loop/bot-runtime/gateway/github"
	"github.com/bot-loop/bot-runtime/inbox"
)

const recorded = "testdata/issue-comment.json"

type storeFunc func(event.Received) (inbox.Result, error)

func (f storeFunc) Put(_ context.Context, r event.Received) (inbox.Result, error) { return f(r) }

// gatewayURL은 비밀값이 "secret"인 관문을 띄운다.
func gatewayURL(t *testing.T, store storeFunc) string {
	t.Helper()
	hook, err := github.Webhook([]byte("secret"), []string{"example-org/example-repo"})
	if err != nil {
		t.Fatal(err)
	}
	s, err := gateway.NewServer(store, slog.New(slog.DiscardHandler), hook)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(s.Handler)
	t.Cleanup(server.Close)
	return server.URL + "/webhooks/github"
}

func file(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRun_SendsRecordedDelivery(t *testing.T) {
	var got []event.Received
	url := gatewayURL(t, func(r event.Received) (inbox.Result, error) {
		got = append(got, r)
		return inbox.Stored, nil
	})
	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{"-secret-file", file(t, "secret\n"), "-url", url, recorded}, &stdout, &stderr)
	if want := recorded + ": 202 Accepted stored\n"; code != 0 || stdout.String() != want {
		t.Fatalf("종료 코드 %d, 출력 %q, 오류 %q, 기대 출력 %q", code, &stdout, &stderr, want)
	}
	if len(got) != 1 || got[0].DedupeKey != "72d3162e-cc78-11e3-81ab-4c9367dc0958" ||
		got[0].Type != "issue_comment.created" || !bytes.Contains(got[0].Body, []byte("로그를 봐 주세요.")) {
		t.Errorf("관문이 받은 이벤트 %+v", got)
	}
}

func TestRun_Fails(t *testing.T) {
	url := gatewayURL(t, func(event.Received) (inbox.Result, error) { return "", errors.New("DB 멈춤") })
	good := file(t, "secret")
	for _, c := range []struct {
		name string
		args []string
		code int
		want string
	}{
		{"저장 실패", []string{"-secret-file", good, "-url", url, recorded}, 1, "503"},
		{"다른 비밀값", []string{"-secret-file", file(t, "other"), "-url", url, recorded}, 1, "401"},
		{"기록이 아닌 파일", []string{"-secret-file", good, "-url", url, file(t, "{}")}, 1, "request.headers"},
		{"없는 비밀값 파일", []string{"-secret-file", "testdata/none", "-url", url, recorded}, 1, "testdata/none"},
		{"비밀값 파일 안 줌", []string{recorded}, 2, "사용법"},
		{"보낼 파일 안 줌", []string{"-secret-file", good}, 2, "사용법"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(t.Context(), c.args, &stdout, &stderr)
			if code != c.code || !strings.Contains(stderr.String(), c.want) || stdout.Len() != 0 {
				t.Errorf("종료 코드 %d, 출력 %q, 오류 %q", code, &stdout, &stderr)
			}
		})
	}
}
