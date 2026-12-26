//go:build integration

package main

import (
	"encoding/base64"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/bot-loop/bot-runtime/codec"
	"github.com/bot-loop/bot-runtime/internal/testenv"
)

// 운영과 같은 설정으로 떠서 큐를 받고, 멈추라면 멈춘다. 비밀번호가 틀리면 시작하지 않는다.
func TestRun_StartsAndStops(t *testing.T) {
	testenv.Temporal(t) // 서버 주소가 없으면 여기서 실패한다
	db, err := url.Parse(testenv.Postgres(t, "../../migrations"))
	if err != nil {
		t.Fatal(err)
	}
	password, _ := db.User.Password()
	for name, value := range map[string]string{
		"PGHOST": db.Hostname(), "PGPORT": db.Port(), "PGUSER": db.User.Username(),
		"PGDATABASE": strings.TrimPrefix(db.Path, "/"), "PGSSLMODE": "disable",
	} {
		t.Setenv(name, value)
	}
	env := settings(t)
	env[temporalAddress], env[temporalNamespace] = os.Getenv("ITEST_TEMPORAL_ADDRESS"), "default"
	env[codec.KeyringFileEnv] = file(t, `{"write":"a","keys":{"a":"`+base64.StdEncoding.EncodeToString(make([]byte, 32))+`"}}`)
	env[databasePassword] = file(t, password)

	stop := make(chan any)
	close(stop)
	if err := run(t.Context(), getenv(env), slog.New(slog.DiscardHandler), stop); err != nil {
		t.Error(err)
	}
	env[databasePassword] = file(t, "wrong")
	if err := run(t.Context(), getenv(env), slog.New(slog.DiscardHandler), stop); err == nil {
		t.Error("틀린 비밀번호로 시작함")
	}
	env[databasePassword], env[codec.TLSServerNameEnv] = file(t, password), "temporal-frontend"
	if err := run(t.Context(), getenv(env), slog.New(slog.DiscardHandler), stop); err == nil || !strings.Contains(err.Error(), codec.TLSCertEnv) {
		t.Errorf("일부만 준 TLS 설정: 오류 %v", err)
	}
}
