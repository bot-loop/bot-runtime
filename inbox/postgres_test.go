//go:build integration

package inbox

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// server는 컨테이너의 superuser 접속 URL이다.
var server *url.URL

func TestMain(m *testing.M) { os.Exit(run(m)) }

func run(m *testing.M) int {
	password := rand.Text()
	out, err := exec.Command("docker", "run", "-d", "-p", "127.0.0.1::5432", "--tmpfs", "/var/lib/postgresql",
		"-e", "POSTGRES_PASSWORD="+password, "postgres:18").Output()
	if err != nil {
		return failed("컨테이너 시작", err)
	}
	id := strings.TrimSpace(string(out))
	defer func() {
		if out, err := exec.Command("docker", "rm", "-f", "-v", id).CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "컨테이너 %s를 지우지 못함: %v\n%s", id, err, out)
		}
	}()
	address, err := exec.Command("docker", "port", id, "5432/tcp").Output()
	if err != nil {
		return failed("컨테이너 포트 확인", err)
	}
	server = &url.URL{Scheme: "postgres", User: url.UserPassword("postgres", password),
		Host: strings.TrimSpace(string(address)), Path: "/postgres", RawQuery: "sslmode=disable"}
	if err := prepare(); err != nil {
		return failed("Postgres 준비", err)
	}
	return m.Run()
}

func failed(step string, err error) int {
	if exit, ok := err.(*exec.ExitError); ok {
		err = fmt.Errorf("%w: %s", err, exit.Stderr)
	}
	fmt.Fprintf(os.Stderr, "%s 실패: %v\n", step, err)
	return 1
}

// prepare는 서버가 뜨기를 기다렸다가 운영의 DB 소유자처럼 superuser가 아닌 역할을 만든다.
func prepare() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for {
		conn, err := pgx.Connect(ctx, server.String())
		if err == nil {
			_, err = conn.Exec(ctx, "CREATE ROLE runtime LOGIN PASSWORD 'runtime'")
			if closeErr := conn.Close(ctx); err == nil {
				err = closeErr
			}
			return err
		}
		if ctx.Err() != nil {
			return err
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func as(role, database string) string {
	u := *server
	u.User, u.Path = url.UserPassword(role, role), database
	return u.String()
}

// emptyDatabase는 runtime이 소유한 새 DB의 이름을 돌려준다.
func emptyDatabase(t *testing.T) string {
	t.Helper()
	name := "test_" + strings.ToLower(rand.Text())
	execSQL(t, connect(t, server.String()), "CREATE DATABASE "+name+" OWNER runtime")
	return name
}

// database는 migrations/*.sql을 DB 소유자로 적용한 새 DB의 이름을 돌려준다.
func database(t *testing.T) string {
	t.Helper()
	files, err := filepath.Glob("../migrations/*.sql")
	if err != nil || len(files) == 0 {
		t.Fatalf("마이그레이션 파일 %v, 오류 %v", files, err)
	}
	name := emptyDatabase(t)
	conn := connect(t, as("runtime", name))
	for _, file := range files {
		sql, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		execSQL(t, conn, string(sql))
	}
	return name
}

// connect의 정리는 연 트랜잭션도 끝내므로 풀보다 나중에 연결해야 풀 닫기가 막히지 않는다.
func connect(t *testing.T, connString string) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), connString)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := conn.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return conn
}

func execSQL(t *testing.T, conn *pgx.Conn, sql string, args ...any) {
	t.Helper()
	if _, err := conn.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%.80s: %v", sql, err)
	}
}

func scalar[T any](t *testing.T, conn *pgx.Conn, sql string, args ...any) T {
	t.Helper()
	var value T
	if err := conn.QueryRow(t.Context(), sql, args...).Scan(&value); err != nil {
		t.Fatalf("%.80s: %v", sql, err)
	}
	return value
}

func open(t *testing.T, connString string) *Store {
	t.Helper()
	s, err := Open(t.Context(), connString)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}
