package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bot-loop/bot-runtime/gateway"
)

func TestRun(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("hook-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		answer string // 관문의 응답 본문
		added  int    // 이벤트를 받은 뒤 늘어나는 기록 수
		want   string // 빈 값이면 통과
	}{
		"기록 1건":   {"stored\n", 1, ""},
		"기록 없음":   {"stored\n", 0, "실행 기록이 남지 않음"},
		"두 번 기록됨": {"stored\n", 2, "2건 늘어남"},
		"무시한 이벤트": {"ignored\n", 1, "저장하지 않음"},
	} {
		t.Run(name, func(t *testing.T) {
			traces := 1 // 앞서 남은 기록
			mux := http.NewServeMux()
			mux.HandleFunc("POST /webhooks/github", func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if r.Header.Get("X-Hub-Signature-256") != gateway.Sign([]byte("hook-secret"), body) || r.Header.Get("X-GitHub-Delivery") == "" {
					t.Error("서명이나 delivery가 틀림")
				}
				traces += c.added
				w.WriteHeader(http.StatusAccepted)
				_, _ = io.WriteString(w, c.answer)
			})
			mux.HandleFunc("GET /api/public/v2/observations", func(w http.ResponseWriter, _ *http.Request) {
				var data []map[string]any
				for i := range traces {
					data = append(data, map[string]any{"traceId": strings.Repeat("a", i+1), "traceName": "pr-size", "startTime": time.Now()})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "meta": map[string]any{}})
			})
			server := httptest.NewServer(mux)
			defer server.Close()
			env := map[string]string{
				"PROBE_GATEWAY_URL": server.URL, "PROBE_GITHUB_SECRET_FILE": secret, "PROBE_REPOSITORY": "example-org/example-repo",
				"PROBE_BOT": "pr-size", "PROBE_TIMEOUT": "1s",
				"LANGFUSE_BASE_URL": server.URL, "LANGFUSE_PUBLIC_KEY": "public", "LANGFUSE_SECRET_KEY": "secret",
			}
			var out bytes.Buffer
			err := run(t.Context(), func(key string) string { return env[key] }, &out)
			if (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
				t.Errorf("오류 %v, 기대값 %q", err, c.want)
			}
		})
	}
	if err := run(t.Context(), func(string) string { return "" }, io.Discard); err == nil || !strings.Contains(err.Error(), "PROBE_BOT") {
		t.Errorf("설정이 없을 때의 오류 %v", err)
	}
}
