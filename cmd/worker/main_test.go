package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/trace/noop"

	"github.com/bot-loop/bot-runtime/codec"
)

func getenv(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

func TestRun_MissingSettings(t *testing.T) {
	err := run(t.Context(), getenv(map[string]string{"TEMPORAL_NAMESPACE": "x"}), nil)
	if err == nil || !strings.Contains(err.Error(), "TEMPORAL_ADDRESS") ||
		!strings.Contains(err.Error(), "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") ||
		!strings.Contains(err.Error(), "TEMPORAL_CODEC_KEYRING_FILE") || strings.Contains(err.Error(), "TEMPORAL_NAMESPACE") {
		t.Errorf("오류 %v", err)
	}
}

func TestRun_RejectsKeyring(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keyring.json")
	values := map[string]string{
		"TEMPORAL_ADDRESS": "127.0.0.1:1", "TEMPORAL_NAMESPACE": "x",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": "http://127.0.0.1:1/v1/traces", "TEMPORAL_CODEC_KEYRING_FILE": path,
	}
	if err := run(t.Context(), getenv(values), nil); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("없는 파일: 오류 %v", err)
	}
	if err := os.WriteFile(path, []byte(`{"write":"a","keys":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	err := run(t.Context(), getenv(values), nil)
	if _, ok := errors.AsType[*codec.KeyringError](err); !ok {
		t.Errorf("빈 keys: 오류 %v, 기대값은 *codec.KeyringError", err)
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
