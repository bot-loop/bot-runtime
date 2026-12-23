//go:build integration

package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/bot-loop/bot-approval/reqauth"
	"github.com/bot-loop/bot-record/reconcile"

	"github.com/bot-loop/bot-runtime/gateway/daily"
	"github.com/bot-loop/bot-runtime/gateway/slack"
	"github.com/bot-loop/bot-runtime/gateway/slack/approvalgate"
	"github.com/bot-loop/bot-runtime/gateway/slack/slacktest"
)

// receiver는 OTLP HTTP 수신기다. trace 이름별로 trace id와 span id를 모은다.
type receiver struct {
	mu    sync.Mutex
	spans map[string]map[string]string
}

func newReceiver(t *testing.T) (*receiver, string) {
	t.Helper()
	r := &receiver{spans: map[string]map[string]string{}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		body, err := io.ReadAll(q.Body)
		var batch collector.ExportTraceServiceRequest
		if err == nil {
			err = proto.Unmarshal(body, &batch)
		}
		if err != nil {
			t.Errorf("OTLP 요청을 읽지 못함: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		r.add(&batch)
	}))
	t.Cleanup(server.Close)
	return r, server.URL + "/v1/traces"
}

func (r *receiver) add(batch *collector.ExportTraceServiceRequest) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, resource := range batch.ResourceSpans {
		for _, scope := range resource.ScopeSpans {
			for _, span := range scope.Spans {
				for _, a := range span.Attributes {
					if name := a.Value.GetStringValue(); a.Key == "langfuse.trace.name" {
						if r.spans[name] == nil {
							r.spans[name] = map[string]string{}
						}
						r.spans[name][string(span.TraceId)] = string(span.SpanId)
					}
				}
			}
		}
	}
}

func (r *receiver) CountTraces(context.Context, reconcile.Day) (map[string]int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := map[string]int{}
	for name, traces := range r.spans {
		n[name] = len(traces)
	}
	return n, nil
}

// 관문이 종료하며 저장한 수와 내보낸 span이 대사에서 맞고, inbox의 traceparent가 그 span을 가리킨다.
func TestRun_RecordsReconcile(t *testing.T) {
	spans, endpoint := newReceiver(t)
	key, err := reqauth.ParseKey(strings.Repeat("0b", 32))
	if err != nil {
		t.Fatal(err)
	}
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"outcome":"recorded","code":"","approvals":1,"required":2}`)
	}))
	defer gate.Close()
	interactive, err := slack.NewInteractive(&approvalgate.Config{URL: gate.URL, Key: key}, []string{"adopt"})
	if err != nil {
		t.Fatal(err)
	}
	fake := slacktest.New(t)
	address, conn, stop := startWith(t, endpoint, runWith(fake, interactive))
	data, err := os.ReadFile("../../event/testdata/github-comment.body.json")
	if err != nil {
		t.Fatal(err)
	}
	day, err := reconcile.ParseDay(time.Now().UTC().Format(time.DateOnly))
	if err != nil {
		t.Fatal(err)
	}
	body := string(data)
	deliver(t, address, "d-1", body, "hook-secret")
	deliver(t, address, "d-1", body, "hook-secret")
	deliver(t, address, "d-2", body, "other")
	deliver(t, address, "d-3", strings.ReplaceAll(body, "example-repo", "other"), "hook-secret")
	post(t, address+"/webhooks/jira", "{}", nil)
	select {
	case c := <-fake.Conns:
		c.SendEvent(t, "e-1", `{"team_id":"T0","api_app_id":"A0EXAMPLE","event_id":"Ev1","event":{"type":"app_mention"}}`)
		if id := c.Ack(10 * time.Second); id != "e-1" {
			t.Errorf("ack %q, 기대값 e-1", id)
		}
		for _, action := range []string{"adopt", "approval.approve"} {
			c.Send(t, fmt.Sprintf(`{"type":"interactive","envelope_id":%q,"payload":{"type":"block_actions","api_app_id":"A0EXAMPLE",`+
				`"team":{"id":"T0"},"user":{"id":"U0CLICK"},"actions":[{"action_id":%q,"action_ts":"1800000000.000100"}]}}`, action, action))
			if id := c.Ack(10 * time.Second); id != action {
				t.Errorf("ack %q, 기대값 %s", id, action)
			}
		}
	case <-time.After(10 * time.Second):
		t.Fatal("관문이 Slack에 연결하지 않음")
	}
	stop()
	if today := time.Now().UTC().Format(time.DateOnly); today != day.Label {
		t.Fatalf("테스트 중에 날짜가 %s에서 %s로 바뀜. 다시 실행", day.Label, today)
	}

	calls := daily.Calls{DB: conn}
	expect := []reconcile.Expectation{{Bot: "gateway-github", MinRuns: 4}, {Bot: "gateway-jira", MinRuns: 1}, {Bot: "gateway-slack", MinRuns: 3}}
	if report, errs := reconcile.Collect(t.Context(), day, expect, calls, spans); !report.OK() || len(errs) != 0 {
		t.Errorf("대사 문제 %+v, 오류 %v", report.Problems, errs)
	}
	var results string
	if err := conn.QueryRow(t.Context(), `SELECT string_agg(source || ' ' || result || ' ' || count, ', ' ORDER BY source, result)
		FROM gateway_receipt`).Scan(&results); err != nil {
		t.Fatal(err)
	}
	if want := "github duplicate 1, github ignored 1, github rejected_signature 1, github stored 1, jira rejected_signature 1, slack forwarded 1, slack stored 2"; results != want {
		t.Errorf("저장된 수 %q, 기대값 %q", results, want)
	}
	for typ, name := range map[string]string{"issue_comment.created": "gateway-github", "app_mention": "gateway-slack", "block_actions.adopt": "gateway-slack"} {
		var traceID, spanID []byte
		if err := conn.QueryRow(t.Context(), `SELECT decode(split_part(traceparent, '-', 2), 'hex'), decode(split_part(traceparent, '-', 3), 'hex')
			FROM inbox WHERE type = $1`, typ).Scan(&traceID, &spanID); err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
		if got := spans.spans[name][string(traceID)]; got == "" || got != string(spanID) {
			t.Errorf("%s: inbox의 traceparent %x-%x에 맞는 span이 없음", typ, traceID, spanID)
		}
	}
}

func TestRun_RequiresReceiptTable(t *testing.T) {
	_, conn, stop := startWith(t, "http://127.0.0.1:1/v1/traces", run)
	stop()
	if _, err := conn.Exec(t.Context(), "DROP TABLE gateway_receipt"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := run(ctx, slog.New(slog.DiscardHandler)); err == nil || !strings.Contains(err.Error(), "gateway_receipt") {
		t.Errorf("표가 없을 때의 오류 %v, 기대값은 gateway_receipt가 든 오류", err)
	}
	if ctx.Err() != nil {
		t.Error("표가 없는데 수신을 시작함")
	}
}
