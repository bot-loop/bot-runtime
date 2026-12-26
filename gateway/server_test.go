package gateway

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/bot-loop/bot-runtime/event"
	"github.com/bot-loop/bot-runtime/inbox"
)

const secret = "It's a Secret to Everybody"

type storeFunc func(context.Context, event.Received) (inbox.Result, error)

func (f storeFunc) Put(ctx context.Context, r event.Received) (inbox.Result, error) { return f(ctx, r) }

func handler(t *testing.T, store Store, receive func(http.Header, []byte) (event.Received, string, error)) http.Handler {
	t.Helper()
	server, err := NewServer(store, slog.New(slog.DiscardHandler), Webhook{
		Source: "test", SignatureHeader: "X-Signature", Secret: []byte(secret), Receive: receive,
	})
	if err != nil {
		t.Fatal(err)
	}
	return server.Handler
}

func post(body, signature string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/webhooks/test", strings.NewReader(body))
	if signature != "" {
		r.Header.Set("X-Signature", signature)
	}
	return r
}

func passBody(_ http.Header, body []byte) (event.Received, string, error) {
	return event.Received{Body: body}, "", nil
}

func neverPut(t *testing.T) Store {
	return storeFunc(func(context.Context, event.Received) (inbox.Result, error) {
		t.Error("저장하면 안 되는 요청을 저장함")
		return inbox.Stored, nil
	})
}

// early는 저장이 끝나기 전에 나간 응답을 잡는다.
type early struct {
	*httptest.ResponseRecorder
	t      *testing.T
	stored *bool
}

func (w early) WriteHeader(code int) {
	if !*w.stored {
		w.t.Errorf("저장이 끝나기 전에 %d로 답함", code)
	}
	w.ResponseRecorder.WriteHeader(code)
}

func (w early) Write(b []byte) (int, error) {
	if !*w.stored {
		w.t.Error("저장이 끝나기 전에 본문을 씀")
	}
	return w.ResponseRecorder.Write(b)
}

func TestServer_AnswersAfterPut(t *testing.T) {
	for _, c := range []struct {
		name   string
		result inbox.Result
		err    error
		status int
		reply  string
	}{
		{"저장", inbox.Stored, nil, 202, "stored\n"},
		{"중복", inbox.Duplicate, nil, 202, "duplicate\n"},
		{"본문 거절", inbox.RejectedBody, nil, 202, "rejected_body\n"},
		{"저장 실패", "", errors.New("DB 연결 실패"), 503, "저장하지 못함\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			done := false
			w := early{httptest.NewRecorder(), t, &done}
			h := handler(t, storeFunc(func(_ context.Context, r event.Received) (inbox.Result, error) {
				if string(r.Body) != "{}" {
					t.Errorf("저장한 본문 %q", r.Body)
				}
				done = true
				return c.result, c.err
			}), passBody)
			h.ServeHTTP(w, post("{}", Sign([]byte(secret), []byte("{}"))))
			if !done || w.Code != c.status || w.Body.String() != c.reply {
				t.Errorf("저장 호출 %v, 응답 %d %q, 기대값 %d %q", done, w.Code, w.Body, c.status, c.reply)
			}
		})
	}
}

// GitHub과 경계 프록시가 끊는 10초 전에, 본문을 늦게 받은 요청도 실패로 답해야 한다.
func TestServer_PutTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := handler(t, storeFunc(func(ctx context.Context, _ event.Received) (inbox.Result, error) {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(time.Hour):
				return inbox.Stored, nil
			}
		}), passBody)
		start := time.Now()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, post("{}", Sign([]byte(secret), []byte("{}"))))
		if took := time.Since(start); w.Code != 503 || took+readTimeout >= 10*time.Second {
			t.Errorf("응답 %d, %v 걸림. 기대값은 본문 읽기와 합쳐 10초 안에 503", w.Code, took)
		}
	})
}

// connListener는 정해 둔 연결 하나만 받게 한다.
type connListener struct {
	conns chan net.Conn
	done  chan struct{}
}

func (l connListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l connListener) Close() error { close(l.done); return nil }
func (connListener) Addr() net.Addr { return &net.TCPAddr{} }

