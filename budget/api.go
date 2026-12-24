package budget

import (
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"

	"go.temporal.io/sdk/temporal"
)

const maxRequestBytes = 8 << 10

// NewAPI는 이 프로세스 밖에서 모델을 부르는 봇(kind: external)이 같은 상한을 쓰게 하는 HTTP API다.
// 계약은 docs/design/tasks/rt-budget.md. authenticate는 요청을 보낸 봇의 id를 돌려준다. 봇 id는 본문으로 받지 않는다.
func NewAPI(d *Daily, authenticate func(*http.Request) (botID string, err error), log *slog.Logger) http.Handler {
	a := api{authenticate, log}
	mux := http.NewServeMux()
	mux.Handle("POST /v1/budget/runs", handle(a, func(r *http.Request, botID string, in runRequest) (any, error) {
		if in.RunID == "" {
			return nil, refuse(InvalidCall, "run_id가 없음")
		}
		return struct{}{}, d.Start(r.Context(), botID, in.RunID)
	}))
	mux.Handle("POST /v1/budget/calls", handle(a, func(r *http.Request, botID string, in callRequest) (any, error) {
		if in.CallID == "" {
			return nil, refuse(InvalidCall, "call_id가 없음")
		}
		maxOutput, err := d.reserve(r.Context(), botID, in.RunID, in.CallID,
			Call{Provider: in.Provider, Model: in.Model, InputTokens: in.InputTokens, MaxOutputTokens: in.MaxOutputTokens})
		return callReply{maxOutput}, err
	}))
	mux.Handle("POST /v1/budget/usage", handle(a, func(r *http.Request, botID string, in usageRequest) (any, error) {
		return struct{}{}, d.settle(r.Context(), botID, in.RunID, in.CallID, in.Usage.known(true))
	}))
	return mux
}

type runRequest struct {
	RunID string `json:"run_id"`
}

type callRequest struct {
	RunID           string `json:"run_id"`
	CallID          string `json:"call_id"`
	Provider        string `json:"provider"`
	Model           string `json:"model"`
	InputTokens     int64  `json:"input_tokens"`
	MaxOutputTokens int64  `json:"max_output_tokens"`
}

type callReply struct {
	MaxOutputTokens int64 `json:"max_output_tokens"`
}

type usageRequest struct {
	RunID  string `json:"run_id"`
	CallID string `json:"call_id"`
	Usage  *Usage `json:"usage"` // 모델이 알려 주지 않았으면 없음
}

type errorReply struct {
	Error  string `json:"error"`
	Reason Reason `json:"reason,omitempty"`
}

type api struct {
	authenticate func(*http.Request) (string, error)
	log          *slog.Logger
}

func handle[In any](a api, do func(r *http.Request, botID string, in In) (any, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		botID, err := a.authenticate(r)
		if err != nil || botID == "" {
			a.log.Warn("예산 API 인증 실패", "path", r.URL.Path, "err", err)
			a.reply(w, http.StatusUnauthorized, errorReply{Error: "unauthenticated"})
			return
		}
		var in In
		if err := json.UnmarshalRead(http.MaxBytesReader(w, r.Body, maxRequestBytes), &in, json.RejectUnknownMembers(true)); err != nil {
			a.reply(w, http.StatusBadRequest, errorReply{Error: "invalid_body"})
			return
		}
		out, err := do(r, botID, in)
		if err == nil {
			a.reply(w, http.StatusOK, out)
			return
		}
		a.log.Warn("예산 API 거부", "path", r.URL.Path, "bot", botID, "err", err)
		var app *temporal.ApplicationError
		if !errors.As(err, &app) || !app.NonRetryable() {
			a.reply(w, http.StatusServiceUnavailable, errorReply{Error: "unavailable"})
			return
		}
		refused, status := errorReply{Error: app.Type()}, http.StatusUnprocessableEntity
		if app.Type() == Exceeded {
			status = http.StatusForbidden
			if err := app.Details(&refused.Reason); err != nil {
				a.log.Error("초과 이유를 읽지 못함", "err", err)
			}
		}
		a.reply(w, status, refused)
	})
}

func (a api) reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.MarshalWrite(w, body); err != nil {
		a.log.Error("예산 API 응답 실패", "err", err)
	}
}
