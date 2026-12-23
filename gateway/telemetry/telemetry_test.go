package telemetry_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/bot-loop/bot-approval/reqauth"
	"github.com/bot-loop/bot-record/otelrecord"
	"github.com/bot-loop/bot-record/reconcile"
	"github.com/bot-loop/bot-record/record"

	"github.com/bot-loop/bot-runtime/event"
	"github.com/bot-loop/bot-runtime/gateway"
	"github.com/bot-loop/bot-runtime/gateway/daily"
	"github.com/bot-loop/bot-runtime/gateway/github"
	"github.com/bot-loop/bot-runtime/gateway/jira"
	"github.com/bot-loop/bot-runtime/gateway/slack"
	"github.com/bot-loop/bot-runtime/gateway/slack/approvalgate"
	"github.com/bot-loop/bot-runtime/gateway/slack/slacktest"
	"github.com/bot-loop/bot-runtime/gateway/telemetry"
	"github.com/bot-loop/bot-runtime/inbox"
)

const (
	hookSecret = "hook-secret-value"
	marker     = "본문에만 있는 글 MARKER"
)

// store는 inbox처럼 판정하는 가짜 저장소다. 중복 키가 stall로 끝나면 DB가 멈춘 것처럼 기다린다.
type store struct {
	mu     sync.Mutex
	seen   map[string]bool
	stored []event.Received
}

func (s *store) Put(ctx context.Context, r event.Received) (inbox.Result, error) {
	if strings.HasSuffix(r.DedupeKey, "stall") {
		<-ctx.Done()
		return "", ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen[r.Source+r.DedupeKey] {
		return inbox.Duplicate, nil
	}
	s.seen[r.Source+r.DedupeKey] = true
	s.stored = append(s.stored, r)
	switch {
	case len(r.Body) > inbox.MaxBodyBytes:
		return inbox.RejectedSize, nil
	case bytes.Contains(r.Body, []byte(`\u0000`)):
		return inbox.RejectedBody, nil
	}
	return inbox.Stored, nil
}

// counts는 daily.Counter가 저장하려는 수를 (이름, 결과)별로 받는다.
type counts map[[2]string]int

func (c counts) Exec(_ context.Context, _ string, args ...any) (pgconn.CommandTag, error) {
	sources, results, n := args[2].([]string), args[3].([]string), args[4].([]int64)
	for i := range sources {
		c[[2]string{daily.Name(sources[i]), results[i]}] += int(n[i])
	}
	return pgconn.CommandTag{}, nil
}

// gate는 가짜 승인 게이트다. 버튼 값이 refuse로 시작하면 자기 승인으로 보고 거부한다.
type gate struct{}

func (gate) RoundTrip(r *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	answer := `{"outcome":"recorded","code":"","approvals":1,"required":2}`
	if bytes.Contains(body, []byte(`"value":"refuse`)) {
		answer = `{"outcome":"refused","code":"self_approval","approvals":0,"required":1}`
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(answer))}, nil
}

type gatewayFixture struct {
	store   *store
	spans   *tracetest.SpanRecorder
	counter *daily.Counter
	handler http.Handler
	slack   *slacktest.Conn
	stop    func() // 수신과 기록을 마친다
}

