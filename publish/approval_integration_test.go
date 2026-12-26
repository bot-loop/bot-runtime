//go:build integration

package publish

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/bot-loop/bot-runtime/dispatch"
	"github.com/bot-loop/bot-runtime/event"
	"github.com/bot-loop/bot-runtime/inbox"
	"github.com/bot-loop/bot-runtime/internal/testenv"
	"github.com/bot-loop/bot-runtime/runrecord"
)

func openOnce(t *testing.T, db string) *Once {
	t.Helper()
	o, err := OpenOnce(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(o.Close)
	return o
}

func TestOnce_OneClaims(t *testing.T) {
	db := testenv.Postgres(t, "../migrations")
	replicas := []*Once{openOnce(t, db), openOnce(t, db)}
	c := claim{key: "proposal:p1", nonce: "n1", botID: "review-bot"}
	var mu sync.Mutex
	won := 0
	var wait sync.WaitGroup
	for i := range 20 {
		wait.Go(func() {
			ref, fresh, err := replicas[i%2].Claim(t.Context(), c)
			if err != nil || ref != "" {
				t.Errorf("%q %v", ref, err)
			}
			if fresh {
				mu.Lock()
				won++
				mu.Unlock()
			}
		})
	}
	wait.Wait()
	if won != 1 {
		t.Fatalf("%d번 차지함", won)
	}
	o := replicas[0]
	// 같은 승인 문서를 다른 제안으로 쓰지 못한다.
	_, _, err := o.Claim(t.Context(), claim{key: "proposal:p2", nonce: "n1", botID: "review-bot"})
	wantRule(t, err, ruleApproval)

	if err := o.Release(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	if _, fresh, err := o.Claim(t.Context(), c); !fresh || err != nil {
		t.Fatalf("돌려놓은 자리를 차지하지 못함: %v", err)
	}
	if err := o.Sent(t.Context(), c, "900"); err != nil {
		t.Fatal(err)
	}
	if ref, fresh, err := o.Claim(t.Context(), c); ref != "900" || fresh || err != nil {
		t.Errorf("%q %v %v", ref, fresh, err)
	}
	// 올린 기록은 지우거나 바꾸지 못한다.
	if o.Release(t.Context(), c) == nil {
		t.Error("올린 기록을 지움")
	}
	if o.Sent(t.Context(), c, "901") == nil {
		t.Error("올린 기록을 바꿈")
	}
	// 승인 없는 게시는 nonce가 없어도 서로 막지 않는다.
	for _, key := range []string{"output:a", "output:b"} {
		if _, fresh, err := o.Claim(t.Context(), claim{key: key, botID: "answer-bot"}); !fresh || err != nil {
			t.Errorf("%s: %v", key, err)
		}
	}
}

func TestPublishApproved_NonceOncePostgres(t *testing.T) {
	s := reviewServer(t)
	p := reviewPublisher(t, s)
	p.Once = openOnce(t, testenv.Postgres(t, "../migrations"))
	publishNonceTwice(t, p, s)
}

func TestOpenOnce_NotMigrated(t *testing.T) {
	if o, err := OpenOnce(t.Context(), testenv.Postgres(t, "../internal/testenv/testdata/migrations")); err == nil {
		o.Close()
		t.Error("표 없이 열림")
	}
}

// 실제 inbox와 차단 목록으로 한 번 게시하고, 권한을 회수하면 게시하지 않는다.
func TestPublishOutput_Postgres(t *testing.T) {
	db := testenv.Postgres(t, "../migrations")
	store, err := inbox.Open(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	blocks, err := dispatch.OpenBlocks(t.Context(), db, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer blocks.Close()
	for _, id := range []string{"Ev1", "Ev2"} {
		e := slackEvent(id, room)
		if got, err := store.Put(t.Context(), event.Received{
			Source: e.Source, App: e.App, DedupeKey: e.DedupeKey, Tenant: e.Tenant, Type: e.Type, Body: e.Body,
		}); err != nil || got != inbox.Stored {
			t.Fatalf("%s %v", got, err)
		}
	}
	slack := serve(t, func(w http.ResponseWriter, _ request) {
		answerSlack(w, `{"ok":true,"channel":"C0ROOM","ts":"1.000001"}`)
	})
	p := publisher(t, map[string]string{"answer-bot": answerBot}, nil, slack, nil)
	p.Inbox, p.Once, p.Allow = store, openOnce(t, db), blocks.CheckApproval
	from := tasks(t, p)
	if len(from) != 2 {
		t.Fatalf("작업 %d개", len(from))
	}
	for range 2 {
		if ref, err := p.PublishOutput(t.Context(), from[0], output(t, from[0], "답")); err != nil || ref != "C0ROOM/1.000001" {
			t.Fatalf("%q %v", ref, err)
		}
	}
	if err := blocks.Block(t.Context(), "answer-bot", dispatch.ScopeUnapproved, "tester", "시험"); err != nil {
		t.Fatal(err)
	}
	_, err = p.PublishOutput(t.Context(), from[1], output(t, from[1], "답"))
	wantRule(t, err, ruleRevoked)
	if n := len(slack.posts()); n != 1 {
		t.Errorf("요청 %d개", n)
	}

	conn, err := pgx.Connect(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(t.Context()) }()
	var rows int
	if err := conn.QueryRow(t.Context(), "SELECT count(*) FROM publication WHERE sent_at IS NOT NULL").Scan(&rows); err != nil || rows != 1 {
		t.Errorf("게시 기록 %d개 %v", rows, err)
	}
}

// down은 두 번째 Claim에서만 DB가 끊긴 것처럼 답하고, 그 뒤로는 승인이 만료되게 한다.
type down struct {
	ledger
	claims atomic.Int32
	expire func()
}

func (d *down) Claim(ctx context.Context, c claim) (string, bool, error) {
	if d.claims.Add(1) == 2 {
		d.expire()
		return "", false, errors.New("DB 끊김")
	}
	return d.ledger.Claim(ctx, c)
}

// 실제 서버에서도 올린 리뷰의 id가 다음 시도로 넘어간다. 두 번째 시도는 게시 기록을 읽지 못하고 세 번째는 승인이 만료된다.
func TestPublishApproved_HeartbeatTemporal(t *testing.T) {
	c := testenv.Temporal(t)
	s := readServer(t, func(int, string) int { return http.StatusNotFound })
	p := reviewPublisher(t, s)
	var expired atomic.Bool
	p.now = func() time.Time {
		if expired.Load() {
			return time.Unix(vectorNow, 0).Add(48 * time.Hour)
		}
		return time.Unix(vectorNow, 0)
	}
	ledger := &down{ledger: p.Once, expire: func() { expired.Store(true) }}
	p.Once = ledger
	w := worker.New(c, TaskQueue, worker.Options{})
	p.Register(w)
	publish := func(ctx workflow.Context, a Approved) error {
		return workflow.ExecuteActivity(workflow.WithActivityOptions(ctx, Options()), ApprovedActivity, a).Get(ctx, nil)
	}
	w.RegisterWorkflowWithOptions(publish, workflow.RegisterOptions{Name: "publish"})
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	defer w.Stop()
	run, err := c.ExecuteWorkflow(t.Context(), client.StartWorkflowOptions{TaskQueue: TaskQueue}, "publish", approved(t))
	if err != nil {
		t.Fatal(err)
	}
	err = run.Get(t.Context(), nil)
	var app *temporal.ApplicationError
	if !errors.As(err, &app) || app.Type() != ErrTypeUnconfirmed || !strings.Contains(app.Message(), "리뷰 900") || !app.NonRetryable() {
		t.Fatal(err)
	}
	var part runrecord.Partial
	if err := app.Details(&part); err != nil || !strings.Contains(string(part.Run), `"900"`) {
		t.Errorf("기록 %s %v", part.Run, err)
	}
	if n, claims := len(s.posts()), ledger.claims.Load(); n != 1 || claims != 2 {
		t.Errorf("리뷰 %d개, 게시 기록 읽기 %d번", n, claims)
	}
}
