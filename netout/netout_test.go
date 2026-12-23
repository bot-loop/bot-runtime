package netout

import (
	"bufio"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// proxy는 CONNECT만 받는 프록시. 어느 호스트를 부르든 backend로 이어 줌.
type proxy struct {
	*httptest.Server
	mu    sync.Mutex
	hosts []string
}

func (p *proxy) seen() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.Join(p.hosts, " ")
}

func newProxy(t *testing.T, backend string) *proxy {
	p := &proxy{}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.hosts = append(p.hosts, r.Method+" "+r.Host)
		p.mu.Unlock()
		up, err := net.Dial("tcp", backend)
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		defer func() { _ = up.Close() }()
		down, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = down.Close() }()
		_, _ = io.WriteString(down, "HTTP/1.1 200 OK\r\n\r\n")
		go func() { _, _ = io.Copy(up, down); _ = up.Close() }()
		_, _ = io.Copy(down, up)
	}))
	t.Cleanup(p.Close)
	return p
}

// newBackend는 HTTP/2를 켠 외부 API 자리. 인증서는 example.com과 *.example.com
func newBackend(t *testing.T, h http.HandlerFunc) *httptest.Server {
	s := httptest.NewUnstartedServer(h)
	s.EnableHTTP2 = true
	s.StartTLS()
	t.Cleanup(s.Close)
	return s
}

func setenv(t *testing.T, allow, httpsProxy, noProxy string) {
	t.Setenv(AllowEnv, allow)
	t.Setenv("HTTPS_PROXY", httpsProxy)
	t.Setenv("NO_PROXY", noProxy)
	t.Setenv("https_proxy", "")
	t.Setenv("no_proxy", "")
}

func newClient(t *testing.T, backend *httptest.Server, endpoints ...string) *http.Client {
	t.Helper()
	c, err := New(endpoints...)
	if err != nil {
		t.Fatal(err)
	}
	base := c.Transport.(*transport).base
	if backend != nil {
		pool := x509.NewCertPool()
		pool.AddCert(backend.Certificate())
		base.TLSClientConfig.RootCAs = pool
	}
	t.Cleanup(base.CloseIdleConnections)
	return c
}

func TestRequestsGoThroughProxy(t *testing.T) {
	b := newBackend(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/move" {
			http.Redirect(w, r, "https://hooks.example.com/moved", http.StatusFound)
			return
		}
		_, _ = fmt.Fprintf(w, "%s %s %s", r.Proto, r.Host, r.URL.Path)
	})
	p := newProxy(t, b.Listener.Addr().String())
	setenv(t, "api.example.com,hooks.example.com", p.URL, ".svc")
	c := newClient(t, b, "https://api.example.com/v1")

	res, err := c.Get("https://api.example.com/move")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(body), "HTTP/2.0 hooks.example.com /moved"; got != want {
		t.Errorf("응답 %q, 기대 %q", got, want)
	}
	if got, want := p.seen(), "CONNECT api.example.com:443 CONNECT hooks.example.com:443"; got != want {
		t.Errorf("프록시가 받은 요청 %q, 기대 %q", got, want)
	}
}

// Slack Socket Mode처럼 서버가 HTTP/2를 켰어도 업그레이드되고 양쪽으로 쓸 수 있어야 함
func TestWebSocketGoesThroughProxy(t *testing.T) {
	b := newBackend(t, func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		line, _ := rw.ReadString(0x0a)
		_, _ = io.WriteString(conn, "echo "+line)
	})
	p := newProxy(t, b.Listener.Addr().String())
	setenv(t, "wss.example.com", p.URL, "")
	c := newClient(t, b, "wss://wss.example.com/link")

	req, err := http.NewRequest(http.MethodGet, "https://wss.example.com/link?ticket=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	rw, ok := res.Body.(io.ReadWriter)
	if res.StatusCode != http.StatusSwitchingProtocols || !ok {
		t.Fatalf("상태 %d, 본문에 쓰기 %t", res.StatusCode, ok)
	}
	if _, err := io.WriteString(rw, "ping\n"); err != nil {
		t.Fatal(err)
	}
	if got, err := bufio.NewReader(rw).ReadString(0x0a); got != "echo ping\n" {
		t.Errorf("받은 글 %q, 오류 %v", got, err)
	}
	if got, want := p.seen(), "CONNECT wss.example.com:443"; got != want {
		t.Errorf("프록시가 받은 요청 %q, 기대 %q", got, want)
	}
}

