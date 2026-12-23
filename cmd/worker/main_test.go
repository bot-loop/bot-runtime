package main

import (
	"path/filepath"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/trace/noop"
)

func getenv(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

func TestRun_MissingSettings(t *testing.T) {
	err := run(t.Context(), getenv(map[string]string{"TEMPORAL_NAMESPACE": "x"}), nil)
	if err == nil || !strings.Contains(err.Error(), "TEMPORAL_ADDRESS") ||
		!strings.Contains(err.Error(), "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") || strings.Contains(err.Error(), "TEMPORAL_NAMESPACE") {
		t.Errorf("오류 %v", err)
	}
}

func TestNewAgentWorker_Rejects(t *testing.T) {
	for name, c := range map[string]struct{ key, value, want string }{
		"런처 설정 없음":  {"AGENT_LAUNCHER", "", "AGENT_LAUNCHER"},
		"런처 파일 없음":  {"AGENT_LAUNCHER", filepath.Join(t.TempDir(), "bot-guard"), "런처가 없음"},
		"동시 실행 0":   {"AGENT_MAX_CONCURRENT", "0", "AGENT_MAX_CONCURRENT"},
		"넘길 변수 없음":  {"AGENT_PASS_ENV", "HOME, AGENT_TEST_UNSET", "변수 AGENT_TEST_UNSET가 없음"},
		"메모리 상한 글자": {"AGENT_MEMORY_LIMIT_BYTES", "2GiB", "AGENT_MEMORY_LIMIT_BYTES"},
	} {
		values := map[string]string{"BOTS_DIR": "../../bots", "AGENT_LAUNCHER": "/bin/sh", "AGENT_POLICY_DIR": t.TempDir(), "AGENT_WORK_DIR": t.TempDir()}
		values[c.key] = c.value
		if _, err := newAgentWorker(nil, noop.Tracer{}, getenv(values)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: 오류 %v, 기대값 %q", name, err, c.want)
		}
	}
}
