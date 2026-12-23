// Package slacktest는 테스트용 Socket Mode 서버다. 네트워크 대신 net.Pipe를 써서 synctest 안에서도 돈다.
package slacktest

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// 서버가 받는 앱 수준 토큰과 WebSocket 주소에 넣는 ticket. 둘 다 로그에 나오면 안 된다.
const (
	Token  = "xapp-1-A0EXAMPLE-1-secrettoken"
	Ticket = "secretticket"
)

// Slack은 가짜 Slack이다.
type Slack struct {
	Client  *http.Client // 모든 주소를 이 서버로 보낸다
	Handler http.Handler // 네트워크를 거치는 테스트가 직접 띄울 때 쓴다
	Conns   chan *Conn   // hello까지 보낸 연결

	mu     sync.Mutex
	open   []http.HandlerFunc
	hello  []string
	opened []time.Time
}

// New는 서버를 띄운다. 테스트가 끝나면 남은 연결을 끊는다.
func New(t testing.TB) *Slack {
	t.Helper()
	s := &Slack{Conns: make(chan *Conn, 64)}
	mux := http.NewServeMux()
	mux.HandleFunc("POST slack.com/api/apps.connections.open", s.connectionsOpen)
	mux.HandleFunc("GET wss-primary.slack.com/link/", s.link)
	s.Handler = mux
	listener := &pipes{conns: make(chan net.Conn), closed: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	server := &http.Server{Handler: mux, BaseContext: func(net.Listener) context.Context { return ctx }}
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = server.Serve(listener)
	}()
	transport := &http.Transport{DialTLSContext: listener.dial}
	s.Client = &http.Client{Transport: transport}
	t.Cleanup(func() {
		cancel()
		transport.CloseIdleConnections()
		_ = server.Close()
		<-served
	})
	return s
}

// Opened는 apps.connections.open을 받은 시각이다.
func (s *Slack) Opened() []time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Time(nil), s.opened...)
}

// FailOpen은 다음 apps.connections.open 요청들에 차례로 이 응답을 준다.
func (s *Slack) FailOpen(replies ...http.HandlerFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.open = append(s.open, replies...)
}

// FirstMessage는 다음 연결들에 hello 대신 차례로 이 글을 보낸다. 빈 글이면 WebSocket을 403으로 거절한다.
func (s *Slack) FirstMessage(messages ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hello = append(s.hello, messages...)
}

func (s *Slack) connectionsOpen(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.opened = append(s.opened, time.Now())
	var reply http.HandlerFunc
	if len(s.open) > 0 {
		reply, s.open = s.open[0], s.open[1:]
	}
	s.mu.Unlock()
	switch {
	case reply != nil:
		reply(w, r)
	case r.Header.Get("Authorization") != "Bearer "+Token:
		_, _ = fmt.Fprint(w, `{"ok":false,"error":"invalid_auth"}`)
	default:
		_, _ = fmt.Fprintf(w, `{"ok":true,"url":"wss://wss-primary.slack.com/link/?ticket=%s"}`, Ticket)
	}
}

func (s *Slack) link(w http.ResponseWriter, r *http.Request) {
	first, fake := `{"type":"hello","num_connections":1,"connection_info":{"app_id":"A0EXAMPLE"}}`, false
	s.mu.Lock()
	if len(s.hello) > 0 {
		first, s.hello, fake = s.hello[0], s.hello[1:], true
	}
	s.mu.Unlock()
	if r.URL.Query().Get("ticket") != Ticket || first == "" {
		http.Error(w, "ticket", http.StatusForbidden)
		return
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer ws.CloseNow() //nolint:errcheck // 이미 닫힌 연결이면 오류
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	if ws.Write(ctx, websocket.MessageText, []byte(first)) != nil {
		return
	}
	c := &Conn{ctx: ctx, ws: ws, acks: make(chan string, 256), hang: make(chan struct{}), Done: make(chan struct{})}
	defer close(c.Done)
	if !fake {
		s.Conns <- c
	}
	c.read()
}

// Conn은 서버 쪽 연결 하나다.
type Conn struct {
	Done chan struct{} // 연결이 끝나면 닫힌다

	ctx  context.Context
	ws   *websocket.Conn
	acks chan string
	hang chan struct{}
}

func (c *Conn) read() {
	for {
		var ack struct {
			ID string `json:"envelope_id"`
		}
		if wsjson.Read(c.ctx, c.ws, &ack) != nil {
			return
		}
		select {
		case <-c.hang:
			<-c.ctx.Done()
			return
		default:
		}
		c.acks <- ack.ID
	}
}

// Send는 글 하나를 보낸다.
func (c *Conn) Send(t testing.TB, message string) {
	t.Helper()
	if err := c.ws.Write(c.ctx, websocket.MessageText, []byte(message)); err != nil {
		t.Errorf("가짜 Slack이 보내지 못함: %v", err)
	}
}

// SendEvent는 body를 events_api envelope에 넣어 보낸다.
func (c *Conn) SendEvent(t testing.TB, envelopeID, body string) {
	t.Helper()
	id, err := json.Marshal(envelopeID)
	if err != nil {
		t.Fatal(err)
	}
	c.Send(t, fmt.Sprintf(`{"type":"events_api","envelope_id":%s,"accepts_response_payload":false,"payload":%s}`, id, body))
}

// Ack는 wait 안에 받은 다음 ack의 envelope_id다. 없으면 빈 문자열이다.
func (c *Conn) Ack(wait time.Duration) string {
	select {
	case id := <-c.acks:
		return id
	case <-time.After(wait):
		return ""
	}
}

// Hang은 다음 ack를 받은 뒤부터 아무것도 읽지 않아 ping에도 답하지 않게 한다.
func (c *Conn) Hang() { close(c.hang) }

// Drop은 닫는 절차 없이 연결을 끊는다.
func (c *Conn) Drop() { _ = c.ws.CloseNow() }

// pipes는 net.Pipe로 잇는 listener다.
type pipes struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (p *pipes) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case p.conns <- server:
		return client, nil
	case <-p.closed:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *pipes) Accept() (net.Conn, error) {
	select {
	case c := <-p.conns:
		return c, nil
	case <-p.closed:
		return nil, net.ErrClosed
	}
}

func (p *pipes) Close() error {
	p.once.Do(func() { close(p.closed) })
	return nil
}

func (p *pipes) Addr() net.Addr { return &net.UnixAddr{Name: "slacktest", Net: "pipe"} }
