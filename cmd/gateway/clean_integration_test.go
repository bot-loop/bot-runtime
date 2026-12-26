//go:build integration

package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// runCleaning은 정리 주기만 줄인 run이다. 로그를 out에도 쓴다.
func runCleaning(every time.Duration, out *lockedBuffer) func(context.Context, *slog.Logger) error {
	return func(ctx context.Context, log *slog.Logger) error {
		cfg, err := loadConfig()
		if err != nil {
			return err
		}
		cfg.cleanEvery = every
		return serve(ctx, slog.New(slog.NewMultiHandler(log.Handler(), slog.NewTextHandler(out, nil))), cfg)
	}
}

// addOldPartition은 days일 전의 파티션을 만든다. unread면 아무도 읽지 않은 행을 함께 넣는다.
func addOldPartition(t *testing.T, conn *pgx.Conn, days int, unread bool) (day string) {
	t.Helper()
	at := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -days)
	sql := fmt.Sprintf("CREATE TABLE inbox_%s PARTITION OF inbox FOR VALUES FROM ('%s 00:00:00+00') TO ('%s 00:00:00+00');",
		at.Format("20060102"), at.Format(time.DateOnly), at.AddDate(0, 0, 1).Format(time.DateOnly))
	if unread {
		sql += fmt.Sprintf(`INSERT INTO inbox (source, dedupe_key, received_at, state, tenant, type, body_role, body_origin, body)
			VALUES ('github', 'old', '%s 12:00:00+00', 'stored', 'example-org', 'ping', 'user', 'external', '{}');`, at.Format(time.DateOnly))
	}
	// 인자가 없는 simple query 하나라 정리가 행이 들어가기 전의 파티션을 보지 못한다.
	if _, err := conn.PgConn().Exec(t.Context(), sql).ReadAll(); err != nil {
		t.Fatal(err)
	}
	return at.Format(time.DateOnly)
}

func hasPartition(t *testing.T, conn *pgx.Conn, day string) bool {
	t.Helper()
	var ok bool
	if err := conn.QueryRow(t.Context(), "SELECT to_regclass('inbox_' || $1) IS NOT NULL", strings.ReplaceAll(day, "-", "")).Scan(&ok); err != nil {
		t.Fatal(err)
	}
	return ok
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("10초 안에 되지 않음: %s", what)
		}
	}
}

func TestRun_CleansInboxPeriodically(t *testing.T) {
	var log lockedBuffer
	_, conn := start(t, runCleaning(50*time.Millisecond, &log))
	// 앞 파티션이 지워진 뒤에 다음 것을 만들므로 한 번만 정리하면 끝나지 않는다.
	for _, days := range []int{40, 35} {
		day := addOldPartition(t, conn, days, false)
		eventually(t, day+" 파티션 지우기", func() bool { return !hasPartition(t, conn, day) })
	}
	tomorrow := time.Now().UTC().AddDate(0, 0, 1).Format(time.DateOnly)
	if !hasPartition(t, conn, tomorrow) {
		t.Errorf("다음 날 %s 파티션을 만들지 않음", tomorrow)
	}

	day := addOldPartition(t, conn, 38, true)
	alarm := "day=" + day + ` consumers="[dispatcher ontology]"`
	eventually(t, "막힌 파티션의 경보 로그 두 번", func() bool { return strings.Count(log.String(), alarm) >= 2 })
	if !hasPartition(t, conn, day) {
		t.Error("읽지 않은 행이 있는 파티션을 지움")
	}
}

// 정리가 멈춰 있어도 수신과 종료는 된다.
func TestRun_StuckCleanDoesNotHoldUpReceiving(t *testing.T) {
	var log lockedBuffer
	_, endpoint := newReceiver(t)
	address, conn, stop := startWith(t, endpoint, runCleaning(50*time.Millisecond, &log))
	eventually(t, "첫 정리", func() bool { return strings.Contains(log.String(), "inbox 정리") })
	// 정리만 쓰는 함수를 끝나지 않게 바꾼다.
	if _, err := conn.Exec(t.Context(), `CREATE OR REPLACE FUNCTION inbox_delete_expired_keys() RETURNS bigint
		LANGUAGE sql AS 'SELECT 0::bigint FROM pg_sleep(600)'`); err != nil {
		t.Fatal(err)
	}
	eventually(t, "정리가 멈춤", func() bool {
		var n int
		if err := conn.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event = 'PgSleep'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	})
	const body = `{"repository":{"full_name":"example-org/example-repo","owner":{"login":"example-org"}}}`
	if status, reply := deliver(t, address, "d-1", body, "hook-secret"); status != 202 || reply != "stored" {
		t.Errorf("정리하는 동안의 응답 %d %q, 기대값 202 stored", status, reply)
	}
	began := time.Now()
	stop()
	if took := time.Since(began); took > 10*time.Second {
		t.Errorf("종료에 %s 걸림. 정리가 끝나기를 기다림", took)
	}
}
