//go:build integration

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/bot-loop/bot-runtime/gateway"
	"github.com/bot-loop/bot-runtime/internal/testenv"
)

// start는 환경 변수를 채워 run으로 관문을 띄우고 주소와 DB 연결을 돌려준다. 테스트가 끝나면 정상 종료하는지 확인한다.
func start(t *testing.T, run func(context.Context, *slog.Logger) error) (string, *pgx.Conn) {
	t.Helper()
	_, endpoint := newReceiver(t)
	address, conn, _ := startWith(t, endpoint, run)
	return address, conn
}

// startWith는 span을 endpoint로 보내는 관문을 띄운다. stop은 정상 종료를 시키고 한 번만 확인한다.
func startWith(t *testing.T, endpoint string, run func(context.Context, *slog.Logger) error) (address string, conn *pgx.Conn, stop func()) {
	t.Helper()
	db := testenv.Postgres(t, "../../migrations")
	u, err := url.Parse(db)
	if err != nil {
		t.Fatal(err)
	}
	setConfig(t)
	password, _ := u.User.Password()
	for key, value := range map[string]string{
		"GATEWAY_LISTEN":                 "127.0.0.1:0",
		"GATEWAY_DATABASE_PASSWORD_FILE": secretPath(t, password),
		"GATEWAY_GITHUB_REPOS":           "example-org/example-repo",
		"PGHOST":                         u.Hostname(),
		"PGPORT":                         u.Port(),
		"PGUSER":                         u.User.Username(),
		"PGDATABASE":                     strings.TrimPrefix(u.Path, "/"),
		"PGSSLMODE":                      "disable",
		tracesEndpoint:                   endpoint,
	} {
		t.Setenv(key, value)
	}
	conn, err = pgx.Connect(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })

	reader, writer := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		err := run(ctx, slog.New(slog.NewJSONHandler(writer, nil)))
		_ = writer.Close()
		done <- err
	}()
	lines := bufio.NewScanner(reader)
	var started struct{ Address string }
	if !lines.Scan() {
		cancel()
		t.Fatalf("관문이 시작하지 않음: %v", <-done)
	}
	if err := json.Unmarshal(lines.Bytes(), &started); err != nil || started.Address == "" {
		cancel()
		t.Fatalf("첫 로그 %s, 오류 %v", lines.Bytes(), err)
	}
	go func() { _, _ = io.Copy(io.Discard, reader) }()
	stop = sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("종료 오류 %v", err)
		}
	})
	t.Cleanup(stop)
	return "http://" + started.Address, conn, stop
}

func deliver(t *testing.T, address, delivery, body, secret string) (int, string) {
	t.Helper()
	return post(t, address+"/webhooks/github", body, map[string]string{
		"X-GitHub-Event":      "issue_comment",
		"X-GitHub-Delivery":   delivery,
		"X-Hub-Signature-256": gateway.Sign([]byte(secret), []byte(body)),
	})
}

func post(t *testing.T, url, body string, header map[string]string) (int, string) {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range header {
		r.Header.Set(key, value)
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close() //nolint:errcheck // 읽기 전용
	reply, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, strings.TrimSpace(string(reply))
}

func rows(t *testing.T, conn *pgx.Conn, want int) {
	t.Helper()
	var got int
	if err := conn.QueryRow(t.Context(), "SELECT count(*) FROM inbox").Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("inbox 행 %d개, 기대값 %d개", got, want)
	}
}

func TestRun_GitHubDelivery(t *testing.T) {
	address, conn := start(t, run)
	data, err := os.ReadFile("../../event/testdata/github-comment.body.json")
	if err != nil {
		t.Fatal(err)
	}
	body := string(data)
	for _, c := range []struct {
		name, delivery, body, secret string
		status                       int
		reply                        string
		rows                         int
	}{
		{"서명 틀림", "d-1", body, "other", 401, "서명이 맞지 않음", 0},
		{"허용 밖 저장소", "d-1", strings.ReplaceAll(body, "example-repo", "other"), "hook-secret", 202, "ignored: 저장소가 허용 목록에 없음", 0},
		{"처음 받음", "d-1", body, "hook-secret", 202, "stored", 1},
		{"재전송", "d-1", body, "hook-secret", 202, "duplicate", 1},
		{"jsonb가 거부하는 본문", "d-2", strings.Replace(body, "빌드 실패", `\u0000`, 1), "hook-secret", 202, "rejected_body", 2},
	} {
		status, reply := deliver(t, address, c.delivery, c.body, c.secret)
		if status != c.status || reply != c.reply {
			t.Errorf("%s: 응답 %d %q, 기대값 %d %q", c.name, status, reply, c.status, c.reply)
		}
		rows(t, conn, c.rows)
	}
}

func TestRun_StalledDatabaseIsNotAcknowledged(t *testing.T) {
	address, conn := start(t, run)
	const body = `{"repository":{"full_name":"example-org/example-repo","owner":{"login":"example-org"}}}`
	tx, err := conn.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), "LOCK TABLE inbox_dedupe IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	if status, reply := deliver(t, address, "d-1", body, "hook-secret"); status != 503 {
		t.Errorf("DB가 멈췄을 때의 응답 %d %q, 기대값 503", status, reply)
	}
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	rows(t, conn, 0)
	if status, reply := deliver(t, address, "d-1", body, "hook-secret"); status != 202 || reply != "stored" {
		t.Errorf("다시 보냈을 때의 응답 %d %q, 기대값 202 stored", status, reply)
	}
	rows(t, conn, 1)
}
