// Package netout은 외부 API(모델, Slack, GitHub)를 부르는 HTTP 클라이언트를 만듦.
// 강제는 bot-deploy의 NetworkPolicy와 egress 프록시가 함. 여기 검사는 잘못된 설정을 기동할 때 드러내는 보조 수단.
// 계약: docs/design/tasks/rt-egress.md
package netout

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"golang.org/x/net/http/httpproxy"
)

// AllowEnv는 이 프로세스가 부를 수 있는 외부 호스트. 쉼표로 구분하고 bot-deploy egress 프록시의 EGRESS_ALLOW와 같은 값을 받음.
const AllowEnv = "EGRESS_ALLOW"

// ErrNotAllowed는 허용 목록 밖으로 가는 요청. 다시 시도해도 결과가 같음.
var ErrNotAllowed = errors.New("허용 목록에 없는 외부 주소")

// ProxyError는 아웃바운드 프록시를 거쳐 연결을 여는 단계의 실패. 요청을 보내기 전이라 POST도 다시 보낼 수 있음.
type ProxyError struct {
	StatusCode int // 프록시가 CONNECT에 답한 상태. 답을 받지 못했으면 0
	Err        error
}

func (e *ProxyError) Error() string {
	return "아웃바운드 프록시 연결 실패: " + e.Err.Error()
}
func (e *ProxyError) Unwrap() error { return e.Err }

// Retryable은 다시 시도할 실패인지 답함. 4xx는 프록시의 거부라 설정을 고쳐야 함.
func (e *ProxyError) Retryable() bool { return e.StatusCode == 0 || e.StatusCode >= 500 }

// 와일드카드, 포트, IP 주소는 받지 않음. bot-deploy egress 프록시와 같은 규칙
var hostRE = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z]([a-z0-9-]*[a-z0-9])?$`)

// New는 AllowEnv, HTTPS_PROXY, NO_PROXY를 읽어 클라이언트를 만듦. 프로세스가 기동할 때 한 번 부르고 오류면 끝냄.
// endpoints는 설정에 있는 외부 주소 전부. 목록 밖 주소가 하나라도 있으면 오류.
// 스트림과 WebSocket을 끊지 않도록 Timeout을 두지 않음. 요청의 기한은 context로 정함.
func New(endpoints ...string) (*http.Client, error) {
	t := &transport{allow: map[string]bool{}}
	for _, h := range strings.Split(os.Getenv(AllowEnv), ",") {
		if !hostRE.MatchString(h) {
			return nil, fmt.Errorf("%s: 호스트 이름이 아님: %q", AllowEnv, h)
		}
		t.allow[h] = true
	}
	if len(endpoints) == 0 {
		return nil, errors.New("검사할 외부 주소가 없음")
	}
	for i, e := range endpoints {
		u, err := url.Parse(e)
		if err != nil { // 주소에 비밀값이 있을 수 있어 원문이 든 err를 붙이지 않음
			return nil, fmt.Errorf("외부 주소 %d번이 URL이 아님", i+1)
		}
		if err := t.check(u); err != nil {
			return nil, err
		}
	}

	env := httpproxy.FromEnvironment()
	if env.HTTPSProxy != "" { // ProxyFunc는 읽지 못한 값을 무시하고 직접 연결함
		if u, err := url.Parse(env.HTTPSProxy); err != nil || u.Scheme != "http" || u.Hostname() == "" {
			return nil, errors.New("HTTPS_PROXY가 http://<호스트>:<포트> 형식이 아님")
		}
	}
	t.proxy = env.ProxyFunc()

	var err error
	t.failures, err = otel.Meter("github.com/bot-loop/bot-runtime/netout").Int64Counter("netout.proxy.failures",
		metric.WithUnit("{failure}"), metric.WithDescription("아웃바운드 프록시를 거친 연결의 실패 수"))
	if err != nil {
		return nil, err
	}

	t.base = http.DefaultTransport.(*http.Transport).Clone()
	t.base.Proxy = func(r *http.Request) (*url.URL, error) { return t.proxy(r.URL) }
	t.base.OnProxyConnectResponse = func(_ context.Context, _ *url.URL, _ *http.Request, res *http.Response) error {
		if res.StatusCode != http.StatusOK {
			return connectStatus(res.StatusCode)
		}
		return nil
	}
	return &http.Client{Transport: t}, nil
}

type connectStatus int

func (s connectStatus) Error() string { return "CONNECT 응답 " + strconv.Itoa(int(s)) }

type transport struct {
	allow    map[string]bool
	proxy    func(*url.URL) (*url.URL, error)
	base     *http.Transport
	failures metric.Int64Counter
}

func (t *transport) check(u *url.URL) error {
	if (u.Scheme == "https" || u.Scheme == "wss") && (u.Port() == "" || u.Port() == "443") && t.allow[u.Hostname()] {
		return nil
	}
	return fmt.Errorf("%w: %s://%s", ErrNotAllowed, u.Scheme, u.Host)
}

// RoundTrip은 리디렉션을 따라갈 때도 홉마다 불림.
func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.check(req.URL); err != nil {
		if req.Body != nil {
			_ = req.Body.Close() // RoundTripper는 오류일 때도 본문을 닫아야 함
		}
		return nil, err
	}
	// 연결을 찾기 시작한 뒤 TLS를 시작하거나 연결을 받기 전까지가 프록시 구간
	var connecting atomic.Bool
	ctx := req.Context()
	res, err := t.base.RoundTrip(req.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GetConn:           func(string) { connecting.Store(true) },
		TLSHandshakeStart: func() { connecting.Store(false) },
		GotConn:           func(httptrace.GotConnInfo) { connecting.Store(false) },
	})))
	if err == nil || !connecting.Load() || errors.Is(ctx.Err(), context.Canceled) {
		return res, err
	}
	if p, _ := t.proxy(req.URL); p == nil {
		return nil, err
	}
	var status connectStatus
	reason := "connect"
	if errors.As(err, &status) {
		reason = strconv.Itoa(int(status))
	}
	t.failures.Add(ctx, 1, metric.WithAttributes(
		attribute.String("server.address", req.URL.Hostname()), attribute.String("error.type", reason)))
	return nil, &ProxyError{StatusCode: int(status), Err: err}
}
