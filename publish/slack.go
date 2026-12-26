package publish

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/bot-loop/bot-runtime/netout"
	"github.com/bot-loop/bot-runtime/task"
)

// SlackURL은 글을 올리는 주소다. netout.New에 넘긴다.
const SlackURL = "https://slack.com/api/chat.postMessage"

// 측정값이 아닌 설계 값이다.
const (
	requestTimeout = 20 * time.Second
	maxResponse    = 1 << 20
)

// Token은 게시 토큰을 읽는다. 배포가 파일을 바꿔 토큰을 교체하므로 요청마다 부른다.
type Token func() (string, error)

// Slack은 Slack 앱 하나의 봇 토큰으로 글을 올린다.
type Slack struct {
	token  Token
	client *http.Client
	url    string
}

// NewSlack의 client는 netout.New가 만든 것이다.
func NewSlack(token Token, client *http.Client) *Slack {
	return &Slack{token, withoutRedirects(client), SlackURL}
}

// withoutRedirects는 리디렉션을 따라가지 않는 사본이다. 301을 따라가면 POST가 GET으로 바뀌어 올린 것처럼 보인다.
func withoutRedirects(client *http.Client) *http.Client {
	c := *client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &c
}

// slackMessage는 chat.postMessage의 본문이다. 거짓인 값도 보내야 Slack의 기본 동작이 꺼진다.
type slackMessage struct {
	Channel     string `json:"channel"`
	ThreadTS    string `json:"thread_ts,omitempty"`
	Text        string `json:"text"`
	Parse       string `json:"parse"`      // none이면 주소 모양의 글을 링크로 바꾸지 않는다
	LinkNames   bool   `json:"link_names"` // 이름을 멘션으로 바꾸지 않는다
	UnfurlLinks bool   `json:"unfurl_links"`
	UnfurlMedia bool   `json:"unfurl_media"` // 미리보기는 누르지 않아도 주소로 요청을 보낸다
}

// post는 target에 글을 올리고 <방>/<ts>를 돌려준다.
func (s *Slack) post(ctx context.Context, target task.Target, body string) (string, error) {
	var answer struct {
		OK      bool   `json:"ok"`
		Error   string `json:"error"`
		Channel string `json:"channel"`
		TS      string `json:"ts"`
	}
	header, err := call(ctx, s.client, s.token, http.MethodPost, s.url, slackMessage{
		Channel: target.Channel, ThreadTS: target.ThreadTS, Text: body, Parse: "none",
	}, &answer)
	switch {
	case err != nil:
		return "", err
	case answer.OK && answer.TS != "":
		return answer.Channel + "/" + answer.TS, nil
	case answer.OK || answer.Error == "" || answer.Error == "internal_error" || answer.Error == "fatal_error":
		// Slack은 이 두 오류에서 일부가 처리됐을 수 있다고 적었다.
		return "", fmt.Errorf("%w: Slack 응답 %q", errUnknown, answer.Error)
	}
	limited := answer.Error == "ratelimited" || answer.Error == "rate_limited"
	return "", &sendError{
		err: fmt.Errorf("publish: Slack이 거부함: %s", answer.Error), retry: limited || answer.Error == "service_unavailable", after: retryAfter(header),
	}
}

// errUnknown은 요청이 처리됐는지 알 수 없는 실패다. 다시 보내면 두 번 올라갈 수 있다.
var errUnknown = errors.New("publish: 게시됐는지 알 수 없음")

// sendError는 아무것도 올라가지 않은 것이 확실한 실패다.
type sendError struct {
	err    error
	status int // HTTP 상태 코드. 응답을 받지 못했으면 0
	retry  bool
	after  time.Duration // 0이면 재시도 정책의 간격을 쓴다
}

func (e *sendError) Error() string { return e.err.Error() }
func (e *sendError) Unwrap() error { return e.err }

// call은 JSON 요청 하나를 보내고 2xx 응답을 out에 읽는다. 오류는 *sendError이거나 errUnknown이다.
func call(ctx context.Context, client *http.Client, token Token, method, url string, in, out any) (http.Header, error) {
	secret, err := token()
	if err != nil {
		return nil, &sendError{err: fmt.Errorf("publish: 게시 토큰: %w", err), retry: true}
	}
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return nil, &sendError{err: err}
		}
		body = bytes.NewReader(data)
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, &sendError{err: err}
	}
	request.Header.Set("Authorization", "Bearer "+secret)
	request.Header.Set("Content-Type", "application/json; charset=utf-8")
	request.Header.Set("User-Agent", "bot-runtime-publisher")
	response, err := client.Do(request)
	if err != nil {
		return nil, transportError(err)
	}
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(response.Body, maxResponse))
	if response.StatusCode/100 != 2 {
		return nil, statusError(response, data)
	}
	if err == nil {
		err = json.Unmarshal(data, out)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: 응답을 읽지 못함: %w", errUnknown, err)
	}
	return response.Header, nil
}

func transportError(err error) error {
	if proxy, ok := errors.AsType[*netout.ProxyError](err); ok {
		return &sendError{err: err, retry: proxy.Retryable()}
	}
	if errors.Is(err, netout.ErrNotAllowed) {
		return &sendError{err: err}
	}
	if op, ok := errors.AsType[*net.OpError](err); ok && op.Op == "dial" {
		return &sendError{err: err, retry: true}
	}
	return fmt.Errorf("%w: %w", errUnknown, err)
}

func statusError(r *http.Response, body []byte) error {
	if r.StatusCode >= 500 || r.StatusCode == http.StatusRequestTimeout {
		return fmt.Errorf("%w: %s가 %d로 답함", errUnknown, r.Request.URL.Host, r.StatusCode)
	}
	var answer struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &answer) // 이유가 없어도 상태 코드로 판단한다
	reason := []rune(answer.Message)
	// GitHub은 속도 제한을 429나 403으로 알린다. 401은 토큰을 바꾸는 사이일 수 있다.
	limited := r.StatusCode == http.StatusTooManyRequests || r.StatusCode == http.StatusForbidden &&
		(r.Header.Get("Retry-After") != "" || r.Header.Get("X-RateLimit-Remaining") == "0" ||
			strings.Contains(strings.ToLower(answer.Message), "secondary rate limit"))
	return &sendError{
		err:    fmt.Errorf("publish: %s가 %d로 거부함: %s", r.Request.URL.Host, r.StatusCode, string(reason[:min(len(reason), 200)])),
		status: r.StatusCode,
		retry:  limited || r.StatusCode == http.StatusUnauthorized,
		after:  retryAfter(r.Header),
	}
}

// retryAfter는 서비스가 알려 준 대기 시간이다. 없으면 0이다.
func retryAfter(h http.Header) time.Duration {
	if seconds, err := strconv.Atoi(h.Get("Retry-After")); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if reset, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil && h.Get("X-RateLimit-Remaining") == "0" {
		return max(time.Until(time.Unix(reset, 0)), 0) + time.Second
	}
	return 0
}
