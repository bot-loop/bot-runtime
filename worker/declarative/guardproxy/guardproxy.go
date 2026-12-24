// Package guardproxy는 bot-guard의 읽기 전용 도구 프록시(bot-guard proxy)를 부르는 클라이언트다.
// 프록시는 워커와 같은 호스트에서만 듣고, 상류의 읽기 토큰은 프록시만 갖는다.
package guardproxy

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/bot-loop/bot-runtime/model"
)

const (
	maxRequest  = 16 << 10 // 프록시가 받는 요청 본문의 상한
	maxResponse = 64 << 20 // 프록시의 응답 상한은 설정마다 다르다. 이보다 크면 프록시의 이상으로 본다
	attempts    = 5
)

// retryWait는 프록시가 시간을 알려 주지 않는 실패를 다시 부르기까지의 시간이다.
var retryWait = time.Second

// Client는 프록시 하나의 주소다.
type Client struct {
	http *http.Client
	base string
}

// New는 프록시의 --listen과 같은 형식의 주소를 받는다. 유닉스 소켓의 절대 경로 또는 127.0.0.1:<포트>다.
func New(address string) (*Client, error) {
	network, host := "unix", "bot-guard"
	if !strings.HasPrefix(address, "/") {
		network, host = "tcp", address // 프록시가 Host 헤더를 자기 주소와 비교한다
		if ip, port, err := net.SplitHostPort(address); err != nil || ip != "127.0.0.1" || port == "" {
			return nil, fmt.Errorf("guardproxy: 유닉스 소켓의 절대 경로나 127.0.0.1:<포트>가 아님: %q", address)
		}
	}
	return &Client{
		http: &http.Client{Transport: &http.Transport{ // Proxy를 두지 않아 HTTPS_PROXY를 따르지 않는다
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return new(net.Dialer).DialContext(ctx, network, address)
			},
			DisableKeepAlives: true, // 프록시는 연결마다 요청 하나만 받는다
		}},
		base: "http://" + host,
	}, nil
}

// Error는 도구 하나의 실패로 볼 수 없는 프록시의 거부다. 프록시 설정과 정의가 어긋난 경우다.
type Error struct{ Code string }

func (e *Error) Error() string { return "guardproxy: 프록시가 거부함: " + e.Code }

type reply struct {
	OK        bool         `json:"ok"`
	Tools     []model.Tool `json:"tools"`
	Body      string       `json:"body"`
	Truncated *struct {
		TotalBytes int64 `json:"total_bytes"`
	} `json:"truncated"`
	Error struct {
		Code              string `json:"code"`
		Status            int    `json:"status"`
		RetryAfterSeconds int64  `json:"retry_after_seconds"`
	} `json:"error"`
}

// Tools는 names의 설명과 인자 스키마를 names 순서로 받는다. 프록시 설정에 없는 이름이 있으면 오류다.
func (c *Client) Tools(ctx context.Context, names []string) ([]model.Tool, error) {
	r, err := c.do(ctx, http.MethodGet, "/v1/tools", nil)
	if err != nil {
		return nil, err
	}
	if !r.OK {
		return nil, &Error{r.Error.Code}
	}
	tools := make([]model.Tool, len(names))
	for i, name := range names {
		at := slices.IndexFunc(r.Tools, func(t model.Tool) bool { return t.Name == name })
		if at < 0 {
			return nil, fmt.Errorf("guardproxy: 프록시 설정에 도구 %s가 없음", name)
		}
		tools[i] = r.Tools[at]
	}
	return tools, nil
}

// 모델이 인자를 고치거나 결과 없이 답할 수 있는 실패. 나머지 코드는 Error다.
var toolFailures = []string{
	"bad_args", "request_too_large", "rate_limited", "busy", "request_timeout", "response_withheld",
	"upstream_redirect", "upstream_status", "upstream_not_file", "upstream_not_text", "upstream_too_large",
	"upstream_unreachable", "upstream_timeout",
}

// Call은 도구를 한 번 부른다. failed가 참이면 text는 실패의 종류이고 상류의 글이 아니다.
func (c *Client) Call(ctx context.Context, name string, args jsontext.Value) (text string, failed bool, err error) {
	body, err := json.Marshal(struct {
		Tool string         `json:"tool"`
		Args jsontext.Value `json:"args"`
	}{name, args})
	if err != nil {
		return "인자가 JSON이 아님", true, nil
	}
	if len(body) > maxRequest {
		return "request_too_large", true, nil
	}
	r, err := c.do(ctx, http.MethodPost, "/v1/call", body)
	switch {
	case err != nil:
		return "", false, err
	case !r.OK && !slices.Contains(toolFailures, r.Error.Code):
		return "", false, &Error{r.Error.Code}
	case !r.OK && r.Error.Status != 0:
		return fmt.Sprintf("%s %d", r.Error.Code, r.Error.Status), true, nil
	case !r.OK:
		return r.Error.Code, true, nil
	case r.Truncated != nil:
		return fmt.Sprintf("%s\n(전체 %d바이트 가운데 앞부분)", r.Body, r.Truncated.TotalBytes), false, nil
	}
	return r.Body, false, nil
}

// do는 연결 실패, busy, rate_limited를 기다렸다 다시 부른다. 모두 읽기라 두 번 불러도 바뀌는 것이 없다.
func (c *Client) do(ctx context.Context, method, path string, body []byte) (reply, error) {
	for attempt := 1; ; attempt++ {
		r, err := c.once(ctx, method, path, body)
		wait := retryWait
		if err == nil {
			switch r.Error.Code {
			case "busy":
			case "rate_limited":
				wait = max(wait, time.Duration(r.Error.RetryAfterSeconds)*time.Second)
			default:
				return r, nil
			}
		}
		if attempt == attempts {
			return r, err
		}
		select {
		case <-ctx.Done():
			return reply{}, ctx.Err()
		case <-time.After(wait):
		}
	}
}

func (c *Client) once(ctx context.Context, method, path string, body []byte) (reply, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(body))
	if err != nil {
		return reply{}, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return reply{}, fmt.Errorf("guardproxy: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(res.Body, maxResponse+1))
	if err != nil {
		return reply{}, fmt.Errorf("guardproxy: 응답을 끝까지 받지 못함: %w", err)
	}
	var r reply
	if err := json.Unmarshal(data, &r); err != nil || len(data) > maxResponse || r.OK != (res.StatusCode == http.StatusOK) || r.OK != (r.Error.Code == "") {
		// 도구가 읽은 글이 섞일 수 있어 응답과 err를 붙이지 않는다
		return reply{}, fmt.Errorf("guardproxy: 읽을 수 없는 응답(HTTP %d, %d바이트)", res.StatusCode, len(data))
	}
	return r, nil
}
