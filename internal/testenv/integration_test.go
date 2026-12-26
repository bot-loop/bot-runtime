//go:build integration

package testenv

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
)

func TestPostgresGivesMigratedDatabase(t *testing.T) {
	var conns []*pgx.Conn
	for range 2 {
		conn, err := pgx.Connect(t.Context(), Postgres(t, "testdata/migrations"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := conn.Close(context.Background()); err != nil {
				t.Error(err)
			}
		})
		conns = append(conns, conn)
	}
	if _, err := conns[0].Exec(t.Context(), "INSERT INTO items VALUES ('첫 DB')"); err != nil {
		t.Fatal(err)
	}
	var rows, applied int
	var superuser bool
	err := conns[1].QueryRow(t.Context(), `
SELECT (SELECT count(*) FROM items), (SELECT count(*) FROM bot_migrate.history),
       (SELECT rolsuper FROM pg_roles WHERE rolname = current_user)`).Scan(&rows, &applied, &superuser)
	if err != nil {
		t.Fatal(err)
	}
	if rows != 0 || applied != 1 || superuser {
		t.Errorf("둘째 DB의 행 %d, 적용한 파일 %d, superuser %v. 기대값 0, 1, false", rows, applied, superuser)
	}
}

func TestPostgresFailsOnBadMigration(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "0001_bad.sql"), []byte("CREATE TABLE"), 0o600); err != nil {
		t.Fatal(err)
	}
	if outcome, text := attempt(t, func(t testing.TB) { Postgres(t, dir) }); outcome != "실패" {
		t.Errorf("%s: %q, 기대값은 실패", outcome, text)
	}
}

// 네임스페이스가 나뉘어 있어 같은 워크플로 ID를 두 테스트가 함께 써도 된다.
func TestTemporalRunsWorkflow(t *testing.T) {
	for range 2 {
		c := Temporal(t)
		w := worker.New(c, "itest", worker.Options{})
		w.RegisterWorkflow(remind)
		w.RegisterActivity(remindText)
		if err := w.Start(); err != nil {
			t.Fatal(err)
		}
		defer w.Stop()
		run, err := c.ExecuteWorkflow(t.Context(), client.StartWorkflowOptions{
			ID:                       "remind",
			TaskQueue:                "itest",
			WorkflowIDReusePolicy:    enums.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
			WorkflowExecutionTimeout: 30 * time.Second,
			// 없으면 SDK가 앞 실행을 오류 없이 돌려주어 네임스페이스가 같아도 통과한다.
			WorkflowExecutionErrorWhenAlreadyStarted: true,
		}, remind, time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}
		var text string
		if err := run.Get(t.Context(), &text); err != nil {
			t.Fatal(err)
		}
		if text != "알림" {
			t.Errorf("결과 %q", text)
		}
	}
}