// newGateway는 어댑터 셋을 모두 붙인 관문이다. synctest 안에서 부른다.
func newGateway(t *testing.T) *gatewayFixture {
	t.Helper()
	log := slog.New(slog.DiscardHandler)
	f := &gatewayFixture{store: &store{seen: map[string]bool{}}, spans: tracetest.NewSpanRecorder(), counter: daily.NewCounter()}
	recorder := telemetry.New(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(f.spans)).Tracer("test"), f.counter, log)
	gh, err := github.Webhook([]byte(hookSecret), []string{"example-org/example-repo"})
	if err != nil {
		t.Fatal(err)
	}
	ji, err := jira.Webhook([]byte(hookSecret), "example.atlassian.net", []string{"DEMO"})
	if err != nil {
		t.Fatal(err)
	}
	gh.Recorder, ji.Recorder = recorder, recorder
	server, err := gateway.NewServer(f.store, log, gh, ji)
	if err != nil {
		t.Fatal(err)
	}
	f.handler = server.Handler
	fake := slacktest.New(t)
	app, err := slack.New([]byte(slacktest.Token), fake.Client)
	if err != nil {
		t.Fatal(err)
	}
	app.Recorder = recorder
	key, err := reqauth.ParseKey(strings.Repeat("0b", 32))
	if err != nil {
		t.Fatal(err)
	}
	gate := &approvalgate.Config{URL: "https://approval.example.com", Key: key, Transport: gate{}}
	if app.Interactive, err = slack.NewInteractive(gate, []string{"adopt"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); app.Run(ctx, f.store, log) }()
	f.slack = <-fake.Conns
	f.stop = func() {
		t.Helper()
		cancel()
		<-done
		if err := recorder.Close(t.Context()); err != nil {
			t.Error(err)
		}
	}
	return f
}