func TestNoProxyAndUnsetProxyConnectDirectly(t *testing.T) {
	b := newBackend(t, func(http.ResponseWriter, *http.Request) {})
	p := newProxy(t, b.Listener.Addr().String())
	for name, env := range map[string][2]string{
		"NO_PROXY에 있음":    {p.URL, "example.com"},
		"HTTPS_PROXY가 없음": {"", ""},
	} {
		t.Run(name, func(t *testing.T) {
			setenv(t, "api.example.com", env[0], env[1])
			c := newClient(t, b, "https://api.example.com")
			var dialed string
			c.Transport.(*transport).base.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				dialed = addr
				return new(net.Dialer).DialContext(ctx, network, b.Listener.Addr().String())
			}
			res, err := c.Get("https://api.example.com")
			if err != nil {
				t.Fatal(err)
			}
			_ = res.Body.Close()
			if dialed != "api.example.com:443" || p.seen() != "" {
				t.Errorf("연결한 주소 %q, 프록시가 받은 요청 %q", dialed, p.seen())
			}
		})
	}
}

func TestNewRejectsBadSettings(t *testing.T) {
	const allow, proxyURL = "api.example.com,wss.example.com", "http://egress-worker:3128"
	for _, tc := range []struct {
		name, allow, proxy string
		endpoints          []string
		want               string // 비어 있으면 통과
	}{
		{"통과", allow, proxyURL, []string{"https://api.example.com/v1", "wss://wss.example.com", "https://api.example.com:443"}, ""},
		{"목록이 비어 있음", "", proxyURL, []string{"https://api.example.com"}, "호스트 이름이 아님"},
		{"와일드카드", "*.example.com", proxyURL, []string{"https://api.example.com"}, "호스트 이름이 아님"},
		{"포트가 붙은 항목", "api.example.com:443", proxyURL, []string{"https://api.example.com"}, "호스트 이름이 아님"},
		{"IP 주소 항목", "192.0.2.1", proxyURL, []string{"https://192.0.2.1"}, "호스트 이름이 아님"},
		{"항목 사이 공백", "api.example.com, wss.example.com", proxyURL, []string{"https://api.example.com"}, "호스트 이름이 아님"},
		{"주소를 넘기지 않음", allow, proxyURL, nil, "검사할 외부 주소가 없음"},
		{"둘째 주소가 목록 밖", allow, proxyURL, []string{"https://api.example.com", "https://evil.example.net"}, "https://evil.example.net"},
		{"하위 도메인", allow, proxyURL, []string{"https://x.api.example.com"}, "허용 목록에 없는"},
		{"끝에 점", allow, proxyURL, []string{"https://api.example.com."}, "허용 목록에 없는"},
		{"평문", allow, proxyURL, []string{"http://api.example.com"}, "허용 목록에 없는"},
		{"다른 포트", allow, proxyURL, []string{"https://api.example.com:8443"}, "허용 목록에 없는"},
		{"사용자 이름 자리의 허용 호스트", allow, proxyURL, []string{"https://api.example.com@evil.example.net"}, "https://evil.example.net"},
		{"URL이 아님", allow, proxyURL, []string{"https://api.example.com/%zz?token=s3cret"}, "외부 주소 1번"},
		{"스킴이 없는 프록시", allow, "egress-worker:3128", []string{"https://api.example.com"}, "HTTPS_PROXY"},
		{"읽지 못하는 프록시", allow, "http://user:s3cret@egress worker:3128", []string{"https://api.example.com"}, "HTTPS_PROXY"},
		{"TLS 프록시", allow, "https://egress-worker:3128", []string{"https://api.example.com"}, "HTTPS_PROXY"},
		{"호스트가 없는 프록시", allow, "http://:3128", []string{"https://api.example.com"}, "HTTPS_PROXY"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setenv(t, tc.allow, tc.proxy, "")
			c, err := New(tc.endpoints...)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if c != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("클라이언트 %v, 오류 %v, 기대 %q", c, err, tc.want)
			}
			if strings.Contains(err.Error(), "s3cret") {
				t.Errorf("오류에 비밀값이 있음: %v", err)
			}
		})
	}
}