// connect는 관문에 이은 연결을 돌려준다. synctest 안에서 부른다.
func connect(t *testing.T) (net.Conn, *bufio.Reader) {
	t.Helper()
	server, err := NewServer(storeFunc(func(context.Context, event.Received) (inbox.Result, error) {
		return inbox.Stored, nil
	}), slog.New(slog.DiscardHandler), Webhook{Source: "test", SignatureHeader: "X-Signature", Secret: []byte(secret), Receive: passBody})
	if err != nil {
		t.Fatal(err)
	}
	client, conn := net.Pipe()
	l := connListener{make(chan net.Conn, 1), make(chan struct{})}
	l.conns <- conn
	served := make(chan error, 1)
	go func() { served <- server.Serve(l) }()
	t.Cleanup(func() {
		_ = client.Close()
		if err := server.Shutdown(context.Background()); err != nil { // 연결을 닫는 고루틴까지 기다린다
			t.Error(err)
		}
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("서버 종료 오류 %v", err)
		}
	})
	return client, bufio.NewReader(client)
}

// 본문을 보내다 멈춘 연결도 GitHub과 경계 프록시가 끊는 10초 전에 답을 받는다.
func TestServer_ReadTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, reader := connect(t)
		if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(conn, "POST /webhooks/test HTTP/1.1\r\nHost: gateway\r\nContent-Length: 2\r\n\r\n{"); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(reader, nil)
		if err != nil {
			t.Fatalf("10초 안에 답하지 않음: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("응답 %d, 기대값 400", resp.StatusCode)
		}
	})
}

// 경계 프록시가 쉬는 연결을 닫는 1시간까지 관문이 먼저 닫지 않는다. 먼저 닫으면 그 순간 보낸 웹훅을 잃는다.
func TestServer_KeepsIdleConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, reader := connect(t)
		for i := range 2 {
			if i > 0 {
				time.Sleep(time.Hour)
			}
			r := post("{}", Sign([]byte(secret), []byte("{}")))
			if err := r.Write(conn); err != nil {
				t.Fatalf("%d번째 요청을 보내지 못함: %v", i+1, err)
			}
			resp, err := http.ReadResponse(reader, r)
			if err != nil {
				t.Fatalf("%d번째 요청의 답이 없음: %v", i+1, err)
			}
			if _, err := io.Copy(io.Discard, resp.Body); err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusAccepted {
				t.Errorf("%d번째 요청의 응답 %d, 기대값 202", i+1, resp.StatusCode)
			}
		}
	})
}

func TestServer_RejectsBadSignature(t *testing.T) {
	const body = `{"a":1}`
	good := Sign([]byte(secret), []byte(body))
	for name, signature := range map[string]string{
		"없음":      "",
		"접두어만":    "sha256=",
		"접두어 없음":  strings.TrimPrefix(good, "sha256="),
		"다른 알고리즘": strings.Replace(good, "sha256=", "sha1=", 1),
		"다른 비밀값":  Sign([]byte("other"), []byte(body)),
		"다른 본문":   Sign([]byte(secret), []byte(`{"a":2}`)),
		"잘림":      good[:len(good)-1],
		"덧붙임":     good + "0",
	} {
		t.Run(name, func(t *testing.T) {
			h := handler(t, neverPut(t), func(http.Header, []byte) (event.Received, string, error) {
				t.Error("서명을 확인하기 전에 본문을 해석함")
				return event.Received{}, "", nil
			})
			w := httptest.NewRecorder()
			h.ServeHTTP(w, post(body, signature))
			if w.Code != 401 {
				t.Errorf("응답 %d, 기대값 401", w.Code)
			}
		})
	}
}

// GitHub 문서의 검증용 값이다.
// https://docs.github.com/en/webhooks/using-webhooks/validating-webhook-deliveries#testing-the-webhook-payload-validation
func TestSign_GitHubExample(t *testing.T) {
	const want = "sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17"
	if got := Sign([]byte(secret), []byte("Hello, World!")); got != want {
		t.Errorf("서명 %s, 기대값 %s", got, want)
	}
}

// 비교에 걸린 시간은 테스트로 안정되게 잴 수 없어 signed가 hmac.Equal의 결과만 돌려주는지 소스로 확인한다.
func TestSigned_ConstantTime(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "server.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "signed" {
			continue
		}
		if len(fn.Body.List) == 1 {
			if ret, ok := fn.Body.List[0].(*ast.ReturnStmt); ok {
				if call, ok := ret.Results[0].(*ast.CallExpr); ok {
					if f, ok := call.Fun.(*ast.SelectorExpr); ok && f.Sel.Name == "Equal" {
						if pkg, ok := f.X.(*ast.Ident); ok && pkg.Name == "hmac" {
							return
						}
					}
				}
			}
		}
		t.Fatal("signed가 return hmac.Equal(...) 한 문장이 아님")
	}
	t.Fatal("signed 함수가 없음")
}