func (f *gatewayFixture) post(source string, body io.Reader, header map[string]string) int {
	r := httptest.NewRequest(http.MethodPost, "/webhooks/"+source, body)
	for key, value := range header {
		r.Header.Set(key, value)
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w.Code
}

func (f *gatewayFixture) github(body, delivery, secret string) int {
	return f.post("github", strings.NewReader(body), map[string]string{
		"X-GitHub-Event": "issue_comment", "X-GitHub-Delivery": delivery,
		"X-Hub-Signature-256": gateway.Sign([]byte(secret), []byte(body)),
	})
}

func (f *gatewayFixture) jira(body, id, secret string) int {
	return f.post("jira", strings.NewReader(body), map[string]string{
		"X-Atlassian-Webhook-Identifier": id, "X-Hub-Signature": gateway.Sign([]byte(secret), []byte(body)),
	})
}

func githubBody(repo, text string) string {
	return fmt.Sprintf(`{"action":"created","repository":{"full_name":%q,"owner":{"login":"example-org"}},"comment":{"body":"%s"}}`, repo, text)
}

func jiraBody(event, project, text string) string {
	return fmt.Sprintf(`{"webhookEvent":%q,"issue":{"fields":{"project":{"key":%q},"summary":"%s"}}}`, event, project, text)
}

func slackBody(id, text string) string {
	return fmt.Sprintf(`{"token":"legacy-verification-token","team_id":"T0","api_app_id":"A0EXAMPLE","event_id":%q,"event":{"type":"app_mention","text":"%s"}}`, id, text)
}

// click은 U0CLICK이 버튼을 누른 payload다.
func click(actionID, value, ts string) string {
	return fmt.Sprintf(`{"type":"block_actions","api_app_id":"A0EXAMPLE","team":{"id":"T0"},"user":{"id":"U0CLICK","username":"clicker"},`+
		`"response_url":"https://hooks.slack.com/actions/T0/1/secretresponse","actions":[{"action_id":%q,"value":"%s","action_ts":%q}]}`,
		actionID, value, ts)
}

func envelope(typ, id, payload string) string {
	return fmt.Sprintf(`{"type":%q,"envelope_id":%q,"payload":%s}`, typ, id, payload)
}

func attributes(span sdktrace.ReadOnlySpan) map[string]attribute.Value {
	m := map[string]attribute.Value{}
	for _, a := range span.Attributes() {
		m[string(a.Key)] = a.Value
	}
	return m
}

// 받은 것마다 결과 하나로 세고 span 하나를 남긴다. 결과의 합, 받은 수, span 수가 모두 같아야 대사가 맞는다.
func TestReceipts_SumEqualsReceived(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newGateway(t)
		const repo = "example-org/example-repo"
		want, received := counts{}, 0
		expect := func(source string, result daily.Result) {
			want[[2]string{daily.Name(source), string(result)}]++
			received++
		}
		web := func(source string, result daily.Result, status, got int) {
			t.Helper()
			if got != status {
				t.Errorf("%s %s의 응답 %d, 기대값 %d", source, result, got, status)
			}
			expect(source, result)
		}
		web("github", daily.Stored, 202, f.github(githubBody(repo, marker), "d-1", hookSecret))
		web("github", daily.Duplicate, 202, f.github(githubBody(repo, marker), "d-1", hookSecret))
		web("github", daily.RejectedSignature, 401, f.github(githubBody(repo, marker), "d-2", "other"))
		web("github", daily.RejectedSize, 413, f.github(strings.Repeat(" ", inbox.MaxBodyBytes+1), "d-3", hookSecret))
		web("github", daily.RejectedBody, 202, f.github(githubBody(repo, `\u0000`), "d-4", hookSecret))
		web("github", daily.Ignored, 202, f.github(githubBody("example-org/other", marker), "d-5", hookSecret))
		web("github", daily.Error, 503, f.github(githubBody(repo, marker), "d-stall", hookSecret))
		web("github", daily.Error, 400, f.github(marker, "d-6", hookSecret))
		web("jira", daily.Stored, 200, f.jira(jiraBody("jira:issue_created", "DEMO", marker), "i-1", hookSecret))
		web("jira", daily.Duplicate, 200, f.jira(jiraBody("jira:issue_created", "DEMO", marker), "i-1", hookSecret))
		web("jira", daily.RejectedSignature, 401, f.jira(jiraBody("jira:issue_created", "DEMO", marker), "i-2", "other"))
		web("jira", daily.Ignored, 200, f.jira(jiraBody("jira:issue_created", "OTHER", marker), "i-3", hookSecret))
		web("jira", daily.Error, 408, f.post("jira", iotest.ErrReader(io.ErrUnexpectedEOF), nil))

		send := func(result daily.Result, acked bool, message string) {
			t.Helper()
			f.slack.Send(t, message)
			if id := f.slack.Ack(3 * time.Second); (id == "e-1") != acked {
				t.Errorf("slack %s의 ack %q, 기대값은 ack %v", result, id, acked)
			}
			expect("slack", result)
		}
		send(daily.Stored, true, envelope("events_api", "e-1", slackBody("Ev1", marker)))
		send(daily.Duplicate, true, envelope("events_api", "e-1", slackBody("Ev1", marker)))
		send(daily.RejectedBody, true, envelope("events_api", "e-1", slackBody("Ev2", `\u0000`)))
		send(daily.RejectedSize, true, envelope("events_api", "e-1", slackBody("Ev3", strings.Repeat("a", inbox.MaxBodyBytes))))
		send(daily.Error, false, envelope("events_api", "e-1", slackBody("Ev-stall", marker)))
		send(daily.Error, false, envelope("events_api", "e-1", `"`+marker+`"`))
		send(daily.Error, false, envelope("slash_commands", "e-1", `{}`))

		send(daily.Stored, true, envelope("interactive", "e-1", click("adopt", marker, "1.1")))
		send(daily.Duplicate, true, envelope("interactive", "e-1", click("adopt", marker, "1.1")))
		send(daily.RejectedBody, true, envelope("interactive", "e-1", click("adopt", `\u0000`, "1.2")))
		send(daily.RejectedSize, true, envelope("interactive", "e-1", click("adopt", strings.Repeat("a", inbox.MaxBodyBytes), "1.3")))
		send(daily.Error, false, envelope("interactive", "e-1", click("adopt", marker, "stall")))
		send(daily.Forwarded, true, envelope("interactive", "e-1", click("approval.approve", marker, "1.4")))
		send(daily.Forwarded, true, envelope("interactive", "e-1", click("approval.reject", marker, "1.5")))
		send(daily.Error, false, envelope("interactive", "e-1", click("approval.approve", "refuse", "1.6")))
		send(daily.Error, false, envelope("interactive", "e-1", click("deploy_now", marker, "1.7")))
		send(daily.Error, false, envelope("interactive", "e-1", `{}`))
		send(daily.Error, false, marker)
		f.stop()

		got := counts{}
		if err := f.counter.Flush(t.Context(), got); err != nil {
			t.Fatal(err)
		}
		if !maps.Equal(got, want) {
			t.Errorf("센 수 %v\n기대값 %v", got, want)
		}
		calls, sum := map[string]int{}, 0
		for k, n := range got {
			calls[k[0]] += n
			sum += n
		}
		if sum != received {
			t.Errorf("결과의 합 %d, 받은 수 %d", sum, received)
		}
		traces, results := map[string]int{}, counts{}
		ids := map[string]bool{}
		for _, span := range f.spans.Ended() {
			a := attributes(span)
			traces[a["langfuse.trace.name"].AsString()]++
			results[[2]string{daily.Name(a["bot.gateway.source"].AsString()), a["bot.gateway.result"].AsString()}]++
			ids[span.SpanContext().TraceID().String()] = true
			if failed := a["bot.gateway.result"].AsString() == "error"; failed != (span.Status().Code == codes.Error) {
				t.Errorf("결과 %s의 상태 %v", a["bot.gateway.result"].AsString(), span.Status())
			}
		}
		if !maps.Equal(results, want) || len(ids) != received {
			t.Errorf("span의 결과 %v, trace %d개\n기대값 %v, %d개", results, len(ids), want, received)
		}
		expected := []reconcile.Expectation{{Bot: "gateway-slack"}, {Bot: "gateway-github"}, {Bot: "gateway-jira"}}
		if report := reconcile.Run("2000-01-01", expected, calls, traces); !report.OK() {
			t.Errorf("대사 문제 %+v", report.Problems)
		}
	})
}

