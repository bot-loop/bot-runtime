package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/bot-loop/bot-runtime/event"
	"github.com/bot-loop/bot-runtime/gateway"
	"github.com/bot-loop/bot-runtime/gateway/daily"
	"github.com/bot-loop/bot-runtime/gateway/telemetry"
	"github.com/bot-loop/bot-runtime/inbox"
)

// Socket Mode 문서에는 ack 기한이 없다. Events API의 3초를 넘지 않게 둘로 나눈다.
const (
	putTimeout = 2 * time.Second // envelope을 읽은 때부터
	ackTimeout = time.Second

	// 연결 하나가 동시에 저장하는 envelope 수
	maxInFlight = 16
)

// conn은 WebSocket 연결 하나다.
type conn struct {
	ws       *websocket.Conn
	hello    hello
	store    gateway.Store
	recorder *telemetry.Recorder
	log      *slog.Logger

	interactive Interactive
}

type envelope struct {
	Type    string          `json:"type"`
	Reason  string          `json:"reason"` // disconnect만
	ID      string          `json:"envelope_id"`
	Payload json.RawMessage `json:"payload"`
}

// serve는 연결이 끝날 때까지 받는다. 새 연결을 열 때가 되면 그 이유를 ended에 한 번 보낸다.
func (c *conn) serve(ctx context.Context, ended chan<- error) {
	// ctx가 끝나도 처리하던 envelope은 저장하고 ack한다.
	live, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	frames := make(chan []byte)
	var readErr error
	go func() {
		defer close(frames)
		for {
			var data []byte
			if _, data, readErr = c.ws.Read(live); readErr != nil {
				return
			}
			select {
			case frames <- data:
			case <-live.Done():
				return
			}
		}
	}()
	go c.keepAlive(live)

	var handling sync.WaitGroup
	slots := make(chan struct{}, maxInFlight)
	var retire <-chan time.Time
	err := context.Canceled
loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case <-retire:
			break loop
		case data, ok := <-frames:
			if !ok {
				err = readErr
				break loop
			}
			at := time.Now()
			var e envelope
			if err := json.Unmarshal(data, &e); err != nil {
				c.log.Error("envelope을 읽지 못함", "err", err.Error())
				c.recorder.Begin(event.SourceSlack, at).End(daily.Error)
				continue
			}
			switch e.Type {
			case "events_api", "interactive":
				handle := c.receive
				if e.Type == "interactive" {
					handle = c.interact
				}
				putCtx, done := context.WithTimeout(live, putTimeout)
				receipt := c.recorder.Begin(event.SourceSlack, at)
				slots <- struct{}{}
				handling.Go(func() {
					defer func() { done(); <-slots }()
					receipt.End(handle(putCtx, e, receipt))
				})
			case "disconnect":
				if retire == nil {
					retire = time.After(retireAfter)
					ended <- fmt.Errorf("disconnect(%s)", e.Reason)
				}
			default:
				c.log.Warn("처리하지 않는 envelope이라 ack하지 않음", "type", e.Type)
				c.recorder.Begin(event.SourceSlack, at).End(daily.Error)
			}
		}
	}
	if retire == nil {
		ended <- err
	}
	handling.Wait()
	_ = c.ws.Close(websocket.StatusNormalClosure, "")
}

// receive는 이벤트를 저장하고, 커밋된 것을 확인한 뒤에만 ack한다. ack하지 않은 envelope은 Slack이 다시 보낸다.
func (c *conn) receive(ctx context.Context, e envelope, receipt *telemetry.Receipt) daily.Result {
	log := c.log.With("envelope_id", e.ID)
	var p struct {
		TeamID   string `json:"team_id"`
		APIAppID string `json:"api_app_id"`
		EventID  string `json:"event_id"`
		Event    struct {
			Type        string `json:"type"`
			ChannelType string `json:"channel_type"`
		} `json:"event"`
	}
	if err := json.Unmarshal(e.Payload, &p); err != nil {
		log.Error("payload를 읽지 못해 ack하지 않음", "err", err.Error())
		return daily.Error
	}
	key := inbox.SlackKey(p.APIAppID, p.EventID, e.Payload)
	received := event.Received{
		Source:    event.SourceSlack,
		App:       p.APIAppID,
		DedupeKey: key,
		Tenant:    p.TeamID,
		Type:      event.SlackType(p.Event.Type, p.Event.ChannelType),
		Body:      e.Payload,
	}
	receipt.Trace(&received)
	result, err := c.store.Put(ctx, received)
	if err != nil {
		log.Error("저장하지 못해 ack하지 않음", "dedupe_key", key, "err", err.Error())
		return daily.Error
	}
	c.ack(ctx, log.With("dedupe_key", key), e.ID)
	return daily.Result(result)
}

// ack의 기한은 ctx와 따로 센다. ctx가 끝나기 직전에 처리한 envelope도 ack한다.
func (c *conn) ack(ctx context.Context, log *slog.Logger, id string) {
	ackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ackTimeout)
	defer cancel()
	if err := wsjson.Write(ackCtx, c.ws, map[string]string{"envelope_id": id}); err != nil {
		log.Warn("처리했지만 ack를 보내지 못함", "err", err.Error())
	}
}

// keepAlive는 상대가 사라진 연결을 찾아 끊는다. 이것이 없으면 읽기가 끝나지 않아 다시 연결하지 않는다.
func (c *conn) keepAlive(ctx context.Context) {
	ticker := time.NewTicker(pingEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		pingCtx, cancel := context.WithTimeout(ctx, pingTimeout)
		err := c.ws.Ping(pingCtx)
		cancel()
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				c.log.Warn("ping에 답이 없어 연결을 끊음")
			}
			_ = c.ws.CloseNow()
			return
		}
	}
}
