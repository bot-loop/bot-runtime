package guardproxy

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// serve는 replies를 차례로 돌려주는 프록시를 열고 주소와 받은 요청 줄을 돌려준다. 마지막 응답은 되풀이한다.
func serve(t *testing.T, network string, replies ...string) (address string, got *[]string) {
	t.Helper()
	retryWait = time.Millisecond
	t.Cleanup(func() { retryWait = time.Second })
	got = new([]string)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		*got = append(*got, fmt.Sprintf("%s %s %s %d %s", r.Method, r.URL, r.Header.Get("Content-Type"), r.ContentLength, body))
		status, text, _ := strings.Cut(replies[min(len(*got), len(replies))-1], " ")
		code := 0
		_, _ = fmt.Sscan(status, &code)
		w.WriteHeader(code)
		_, _ = io.WriteString(w, text)
	}))
	if network == "unix" {
		dir, err := os.MkdirTemp("", "p") // t.TempDir은 소켓 경로의 길이 상한을 넘을 수 있다
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		address = filepath.Join(dir, "s")
		listener, err := net.Listen("unix", address)
		if err != nil {
			t.Fatal(err)
		}
		_ = server.Listener.Close()
		server.Listener = listener
	} else {
		address = server.Listener.Addr().String()
	}
	server.Start()
	t.Cleanup(server.Close)
	return address, got
}

func connect(t *testing.T, address string) *Client {
	t.Helper()
	c, err := New(address)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

const tools = `200 {"ok":true,"tools":[
{"name":"read_file","description":"파일","input_schema":{"type":"object"}},
{"name":"read_issue","description":"이슈","input_schema":{"type":"object","additionalProperties":false}}]}`

func TestCall_OverBothTransports(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1") // 따르면 연결하지 못한다
	for _, network := range []string{"unix", "tcp"} {
		address, got := serve(t, network, `200 {"ok":true,"body":"제목"}`)
		text, failed, err := connect(t, address).Call(t.Context(), "read_issue", jsontext.Value(`{"number":7}`))
		if err != nil || failed || text != "제목" {
			t.Errorf("%s: %q %t %v", network, text, failed, err)
		}
		if want := `POST /v1/call application/json 41 {"tool":"read_issue","args":{"number":7}}`; len(*got) != 1 || (*got)[0] != want {
			t.Errorf("%s: 요청 %q, 기대값 %q", network, *got, want)
		}
	}
}

func TestTools_OnlyNamed(t *testing.T) {
	address, _ := serve(t, "tcp", tools)
	c := connect(t, address)
	list, err := c.Tools(t.Context(), []string{"read_issue"})
	if err != nil || len(list) != 1 || list[0].Description != "이슈" || string(list[0].InputSchema) != `{"type":"object","additionalProperties":false}` {
		t.Errorf("%+v, %v", list, err)
	}
	if _, err := c.Tools(t.Context(), []string{"read_issue", "read_wiki"}); err == nil || !strings.Contains(err.Error(), "read_wiki") {
		t.Errorf("설정에 없는 도구: 오류 %v", err)
	}
}

func TestCall_Replies(t *testing.T) {
	const busy = `503 {"ok":false,"error":{"code":"busy"}}`
	for name, c := range map[string]struct {
		replies []string
		args    string
		text    string
		failed  bool
		err     string
		calls   int
	}{
		"잘린 본문":     {[]string{`200 {"ok":true,"body":"앞","truncated":{"total_bytes":900}}`}, `{}`, "앞\n(전체 900바이트 가운데 앞부분)", false, "", 1},
		"상류 상태":     {[]string{`502 {"ok":false,"error":{"code":"upstream_status","status":404}}`}, `{}`, "upstream_status 404", true, "", 1},
		"인자 거부":     {[]string{`403 {"ok":false,"error":{"code":"bad_args"}}`}, `{}`, "bad_args", true, "", 1},
		"JSON 아님":   {[]string{busy}, `{`, "인자가 JSON이 아님", true, "", 0},
		"겹친 키":      {[]string{busy}, `{"a":1,"a":2}`, "인자가 JSON이 아님", true, "", 0},
		"큰 요청":      {[]string{busy}, `{"a":"` + strings.Repeat("x", maxRequest) + `"}`, "request_too_large", true, "", 0},
		"바쁘다가 풀림":   {[]string{busy, busy, `200 {"ok":true,"body":"답"}`}, `{}`, "답", false, "", 3},
		"한도가 풀림":    {[]string{`429 {"ok":false,"error":{"code":"rate_limited","retry_after_seconds":0}}`, `200 {"ok":true,"body":"답"}`}, `{}`, "답", false, "", 2},
		"계속 바쁨":     {[]string{busy}, `{}`, "busy", true, "", attempts},
		"모르는 도구":    {[]string{`403 {"ok":false,"error":{"code":"unknown_tool"}}`}, `{}`, "", false, "unknown_tool", 1},
		"토큰 없음":     {[]string{`503 {"ok":false,"error":{"code":"token_unavailable"}}`}, `{}`, "", false, "token_unavailable", 1},
		"다른 서버의 응답": {[]string{`200 비밀 본문`}, `{}`, "", false, "읽을 수 없는 응답", attempts},
		"상태와 어긋남":   {[]string{`500 {"ok":true,"body":"답"}`}, `{}`, "", false, "읽을 수 없는 응답", attempts},
	} {
		t.Run(name, func(t *testing.T) {
			address, got := serve(t, "tcp", c.replies...)
			text, failed, err := connect(t, address).Call(t.Context(), "read_issue", jsontext.Value(c.args))
			if text != c.text || failed != c.failed || (err == nil) != (c.err == "") || (err != nil && !strings.Contains(err.Error(), c.err)) {
				t.Errorf("%q %t %v", text, failed, err)
			}
			if err != nil && strings.Contains(err.Error(), "비밀 본문") {
				t.Errorf("오류에 응답이 들어감: %v", err)
			}
			if len(*got) != c.calls {
				t.Errorf("요청 %d번, 기대값 %d", len(*got), c.calls)
			}
		})
	}
}

func TestCall_StopsWaitingWithContext(t *testing.T) {
	address, _ := serve(t, "tcp", `429 {"ok":false,"error":{"code":"rate_limited","retry_after_seconds":3600}}`)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, _, err := connect(t, address).Call(ctx, "read_issue", jsontext.Value(`{}`)); !errors.Is(err, ctx.Err()) || err == nil {
		t.Errorf("오류 %v", err)
	}
}

// 프록시는 토큰 없이 부를 수 있어 다른 호스트의 주소를 받지 않는다.
func TestNew_Address(t *testing.T) {
	for _, address := range []string{"", "proxy.sock", "localhost:80", "0.0.0.0:80", "10.0.0.1:80", "127.0.0.1", "127.0.0.1:", "http://127.0.0.1:80"} {
		if _, err := New(address); err == nil {
			t.Errorf("%q를 받음", address)
		}
	}
}