// 본문의 글과 비밀값을 넣을 수 있는 자리마다 넣고 span 전체를 찾는다.
func TestSpan_NoBodyOrToken(t *testing.T) {
	const leaked = "xoxb-LEAKED-token"
	synctest.Test(t, func(t *testing.T) {
		f := newGateway(t)
		f.github(githubBody("example-org/example-repo", marker), marker, hookSecret)
		f.github(githubBody("example-org/example-repo", marker), "d-1", "other")
		f.jira(jiraBody(marker, "DEMO", marker), "i-1", hookSecret)
		f.jira(jiraBody(leaked, "DEMO", marker), "i-2", hookSecret)
		f.jira(jiraBody(leaked, "OTHER", marker), "i-stall", hookSecret)
		text, err := json.Marshal(map[string]any{
			"token": "legacy-verification-token", "team_id": marker, "api_app_id": leaked, "event_id": marker,
			"event": map[string]string{"type": marker, "channel_type": leaked, "text": marker},
		})
		if err != nil {
			t.Fatal(err)
		}
		f.slack.SendEvent(t, "e-1", string(text))
		f.slack.SendEvent(t, "e-2", slackBody("Ev1", marker))
		f.slack.Ack(time.Second)
		f.slack.Ack(time.Second)
		for _, payload := range []string{
			click("adopt", marker, "1.1"),
			click("adopt", marker, "stall"),
			click("approval.approve", marker, "1.2"),
			click("approval.reject", "refuse "+marker, "1.3"),
			strings.Replace(click("approval.approve", marker, "1.4"), "A0EXAMPLE", leaked, 1),
			click("deploy_LEAKED", marker, "1.5"),
		} {
			f.slack.Send(t, envelope("interactive", "e-3", payload))
			f.slack.Ack(3 * time.Second)
		}
		f.stop()

		allowed := []string{"langfuse.trace.name", "bot.gateway.source", "bot.gateway.app", "bot.gateway.type",
			"bot.gateway.result", "bot.event_id", "bot.latency_ms"}
		spans := f.spans.Ended()
		if len(spans) != 13 {
			t.Fatalf("span %d개, 기대값 13개", len(spans))
		}
		for _, span := range spans {
			if len(span.Events()) != 0 || len(span.Links()) != 0 {
				t.Errorf("%s에 이벤트 %v, 링크 %v", span.Name(), span.Events(), span.Links())
			}
			all := span.Name() + span.Status().Description
			for key, value := range attributes(span) {
				if !slices.Contains(allowed, key) {
					t.Errorf("%s에 허용하지 않은 속성 %s", span.Name(), key)
				}
				all += "\n" + key + "=" + value.String()
			}
			for _, secret := range []string{"MARKER", "본문", "LEAKED", "legacy-verification-token", hookSecret,
				slacktest.Token, slacktest.Ticket, "sha256=", "example-org",
				"U0CLICK", "clicker", "hooks.slack.com", "secretresponse"} {
				if strings.Contains(all, secret) {
					t.Errorf("span에 %q가 있음:\n%s", secret, all)
				}
			}
		}
	})
}