type closeSpy struct {
	io.Reader
	closed bool
}

func (c *closeSpy) Close() error { c.closed = true; return nil }

func TestRequestOutsideAllowlistIsRefused(t *testing.T) {
	b := newBackend(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.Query().Get("to"), http.StatusTemporaryRedirect)
	})
	p := newProxy(t, b.Listener.Addr().String())
	setenv(t, "api.example.com", p.URL, "")

	for _, u := range []string{"https://other.example.com/", "http://api.example.com/", "https://api.example.com:8443/", "https://127.0.0.1/"} {
		t.Run("요청 "+u, func(t *testing.T) {
			body := &closeSpy{Reader: strings.NewReader("x")}
			res, err := newClient(t, b, "https://api.example.com").Post(u, "text/plain", body)
			if err == nil {
				_ = res.Body.Close()
			}
			if !errors.Is(err, ErrNotAllowed) || !body.closed || p.seen() != "" {
				t.Errorf("오류 %v, 본문 닫힘 %t, 프록시가 받은 요청 %q", err, body.closed, p.seen())
			}
		})
	}
	for _, target := range []string{"https://other.example.com/", "http://api.example.com/", "https://api.example.com:8443/"} {
		t.Run("리디렉션 "+target, func(t *testing.T) {
			before := p.seen()
			res, err := newClient(t, b, "https://api.example.com").Post("https://api.example.com/?to="+url.QueryEscape(target), "text/plain", strings.NewReader("x"))
			if err == nil {
				_ = res.Body.Close()
			}
			if !errors.Is(err, ErrNotAllowed) || !strings.Contains(err.Error(), strings.TrimSuffix(target, "/")) {
				t.Errorf("오류 %v", err)
			}
			if got := strings.TrimSpace(strings.TrimPrefix(p.seen(), before)); got != "CONNECT api.example.com:443" {
				t.Errorf("프록시가 받은 요청 %q", got)
			}
		})
	}
}

// failures는 테스트 동안의 netout.proxy.failures를 "호스트 이유=수"로 읽는 함수를 돌려줌.
func failures(t *testing.T) func() string {
	reader := sdkmetric.NewManualReader()
	old := otel.GetMeterProvider()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	t.Cleanup(func() { otel.SetMeterProvider(old) })
	return func() string {
		var rm metricdata.ResourceMetrics
		if err := reader.Collect(context.Background(), &rm); err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				for _, d := range m.Data.(metricdata.Sum[int64]).DataPoints {
					host, _ := d.Attributes.Value("server.address")
					reason, _ := d.Attributes.Value("error.type")
					out = append(out, fmt.Sprintf("%s %s %s=%d", m.Name, host.AsString(), reason.AsString(), d.Value))
				}
			}
		}
		return strings.Join(out, ",")
	}
}

// listen은 받은 연결마다 h를 부르는 주소를 돌려줌.
func listen(t *testing.T, h func(net.Conn)) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			wg.Go(func() { defer func() { _ = c.Close() }(); h(c) })
		}
	})
	t.Cleanup(func() { _ = l.Close(); wg.Wait() })
	return l.Addr().String()
}

func answer(status string) func(net.Conn) {
	return func(c net.Conn) {
		if _, err := http.ReadRequest(bufio.NewReader(c)); err == nil {
			_, _ = io.WriteString(c, "HTTP/1.1 "+status+"\r\nContent-Length: 0\r\n\r\n")
		}
	}
}

