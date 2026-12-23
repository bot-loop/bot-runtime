// Package gateway는 웹훅의 서명을 확인하고 inbox에 저장한 뒤에만 2xx로 답하는 HTTP 서버다.
// 출처마다 다른 것은 Webhook으로 받는다.
package gateway

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/bot-loop/bot-runtime/event"
	"github.com/bot-loop/bot-runtime/gateway/daily"
	"github.com/bot-loop/bot-runtime/gateway/telemetry"
	"github.com/bot-loop/bot-runtime/inbox"
)

// GitHub과 경계 프록시가 10초에 끊는다. 둘을 더해도 그 전에 503으로 답한다.
const (
	readTimeout = 5 * time.Second
	putTimeout  = 4 * time.Second
	// 경계 프록시(Envoy)는 쉬는 연결을 1시간 뒤에 닫는다. 관문이 먼저 닫으면 그 순간 보낸 웹훅을 잃는다.
	idleTimeout = 2 * time.Hour
)

// Store는 inbox.Store에서 수신에 쓰는 부분이다. 오류가 nil이면 커밋된 것이다.
type Store interface {
	Put(ctx context.Context, r event.Received) (inbox.Result, error)
}

// Webhook은 출처 하나의 수신 규칙이다. 경로는 POST /webhooks/<Source>다.
type Webhook struct {
	Source          string
	SignatureHeader string // 값은 "sha256=<본문의 HMAC-SHA256, 16진수>"
	Secret          []byte
	// 출처가 응답 코드로 성공과 재시도를 가르면 기본값을 바꾼다.
	AcceptedStatus   int // 받았을 때. 0이면 202
	IncompleteStatus int // 본문을 끝까지 읽지 못했을 때. 0이면 400
	// RetryHeader는 몇 번째 재시도인지가 든 헤더다. 요청에 있으면 결과와 함께 로그에 남긴다.
	RetryHeader string
	// Receive는 서명을 확인한 본문만 받는다. reply가 있으면 저장하지 않고 AcceptedStatus와 함께 돌려준다.
	// 오류 문구는 400 응답과 로그에 그대로 나간다.
	Receive func(h http.Header, body []byte) (r event.Received, reply string, err error)
	// Recorder는 요청마다 span과 수를 남긴다. nil이면 남기지 않는다.
	Recorder *telemetry.Recorder
}

// NewServer는 웹훅 경로만 여는 서버를 만든다. 비밀값이 비면 누구나 서명을 만들 수 있으므로 거부한다.
func NewServer(store Store, log *slog.Logger, hooks ...Webhook) (*http.Server, error) {
	mux := http.NewServeMux()
	for _, h := range hooks {
		if len(h.Secret) == 0 {
			return nil, fmt.Errorf("gateway: %s 웹훅 비밀값이 비어 있음", h.Source)
		}
		mux.Handle("POST /webhooks/"+h.Source, h.handler(store, log.With("source", h.Source)))
	}
	return &http.Server{
		Handler:      mux,
		ReadTimeout:  readTimeout,
		WriteTimeout: readTimeout + putTimeout + time.Second,
		IdleTimeout:  idleTimeout,
		ErrorLog:     slog.NewLogLogger(log.Handler(), slog.LevelError),
	}, nil
}

func (h Webhook) handler(store Store, log *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		receipt, outcome := h.Recorder.Begin(h.Source, time.Now()), daily.Error
		defer func() { receipt.End(outcome) }()
		reject := func(status int, reason string) {
			log.Warn("웹훅 거절", "status", status, "reason", reason)
			http.Error(w, reason, status)
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, inbox.MaxBodyBytes))
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			outcome = daily.RejectedSize
			reject(http.StatusRequestEntityTooLarge, "본문이 상한을 넘음")
			return
		}
		if err != nil {
			reject(cmp.Or(h.IncompleteStatus, http.StatusBadRequest), "본문을 끝까지 읽지 못함")
			return
		}
		if !h.signed(r.Header.Get(h.SignatureHeader), body) {
			outcome = daily.RejectedSignature
			reject(http.StatusUnauthorized, "서명이 맞지 않음")
			return
		}
		received, reply, err := h.Receive(r.Header, body)
		if err != nil {
			reject(http.StatusBadRequest, err.Error())
			return
		}
		log := log
		retry := r.Header.Get(h.RetryHeader)
		if retry != "" {
			log = log.With("retry", retry)
		}
		if reply != "" {
			outcome = daily.Ignored
		} else {
			receipt.Trace(&received)
			ctx, cancel := context.WithTimeout(r.Context(), putTimeout)
			defer cancel()
			result, err := store.Put(ctx, received)
			if err != nil {
				log.Error("저장 실패", "dedupe_key", received.DedupeKey, "err", err.Error())
				http.Error(w, "저장하지 못함", http.StatusServiceUnavailable)
				return
			}
			outcome, reply = daily.Result(result), string(result)
		}
		if retry != "" {
			log.Info("재시도 수신", "dedupe_key", received.DedupeKey, "result", reply)
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(cmp.Or(h.AcceptedStatus, http.StatusAccepted))
		_, _ = io.WriteString(w, reply+"\n")
	}
}

func (h Webhook) signed(signature string, body []byte) bool {
	return hmac.Equal([]byte(signature), []byte(Sign(h.Secret, body)))
}

// Sign은 GitHub과 Jira가 서명 헤더에 넣는 값을 만든다.
func Sign(secret, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}