// 출처가 보낸 골든 본문으로 만든 span의 이름, 속성, 시각과 inbox로 넘긴 traceparent를 본다.
func TestSpan_GoldenAttributes(t *testing.T) {
	read := func(name string) string {
		data, err := os.ReadFile("../../event/testdata/" + name + ".body.json")
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(data))
	}
	const outside = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
	synctest.Test(t, func(t *testing.T) {
		f := newGateway(t)
		started := time.Now()
		githubBody, jiraBody := read("github-comment"), read("jira-created")
		f.post("github", strings.NewReader(githubBody), map[string]string{
			"X-GitHub-Event": "issue_comment", "X-GitHub-Delivery": "72d3162e-cc78-11e3-81ab-4c9367dc0958", "Traceparent": outside,
			"X-Hub-Signature-256": gateway.Sign([]byte(hookSecret), []byte(githubBody)),
		})
		f.jira(jiraBody, "id-1", hookSecret)
		f.slack.SendEvent(t, "e-1", read("slack-mention"))
		f.slack.Ack(time.Second)
		f.slack.Send(t, envelope("interactive", "e-2", click("adopt", "", "1.1")))
		f.slack.Ack(time.Second)
		f.slack.SendEvent(t, "e-3", slackBody("Ev-stall", ""))
		f.slack.Ack(3 * time.Second)
		f.slack.Send(t, envelope("interactive", "e-4", click("approval.approve", "", "1.2")))
		f.slack.Ack(time.Second)
		f.stop()

		str, spans := attribute.StringValue, f.spans.Ended()
		clickKey := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte("A0EXAMPLE:T0:U0CLICK:adopt:1.1")))
		want := []map[string]attribute.Value{
			{"bot.gateway.source": str("github"), "bot.gateway.type": str("issue_comment.created"), "bot.event_id": str("72d3162e-cc78-11e3-81ab-4c9367dc0958"),
				"bot.gateway.result": str("stored"), "bot.latency_ms": attribute.Int64Value(0), "langfuse.trace.name": str("gateway-github")},
			{"bot.gateway.source": str("jira"), "bot.gateway.type": str("jira:issue_created"), "bot.event_id": str("id-1"),
				"bot.gateway.result": str("stored"), "bot.latency_ms": attribute.Int64Value(0), "langfuse.trace.name": str("gateway-jira")},
			{"bot.gateway.source": str("slack"), "bot.gateway.app": str("A0EXAMPLE"), "bot.gateway.type": str("app_mention"), "bot.event_id": str("A0EXAMPLE:Ev0EXAMPLE"),
				"bot.gateway.result": str("stored"), "bot.latency_ms": attribute.Int64Value(0), "langfuse.trace.name": str("gateway-slack")},
			{"bot.gateway.source": str("slack"), "bot.gateway.app": str("A0EXAMPLE"), "bot.gateway.type": str("block_actions.adopt"), "bot.event_id": str(clickKey),
				"bot.gateway.result": str("stored"), "bot.latency_ms": attribute.Int64Value(0), "langfuse.trace.name": str("gateway-slack")},
			{"bot.gateway.source": str("slack"), "bot.gateway.app": str("A0EXAMPLE"), "bot.gateway.type": str("app_mention"), "bot.event_id": str("A0EXAMPLE:Ev-stall"),
				"bot.gateway.result": str("error"), "bot.latency_ms": attribute.Int64Value(2000), "langfuse.trace.name": str("gateway-slack")},
			{"bot.gateway.source": str("slack"), "bot.gateway.app": str("A0EXAMPLE"), "bot.gateway.type": str("block_actions.approval.approve"),
				"bot.gateway.result": str("forwarded"), "bot.latency_ms": attribute.Int64Value(0), "langfuse.trace.name": str("gateway-slack")},
		}
		if len(spans) != len(want) || len(f.store.stored) != 4 {
			t.Fatalf("span %d개, 저장 %d개", len(spans), len(f.store.stored))
		}
		for i, span := range spans {
			got := attributes(span)
			if !maps.Equal(got, want[i]) {
				t.Errorf("속성 %v\n기대값 %v", got, want[i])
			}
			if name := "gateway.receive " + want[i]["bot.gateway.source"].AsString(); span.Name() != name || span.Parent().IsValid() {
				t.Errorf("이름 %q, 부모 %v. 기대값 %q, 부모 없음", span.Name(), span.Parent(), name)
			}
			if span.StartTime().Before(started) || span.EndTime().Sub(span.StartTime()).Milliseconds() != got["bot.latency_ms"].AsInt64() {
				t.Errorf("시작 %v, 끝 %v, 지연 %v", span.StartTime(), span.EndTime(), got["bot.latency_ms"].AsInt64())
			}
			if i < len(f.store.stored) {
				if parent, sc := f.store.stored[i].TraceParent, span.SpanContext(); parent != otelrecord.TraceParent(sc) || parent == "" || strings.Contains(outside, sc.TraceID().String()) {
					t.Errorf("inbox로 넘긴 traceparent %q, span %s", parent, otelrecord.TraceParent(sc))
				}
			}
			checkRecordSchema(t, span)
		}
	})
}

