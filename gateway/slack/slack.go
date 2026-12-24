// Package slack은 앱마다 Socket Mode 연결을 하나 열고 이벤트를 inbox에 저장한 뒤에만 ack한다.
// 계약: docs/design/tasks/rt-slack-socket.md
package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/bot-loop/bot-runtime/gateway"
	"github.com/bot-loop/bot-runtime/gateway/telemetry"
	"github.com/bot-loop/bot-runtime/inbox"
)

// OpenURL은 WebSocket 주소를 받는 곳이다. 설정에 있는 외부 주소는 이것뿐이고 WebSocket 호스트는 Slack이 정한다.
const OpenURL = "https://slack.com/api/apps.connections.open"

const (
	openTimeout = 10 * time.Second // 주소 발급부터 hello까지

	pingEvery   = 30 * time.Second
	pingTimeout = 10 * time.Second
	// Slack은 끊기 약 10초 전에 disconnect(warning)를 보낸다. 새 연결을 여는 동안 이전 연결에서도 받는다.
	retireAfter = 30 * time.Second

	maxBackoff = 30 * time.Second
	// 본문이 inbox의 상한을 넘어도 rejected_size로 남기도록 프레임은 더 크게 받는다. 이 값을 넘으면 연결이 끊긴다.
	frameLimit = 4 * inbox.MaxBodyBytes
)

// 봇 토큰(xoxb-)은 게시기만 갖는다. 관문에 잘못 넣으면 시작할 때 거부한다.
var appToken = regexp.MustCompile(`^xapp-[A-Za-z0-9-]+$`)

// App은 Slack 앱 하나의 수신이다.
type App struct {
	Interactive Interactive         // Run 전에 정한다. 비우면 버튼을 ack하지 않는다
	Recorder    *telemetry.Recorder // envelope마다 span과 수를 남긴다. nil이면 남기지 않는다

	token  string
	client *http.Client
}

// New는 앱 수준 토큰과 외부 호출용 클라이언트로 App을 만든다.
func New(token []byte, client *http.Client) (*App, error) {
	if !appToken.Match(token) {
		return nil, errors.New("slack: 앱 수준 토큰(xapp-)이 아님")
	}
	return &App{token: string(token), client: client}, nil
}

// Run은 ctx가 끝날 때까지 연결을 유지한다. 끝나면 처리하던 envelope을 마치고 돌아온다.
func (a *App) Run(ctx context.Context, store gateway.Store, log *slog.Logger) {
	var serving sync.WaitGroup
	defer serving.Wait()
	for connected, failures := 0, 0; ; failures++ {
		started := time.Now()
		c, err := a.connect(ctx)
		if err == nil {
			c.store, c.recorder, c.log = store, a.Recorder, log.With("app", c.hello.ConnectionInfo.AppID)
			c.interactive = a.Interactive
			c.log.Info("Slack 연결", "reconnects", connected, "num_connections", c.hello.NumConnections)
			connected++
			ended := make(chan error, 1)
			serving.Go(func() { c.serve(ctx, ended) })
			err = <-ended
		}
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > maxBackoff {
			failures = 0
		}
		wait := backoff(failures)
		if limited, ok := errors.AsType[*statusError](err); ok {
			wait = max(wait, limited.retryAfter)
		}
		log.Warn("Slack 다시 연결", "reason", err.Error(), "wait", wait.String())
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// backoff는 처음에는 바로, 그 뒤로는 1초부터 두 배씩 늘린다. 레플리카가 한꺼번에 몰리지 않게 절반은 무작위다.
func backoff(failures int) time.Duration {
	if failures == 0 {
		return 0
	}
	d := min(time.Second<<min(failures-1, 10), maxBackoff)
	return d/2 + rand.N(d/2)
}

type hello struct {
	Type           string `json:"type"`
	Reason         string `json:"reason"`
	NumConnections int    `json:"num_connections"`
	ConnectionInfo struct {
		AppID string `json:"app_id"`
	} `json:"connection_info"`
}

// connect는 WebSocket을 열고 hello까지 받는다.
func (a *App) connect(ctx context.Context) (*conn, error) {
	ctx, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()
	address, err := a.open(ctx)
	if err != nil {
		return nil, fmt.Errorf("apps.connections.open: %w", withoutURL(err))
	}
	ws, _, err := websocket.Dial(ctx, address, &websocket.DialOptions{HTTPClient: a.client})
	if err != nil {
		return nil, fmt.Errorf("WebSocket 열기: %w", withoutURL(err))
	}
	ws.SetReadLimit(frameLimit)
	c := &conn{ws: ws}
	_, data, err := ws.Read(ctx)
	if err == nil {
		err = json.Unmarshal(data, &c.hello)
	}
	if err == nil && c.hello.Type != "hello" {
		err = fmt.Errorf("%s(%s)를 받음", c.hello.Type, c.hello.Reason)
	}
	if err != nil {
		_ = ws.CloseNow()
		return nil, fmt.Errorf("hello 기다리기: %w", err)
	}
	return c, nil
}

// statusError는 Slack이나 프록시가 200이 아닌 코드로 답한 것이다.
type statusError struct {
	code       int
	retryAfter time.Duration
}

func (e *statusError) Error() string { return "HTTP " + strconv.Itoa(e.code) }

// open은 한 번 쓰는 WebSocket 주소를 받는다.
func (a *App) open(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, OpenURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := a.client.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close() //nolint:errcheck // 읽기 전용
	if res.StatusCode != http.StatusOK {
		seconds, _ := strconv.Atoi(res.Header.Get("Retry-After")) // 없거나 숫자가 아니면 0
		return "", &statusError{code: res.StatusCode, retryAfter: time.Duration(seconds) * time.Second}
	}
	var reply struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
		URL   string `json:"url"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&reply); err != nil {
		return "", fmt.Errorf("응답 읽기: %w", err)
	}
	if !reply.OK {
		return "", fmt.Errorf("slack 오류 %s", reply.Error)
	}
	if u, err := url.Parse(reply.URL); err != nil || u.Scheme != "wss" {
		return "", errors.New("받은 주소가 wss://가 아님")
	}
	return reply.URL, nil
}

// withoutURL은 net/http 오류에서 주소를 뺀다. WebSocket 주소의 ticket을 아는 쪽은 이벤트를 대신 받을 수 있다.
func withoutURL(err error) error {
	if e, ok := errors.AsType[*url.Error](err); ok {
		return e.Err
	}
	return err
}
