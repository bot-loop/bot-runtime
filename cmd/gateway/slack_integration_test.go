//go:build integration

package main

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bot-loop/bot-runtime/gateway/slack"
	"github.com/bot-loop/bot-runtime/gateway/slack/slacktest"
	"github.com/bot-loop/bot-runtime/inbox"
)

// runWith는 토큰 파일 대신 가짜 Slack에 붙는 앱 하나로 관문을 띄운다.
func runWith(fake *slacktest.Slack) func(context.Context, *slog.Logger) error {
	return func(ctx context.Context, log *slog.Logger) error {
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
	}
}

func TestRun_SlackEvents(t *testing.T) {
	fake := slacktest.New(t)
	_, db := start(t, runWith(fake))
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