// checkRecordSchema는 langfuse 이름을 뺀 속성을 bot-record의 검사에 단계로 넣는다.
func checkRecordSchema(t *testing.T, span sdktrace.ReadOnlySpan) {
	t.Helper()
	step := record.Span{}
	for key, value := range attributes(span) {
		if key != "langfuse.trace.name" {
			step[key] = value.AsInterface()
		}
	}
	run := record.Run{
		Start: span.StartTime(), End: span.EndTime(),
		Attrs: record.Span{record.BotID: "test", record.BotVersion: "test", record.Trigger: "human", record.TaskKey: "test",
			record.ExecutionStatus: "success", record.DataScope: "internal"},
		Steps: []record.Step{{Name: span.Name(), Start: span.StartTime(), End: span.EndTime(), Attrs: step}},
	}
	if err := run.Validate(nil); err != nil {
		t.Errorf("bot-record 검사: %v", err)
	}
}

// blocked는 수신기가 멈춰 대기열이 찬 내보내기다.
type blocked struct {
	*tracetest.SpanRecorder
	release chan struct{}
}

func (b blocked) OnEnd(s sdktrace.ReadOnlySpan) { <-b.release; b.SpanRecorder.OnEnd(s) }

// 내보내기가 멈춰도 응답하는 쪽은 기다리지 않고, 버린 span도 수에는 남아 대사에서 드러난다.
func TestEnd_DoesNotWaitForExport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		export := blocked{tracetest.NewSpanRecorder(), make(chan struct{})}
		var logs bytes.Buffer
		counter := daily.NewCounter()
		r := telemetry.New(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(export)).Tracer("test"), counter, slog.New(slog.NewTextHandler(&logs, nil)))
		const n = 3000
		at := time.Now()
		time.Sleep(time.Second) // 저장할 자리를 기다린 시간
		for range n {
			r.Begin(event.SourceSlack, at).End(daily.Stored)
		}
		if !strings.Contains(logs.String(), "span 대기열이 차서 버림") {
			t.Error("버린 span의 로그가 없음")
		}
		got := counts{}
		if err := counter.Flush(t.Context(), got); err != nil || got[[2]string{"gateway-slack", "stored"}] != n {
			t.Errorf("센 수 %v, 오류 %v, 기대값 %d", got, err, n)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := r.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("멈춘 내보내기의 Close 오류 %v, 기대값은 기한 초과", err)
		}
		close(export.release)
		synctest.Wait()
		if kept := len(export.Ended()); kept < 2048 || kept >= n {
			t.Errorf("다시 풀린 뒤 끝낸 span %d개, 기대값은 대기열만큼", kept)
		}
		for _, span := range export.Ended() {
			if !span.StartTime().Equal(at) || !span.EndTime().Equal(at.Add(time.Second)) {
				t.Fatalf("시작 %v, 끝 %v. 기대값은 받은 시각과 응답한 시각", span.StartTime(), span.EndTime())
			}
		}
	})
}