func TestServer_BodyLimit(t *testing.T) {
	limit := bytes.Repeat([]byte(" "), inbox.MaxBodyBytes)
	calls := 0
	h := handler(t, storeFunc(func(context.Context, event.Received) (inbox.Result, error) {
		calls++
		return inbox.Stored, nil
	}), passBody)
	for _, c := range []struct {
		body   []byte
		status int
	}{{limit, 202}, {append(limit, ' '), 413}} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, post(string(c.body), Sign([]byte(secret), c.body)))
		if w.Code != c.status {
			t.Errorf("%d바이트의 응답 %d, 기대값 %d", len(c.body), w.Code, c.status)
		}
	}
	if calls != 1 {
		t.Errorf("저장 %d번, 기대값 1번", calls)
	}
}

// 출처가 응답 코드로 성공과 재시도를 가르면 바꾸고, 바꾸지 않으면 202와 400이다.
func TestServer_StatusOverride(t *testing.T) {
	for _, c := range []struct{ accepted, incomplete, wantAccepted, wantIncomplete int }{
		{0, 0, 202, 400}, {200, 408, 200, 408},
	} {
		stored := 0
		server, err := NewServer(storeFunc(func(context.Context, event.Received) (inbox.Result, error) {
			stored++
			return inbox.Stored, nil
		}), slog.New(slog.DiscardHandler), Webhook{
			Source: "test", SignatureHeader: "X-Signature", Secret: []byte(secret), Receive: passBody,
			AcceptedStatus: c.accepted, IncompleteStatus: c.incomplete,
		})
		if err != nil {
			t.Fatal(err)
		}
		complete := post("{}", Sign([]byte(secret), []byte("{}")))
		cut := post("", Sign([]byte(secret), []byte("{}")))
		cut.Body = io.NopCloser(io.MultiReader(strings.NewReader("{}"), iotest.ErrReader(io.ErrUnexpectedEOF)))
		for _, r := range []struct {
			request *http.Request
			want    int
		}{{complete, c.wantAccepted}, {cut, c.wantIncomplete}} {
			w := httptest.NewRecorder()
			server.Handler.ServeHTTP(w, r.request)
			if w.Code != r.want {
				t.Errorf("응답 %d %q, 기대값 %d", w.Code, w.Body, r.want)
			}
		}
		if stored != 1 {
			t.Errorf("저장 %d번, 기대값 1번", stored)
		}
	}
}

func TestServer_ReceiveDecides(t *testing.T) {
	for _, c := range []struct {
		name, reply string
		err         error
		status      int
		want        string
	}{
		{"저장하지 않고 답함", "pong", nil, 202, "pong\n"},
		{"읽지 못한 본문", "", errors.New("본문 오류"), 400, "본문 오류\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := handler(t, neverPut(t), func(http.Header, []byte) (event.Received, string, error) {
				return event.Received{}, c.reply, c.err
			})
			w := httptest.NewRecorder()
			h.ServeHTTP(w, post("{}", Sign([]byte(secret), []byte("{}"))))
			if w.Code != c.status || w.Body.String() != c.want {
				t.Errorf("응답 %d %q, 기대값 %d %q", w.Code, w.Body, c.status, c.want)
			}
		})
	}
}

func TestServer_Routes(t *testing.T) {
	h := handler(t, neverPut(t), passBody)
	for _, c := range []struct {
		method, path string
		status       int
	}{{"GET", "/webhooks/test", 405}, {"POST", "/webhooks/other", 404}, {"POST", "/", 404}} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(c.method, c.path, nil))
		if w.Code != c.status {
			t.Errorf("%s %s 응답 %d, 기대값 %d", c.method, c.path, w.Code, c.status)
		}
	}
}

func TestNewServer_RejectsEmptySecret(t *testing.T) {
	if _, err := NewServer(neverPut(t), slog.New(slog.DiscardHandler), Webhook{Source: "test"}); err == nil {
		t.Error("빈 비밀값을 받음")
	}
}