func TestProxyFailureIsClassifiedAndCounted(t *testing.T) {
	closed := listen(t, func(net.Conn) {})
	refused := func() string {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = l.Close() }()
		return l.Addr().String()
	}()
	for _, tc := range []struct {
		name, proxy string
		timeout     time.Duration
		status      int
		retryable   bool
		reason      string
	}{
		{"연결 거부", refused, time.Minute, 0, true, "connect"},
		{"CONNECT 도중 끊김", closed, time.Minute, 0, true, "connect"},
		{"답하지 않고 기한이 지남", listen(t, func(c net.Conn) { _, _ = io.Copy(io.Discard, c) }), 200 * time.Millisecond, 0, true, "connect"},
		{"503", listen(t, answer("503 Service Unavailable")), time.Minute, 503, true, "503"},
		{"프록시 허용 목록 밖 404", listen(t, answer("404 Not Found")), time.Minute, 404, false, "404"},
		{"407", listen(t, answer("407 Proxy Authentication Required")), time.Minute, 407, false, "407"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			count := failures(t)
			setenv(t, "api.example.com", "http://"+tc.proxy, "")
			c := newClient(t, nil, "https://api.example.com")
			ctx, cancel := context.WithTimeout(context.Background(), tc.timeout)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.example.com/", strings.NewReader("x"))
			if err != nil {
				t.Fatal(err)
			}
			res, err := c.Do(req)
			if err == nil {
				_ = res.Body.Close()
			}
			var pe *ProxyError
			if !errors.As(err, &pe) {
				t.Fatalf("ProxyError가 아님: %v", err)
			}
			if pe.StatusCode != tc.status || pe.Retryable() != tc.retryable {
				t.Errorf("상태 %d, 재시도 %t (%v)", pe.StatusCode, pe.Retryable(), err)
			}
			if got, want := count(), "netout.proxy.failures api.example.com "+tc.reason+"=1"; got != want {
				t.Errorf("지표 %q, 기대 %q", got, want)
			}
		})
	}
}

// 프록시를 지난 뒤의 실패, 프록시를 쓰지 않는 실패, 부른 쪽의 취소는 프록시 실패로 세지 않음
func TestOtherFailuresAreNotProxyErrors(t *testing.T) {
	b := newBackend(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/drop" {
			panic(http.ErrAbortHandler)
		}
	})
	p := newProxy(t, b.Listener.Addr().String())
	silent := make(chan struct{})
	hang := listen(t, func(c net.Conn) { silent <- struct{}{}; _, _ = io.Copy(io.Discard, c) })

	for _, tc := range []struct {
		name, proxy string
		trust       *httptest.Server
		reuse       bool
	}{
		{"인증서 불일치", p.URL, nil, false},
		{"새 연결에서 응답 도중 끊김", p.URL, b, false},
		{"쓰던 연결에서 응답 도중 끊김", p.URL, b, true},
		{"프록시 없이 연결 실패", "", b, false},
		{"부른 쪽이 취소", "http://" + hang, b, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			count := failures(t)
			setenv(t, "api.example.com", tc.proxy, "")
			c := newClient(t, tc.trust, "https://api.example.com")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch {
			case tc.proxy == "":
				c.Transport.(*transport).base.DialContext = func(context.Context, string, string) (net.Conn, error) {
					return nil, errors.New("연결 거부")
				}
			case tc.proxy != p.URL:
				go func() { <-silent; cancel() }()
			}
			if tc.reuse {
				res, err := c.Get("https://api.example.com/ok")
				if err != nil {
					t.Fatal(err)
				}
				_ = res.Body.Close()
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.example.com/drop", strings.NewReader("x"))
			if err != nil {
				t.Fatal(err)
			}
			res, err := c.Do(req)
			if err == nil {
				_ = res.Body.Close()
				t.Fatal("오류가 없음")
			}
			var pe *ProxyError
			if errors.As(err, &pe) || count() != "" {
				t.Errorf("프록시 실패로 분류함: %v, 지표 %q", err, count())
			}
		})
	}
}
