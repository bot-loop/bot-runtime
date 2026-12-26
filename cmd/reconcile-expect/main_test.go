package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bot-loop/bot-record/reconcile"

	"github.com/bot-loop/bot-runtime/codec"
)

var now = time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)

func TestRun_PrintsYesterdaysExpectations(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), []string{"-bots", "../../examples/bots"}, func(string) string { return "" }, now, &stdout, &stderr); code != 0 {
		t.Fatalf("종료 코드 %d: %s", code, &stderr)
	}
	var expect []reconcile.Expectation
	if err := json.Unmarshal(stdout.Bytes(), &expect); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range expect {
		found = found || e == reconcile.Expectation{Bot: "deploy-verify", MinRuns: 1} // 12-21은 월요일
	}
	if len(expect) != 6 || !found {
		t.Errorf("기대 목록 %+v", expect)
	}
}

func TestRun_Rejects(t *testing.T) {
	broken := t.TempDir()
	if err := os.CopyFS(broken, os.DirFS("../../examples/bots")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(broken, "doc-answer", "bot.yaml"), []byte("id: doc-answer\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		args []string
		code int
		want string
	}{
		"정의 디렉터리 없음":  {nil, 2, "사용법"},
		"잘못된 날짜":      {[]string{"-bots", "../../examples/bots", "-day", "2026-13-01"}, 2, "2026-13-01"},
		"검사에 걸린 정의":   {[]string{"-bots", broken}, 1, "doc-answer"},
		"대사에 쓸 설정 없음": {[]string{"-bots", "../../examples/bots", "-check"}, 1, "LANGFUSE_SECRET_KEY"},
	} {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), c.args, func(string) string { return "" }, now, &stdout, &stderr)
		if code != c.code || !strings.Contains(stderr.String(), c.want) || stdout.Len() > 0 {
			t.Errorf("%s: 종료 코드 %d, 출력 %q, 오류 %q", name, code, &stdout, &stderr)
		}
	}
}

func TestRun_CheckRejectsPartialTLS(t *testing.T) {
	keyring := filepath.Join(t.TempDir(), "keyring.json")
	if err := os.WriteFile(keyring, []byte(`{"write":"a","keys":{"a":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"DATABASE_URL": "postgres://127.0.0.1:1/none", "TEMPORAL_ADDRESS": "127.0.0.1:1", "TEMPORAL_NAMESPACE": "x",
		codec.KeyringFileEnv: keyring, codec.TLSServerNameEnv: "temporal-frontend",
		"LANGFUSE_BASE_URL": "http://127.0.0.1:1", "LANGFUSE_PUBLIC_KEY": "p", "LANGFUSE_SECRET_KEY": "s",
	}
	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{"-bots", "../../examples/bots", "-check"}, func(name string) string { return env[name] }, now, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), codec.TLSCertEnv) {
		t.Errorf("종료 코드 %d, 오류 %q", code, &stderr)
	}
}
