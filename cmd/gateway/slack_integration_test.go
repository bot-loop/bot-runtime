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
	"testing"
	"time"

	"github.com/bot-loop/bot-approval/reqauth"
	"github.com/bot-loop/bot-approval/slackcb"

	"github.com/bot-loop/bot-runtime/gateway/slack"
	"github.com/bot-loop/bot-runtime/gateway/slack/approvalgate"
	"github.com/bot-loop/bot-runtime/gateway/slack/slacktest"
	"github.com/bot-loop/bot-runtime/inbox"
)

func TestRun_SlackEvents(t *testing.T) {
	fake := slacktest.New(t)
	_, db := start(t, func(ctx context.Context, log *slog.Logger) error {
		cfg, err := loadConfig()
		if err != nil {
			return err
		}
		app, err := slack.New([]byte(slacktest.Token), fake.Client)
		if err != nil {
			return err
		}
		cfg.slack = []slackApp{{app, "chat"}}
		return serve(ctx, log, cfg)
	})
	connect := func() *slacktest.Conn {
		t.Helper()
		select {
		case c := <-fake.Conns:
			return c
		case <-time.After(10 * time.Second):
			t.Fatal("관문이 연결하지 않음")
			return nil
		}
	}
	data, err := os.ReadFile("../../event/testdata/slack-mention.body.json")
	if err != nil {
		t.Fatal(err)
	}
	event := func(id string) string { return strings.Replace(string(data), "Ev0EXAMPLE", id, 1) }
	c := connect()
	send := func(envelope, body, ack string, want int) {
		t.Helper()
		c.SendEvent(t, envelope, body)
		if got := c.Ack(4 * time.Second); got != ack {
			t.Errorf("%s: ack %q, 기대값 %q", envelope, got, ack)
		}
		rows(t, db, want)
	}
	send("e-1", event("Ev1"), "e-1", 1)
	send("e-1-retry", event("Ev1"), "e-1-retry", 1)
	send("e-null", strings.Replace(event("Ev2"), "배포", `\u0000`, 1), "e-null", 2)
	send("e-large", strings.Replace(event("Ev3"), "배포", strings.Repeat("a", inbox.MaxBodyBytes), 1), "e-large", 3)

	tx, err := db.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), "LOCK TABLE inbox_dedupe IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	send("e-stalled", event("Ev4"), "", 3)
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	send("e-stalled-retry", event("Ev4"), "e-stalled-retry", 4)

	c.Drop()
	c = connect()
	send("e-reconnected", event("Ev5"), "e-reconnected", 5)

	var states string
	if err := db.QueryRow(t.Context(), "SELECT string_agg(state, ' ' ORDER BY id) FROM inbox").Scan(&states); err != nil {
		t.Fatal(err)
	}
	if want := "stored rejected_body rejected_size stored stored"; states != want {
		t.Errorf("행의 상태 %q, 기대값 %q", states, want)
	}
}

// 승인 버튼은 승인 게이트로만, 기록 버튼은 inbox로만 간다.
func TestRun_SlackButtons(t *testing.T) {
	key, err := reqauth.ParseKey(strings.Repeat("0b", 32))
	if err != nil {
		t.Fatal(err)
	}
	clicks := make(chan slackcb.Click, 4)
	replies := make(chan int, 4)
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		if caller, err := reqauth.Verify(map[string][]reqauth.Key{"runtime": {key}}, r, body, time.Now()); err != nil || caller != "runtime" {
			t.Errorf("호출자 %q, 서명 확인 %v", caller, err)
		}
		click, err := slackcb.ParseInteraction(body)
		if err != nil {
			t.Error(err)
		}
		clicks <- click
		w.WriteHeader(<-replies)
		_, _ = io.WriteString(w, `{"outcome":"recorded","code":"","approvals":1,"required":2}`)
	}))
	defer gate.Close()
	interactive, err := slack.NewInteractive(&approvalgate.Config{URL: gate.URL, Key: key}, []string{"adopt"})
	if err != nil {
		t.Fatal(err)
	}
	fake := slacktest.New(t)
	_, db := start(t, func(ctx context.Context, log *slog.Logger) error {
		cfg, err := loadConfig()
		if err != nil {
			return err
		}
		app, err := slack.New([]byte(slacktest.Token), fake.Client)
		if err != nil {
			return err
		}
		app.Interactive = interactive
		cfg.slack = []slackApp{{app, "approval"}}
		return serve(ctx, log, cfg)
	})
	var c *slacktest.Conn
	select {
	case c = <-fake.Conns:
	case <-time.After(10 * time.Second):
		t.Fatal("관문이 연결하지 않음")
	}
	press := func(envelope, action, ack string, want int) {
		t.Helper()
		c.Send(t, fmt.Sprintf(`{"type":"interactive","envelope_id":%q,"payload":{"type":"block_actions","api_app_id":"A0EXAMPLE",`+
			`"team":{"id":"T0"},"user":{"id":"U0CLICK"},"actions":[{"action_id":%q,"value":"%s:prop-0001","action_ts":"1800000000.000100"}]}}`,
			envelope, action, strings.Repeat("ab", 32)))
		if got := c.Ack(4 * time.Second); got != ack {
			t.Errorf("%s: ack %q, 기대값 %q", envelope, got, ack)
		}
		rows(t, db, want)
	}
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusOK} {
		replies <- status
		ack := ""
		if status == http.StatusOK {
			ack = "e-approve"
		}
		press("e-approve", "approval.approve", ack, 0)
		if got := <-clicks; got.UserID != "U0CLICK" || got.ProposalID != "prop-0001" {
			t.Errorf("게이트가 받은 클릭 %+v", got)
		}
	}
	press("e-unknown", "deploy_now", "", 0)
	press("e-adopt", "adopt", "e-adopt", 1)
	press("e-adopt-retry", "adopt", "e-adopt-retry", 1)
	if len(clicks) != 0 {
		t.Errorf("승인 버튼이 아닌 클릭 %d개가 게이트로 감", len(clicks))
	}
	var typ, user string
	if err := db.QueryRow(t.Context(), "SELECT type, body->'user'->>'id' FROM inbox").Scan(&typ, &user); err != nil {
		t.Fatal(err)
	}
	if typ != "block_actions.adopt" || user != "U0CLICK" {
		t.Errorf("저장한 type %q, 누른 사람 %q", typ, user)
	}
}