// dayCounts는 daily.Counter가 저장하려는 수를 날짜별로 받는다.
type dayCounts map[string]int64

func (c dayCounts) Exec(_ context.Context, _ string, args ...any) (pgconn.CommandTag, error) {
	days, n := args[1].([]string), args[4].([]int64)
	for i := range days {
		c[days[i]] += n[i]
	}
	return pgconn.CommandTag{}, nil
}

// 자정 전에 받아 자정 뒤에 끝난 요청은 span이 시작한 날에 센다. 두 날짜가 갈리면 이틀 모두 대사가 어긋난다.
func TestReceipt_CountsOnReceivedDay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // 가짜 시계는 2000-01-01T00:00:00Z에서 시작한다
		f := newGateway(t)
		time.Sleep(24*time.Hour - time.Second)
		received := time.Now()
		if code := f.github(githubBody("example-org/example-repo", marker), "d-stall", hookSecret); code != http.StatusServiceUnavailable {
			t.Errorf("응답 %d, 기대값 503", code)
		}
		f.stop()

		got := dayCounts{}
		if err := f.counter.Flush(t.Context(), got); err != nil {
			t.Fatal(err)
		}
		if want := (dayCounts{"2000-01-01": 1}); !maps.Equal(got, want) {
			t.Errorf("날짜별로 센 수 %v, 기대값 %v", got, want)
		}
		spans := f.spans.Ended()
		if len(spans) != 1 {
			t.Fatalf("span %d개, 기대값 1개", len(spans))
		}
		if start, end := spans[0].StartTime(), spans[0].EndTime(); !start.Equal(received) || end.UTC().Format(time.DateOnly) != "2000-01-02" {
			t.Errorf("span 시작 %v, 끝 %v. 기대값은 %v에 시작해 다음 날 끝남", start, end, received)
		}
	})
}

// 저장할 자리가 모두 찼을 때 온 envelope의 span은 자리가 났을 때가 아니라 받은 때 시작한다.
func TestReceipt_IncludesSlotWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const inFlight = 16 // slack의 maxInFlight
		f := newGateway(t)
		for i := range inFlight {
			f.slack.SendEvent(t, fmt.Sprint("e-", i), slackBody("Ev-stall", marker)) // 2초 뒤에 자리를 비운다
		}
		time.Sleep(time.Second)
		received := time.Now()
		f.slack.SendEvent(t, "e-wait", slackBody("Ev-wait", marker))
		if id := f.slack.Ack(3 * time.Second); id != "e-wait" {
			t.Errorf("ack %q, 기대값 e-wait", id)
		}
		f.stop()

		spans := f.spans.Ended()
		if len(spans) != inFlight+1 {
			t.Fatalf("span %d개, 기대값 %d개", len(spans), inFlight+1)
		}
		i := slices.IndexFunc(spans, func(s sdktrace.ReadOnlySpan) bool {
			return attributes(s)["bot.event_id"].AsString() == "A0EXAMPLE:Ev-wait"
		})
		if i < 0 {
			t.Fatal("기다린 envelope의 span이 없음")
		}
		if start, latency := spans[i].StartTime(), attributes(spans[i])["bot.latency_ms"].AsInt64(); !start.Equal(received) || latency != 1000 {
			t.Errorf("span 시작 %v, 지연 %dms. 기대값 %v, 1000ms", start, latency, received)
		}
	})
}
