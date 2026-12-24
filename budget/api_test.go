//go:build integration

package budget

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bot-loop/bot-runtime/internal/testenv"
)

// budgetAPI는 요청의 X-Bot을 봇 id로 믿는 테스트용 인증을 쓴다.
func budgetAPI(d *Daily) http.Handler {
	return NewAPI(d, func(r *http.Request) (string, error) {
		if bot := r.Header.Get("X-Bot"); bot != "broken" {
			return bot, nil
		}
		return "a", errors.New("서명이 틀림")
	}, slog.New(slog.DiscardHandler))
}

func post(t *testing.T, h http.Handler, bot, path, body string, status int, want string) {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/budget/"+path, strings.NewReader(body))
	r.Header.Set("X-Bot", bot)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != status || w.Body.String() != want {
		t.Fatalf("%s %s: %d %s. 기대값 %d %s", path, body, w.Code, w.Body, status, want)
	}
}

func callBody(run, id string) string {
	return fmt.Sprintf(`{"run_id":%q,"call_id":%q,"provider":"example-provider","model":"example-model","max_output_tokens":1000}`, run, id)
}

func TestAPI(t *testing.T) {
	limits := roomy()
	limits.MaxRunsPerDay, limits.MaxTokensPerRun = 1, 500
	d := openDaily(t, testenv.Postgres(t, migrations), &limits)
	h := budgetAPI(d)
	const granted = `{"max_output_tokens":500}`

	post(t, h, "a", "runs", `{"run_id":"one"}`, 200, `{}`)
	post(t, h, "a", "runs", `{"run_id":"one"}`, 200, `{}`)
	post(t, h, "a", "runs", `{"run_id":"two"}`, 403, `{"error":"budget_exceeded","reason":"daily_runs"}`)

	post(t, h, "a", "calls", callBody("one", "x"), 200, granted)
	post(t, h, "a", "calls", callBody("one", "x"), 200, granted) // 응답을 잃어 다시 보낸 요청
	post(t, h, "a", "calls", callBody("one", "y"), 403, `{"error":"budget_exceeded","reason":"run_tokens"}`)
	wantDay(t, d, noon, dayUsage{runs: 1, cost: 2_500_000})

	usage := `{"run_id":"one","call_id":"x","usage":{"input_tokens":100,"output_tokens":100}}`
	post(t, h, "b", "usage", usage, 422, `{"error":"budget_invalid_call"}`)
	post(t, h, "a", "usage", usage, 200, `{}`)
	post(t, h, "a", "usage", usage, 200, `{}`)
	wantDay(t, d, noon, dayUsage{runs: 1, tokens: 200, cost: 600_000})
	post(t, h, "a", "calls", callBody("one", "x"), 422, `{"error":"budget_invalid_call"}`)

	post(t, h, "a", "calls", callBody("one", "y"), 200, `{"max_output_tokens":300}`)
	post(t, h, "a", "usage", `{"run_id":"one","call_id":"y"}`, 200, `{}`)
	wantDay(t, d, noon, dayUsage{runs: 1, tokens: 500, cost: 2_100_000})

	limits.MaxTokensPerRun = 1000
	post(t, h, "a", "calls", callBody("one", "z"), 200, granted)
	post(t, h, "a", "usage", `{"run_id":"one","call_id":"z","usage":{"input_tokens":0,"output_tokens":0}}`, 200, `{}`)
	wantDay(t, d, noon, dayUsage{runs: 1, tokens: 1000, cost: 4_600_000})
}

func TestAPI_Refuses(t *testing.T) {
	limits := roomy()
	d := openDaily(t, testenv.Postgres(t, migrations), &limits)
	h := budgetAPI(d)
	start(t, d, "one")
	const unauthenticated, invalidBody, invalidCall = `{"error":"unauthenticated"}`, `{"error":"invalid_body"}`, `{"error":"budget_invalid_call"}`
	for _, path := range []string{"runs", "calls", "usage"} {
		post(t, h, "", path, `{}`, 401, unauthenticated)
		post(t, h, "broken", path, `{}`, 401, unauthenticated)
		post(t, h, "a", path, `{"nope":1}`, 400, invalidBody)
		post(t, h, "a", path, `{"run_id":"`+strings.Repeat("a", maxRequestBytes)+`"}`, 400, invalidBody)
	}
	post(t, h, "a", "runs", `{}`, 422, invalidCall)
	post(t, h, "a", "calls", callBody("one", ""), 422, invalidCall)
	post(t, h, "b", "calls", callBody("one", "x"), 422, invalidCall)
	post(t, h, "a", "calls", strings.Replace(callBody("one", "x"), "example-model", "other", 1), 422, `{"error":"budget_price_missing"}`)
	post(t, h, "a", "usage", `{"run_id":"one","call_id":"none"}`, 422, invalidCall)

	d.Close()
	post(t, h, "a", "runs", `{"run_id":"two"}`, 503, `{"error":"unavailable"}`)
}
