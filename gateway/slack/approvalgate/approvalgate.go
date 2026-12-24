// Package approvalgate는 누른 승인 버튼을 승인 게이트에 넘긴다.
// 내부 서비스만 불러 netout을 쓰지 않는다. 클라이언트를 밖에 내주지 않고 설정한 주소로만 보낸다.
// 계약: docs/design/tasks/rt-slack-interact.md, bot-approval docs/gate-api.md의 POST /v1/interactions
package approvalgate

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/bot-loop/bot-approval/reqauth"
)

const (
	caller    = "runtime" // 승인 게이트가 버튼 전달을 허용하는 호출자
	maxAnswer = 64 << 10
)

// Config는 승인 게이트의 접속 정보다.
type Config struct {
	URL       string // https. 루프백 주소만 http 허용
	Key       reqauth.Key
	Roots     *x509.CertPool    // nil이면 시스템 인증서
	Transport http.RoundTripper // nil이면 프록시 없이 Roots로 인증서를 확인한다. 테스트가 가짜 게이트를 넣는다
}

// Gate는 승인 게이트 하나의 클라이언트다.
type Gate struct {
	url    string
	key    reqauth.Key
	client *http.Client
}

// New는 주소와 키를 확인하고 Gate를 만든다.
func New(c Config) (*Gate, error) {
	u, err := url.Parse(c.URL)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("approvalgate: 승인 게이트 주소는 사용자 정보와 질의가 없는 절대 URL이어야 함")
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !loopback(u.Hostname())) {
		return nil, errors.New("approvalgate: 승인 게이트 주소는 https여야 함(http는 루프백만)")
	}
	if c.Key == (reqauth.Key{}) {
		return nil, errors.New("approvalgate: 승인 게이트 요청 키가 없음")
	}
	if c.Transport == nil {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.Proxy = nil
		transport.TLSClientConfig = &tls.Config{RootCAs: c.Roots, MinVersion: tls.VersionTLS12}
		c.Transport = transport
	}
	return &Gate{
		url: u.JoinPath("v1/interactions").String(),
		key: c.Key,
		client: &http.Client{
			Transport: c.Transport,
			// 리다이렉트를 따라가면 서명한 요청이 다른 주소로 간다.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func loopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

// Forward는 payload를 바이트 그대로 넘긴다. 게이트가 누른 결정을 반영했다고 답한 때만 nil이다.
func (g *Gate) Forward(ctx context.Context, log *slog.Logger, payload []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	reqauth.Sign(req, payload, caller, g.key, time.Now())
	res, err := g.client.Do(req)
	if err != nil {
		return fmt.Errorf("승인 게이트 호출: %w", err)
	}
	defer res.Body.Close() //nolint:errcheck // 읽기 전용
	var answer struct {
		Outcome   string `json:"outcome"`
		Code      string `json:"code"`
		Approvals int    `json:"approvals"`
		Required  int    `json:"required"`
	}
	err = json.NewDecoder(io.LimitReader(res.Body, maxAnswer)).Decode(&answer)
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("승인 게이트 응답 HTTP %d: code %q", res.StatusCode, answer.Code)
	}
	if err != nil {
		return fmt.Errorf("승인 게이트 응답 읽기: %w", err)
	}
	switch {
	case answer.Outcome == "recorded", answer.Outcome == "signed", answer.Outcome == "rejected":
	case answer.Outcome == "refused" && answer.Code == "duplicate_click": // 이 사람의 승인은 이미 기록돼 있다
	default:
		return fmt.Errorf("승인 게이트가 누른 결정을 반영하지 않음: outcome %q, code %q", answer.Outcome, answer.Code)
	}
	log.Info("승인 버튼 전달", "outcome", answer.Outcome, "code", answer.Code,
		"approvals", answer.Approvals, "required", answer.Required)
	return nil
}
