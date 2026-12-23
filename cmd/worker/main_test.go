package main

import (
	"strings"
	"testing"

	"github.com/bot-loop/bot-runtime/handler"
)

func TestRun_MissingSettings(t *testing.T) {
	err := run(t.Context(), func(name string) string {
		return map[string]string{"TEMPORAL_NAMESPACE": "x"}[name]
	}, nil)
	if err == nil {
		t.Fatal("설정 없이 시작함")
	}
	for name, missing := range map[string]bool{
		"TEMPORAL_ADDRESS": true, "TEMPORAL_NAMESPACE": false, "WORKER_TASK_QUEUE": true, "BOTS_DIR": true,
	} {
		if strings.Contains(err.Error(), name) != missing {
			t.Errorf("%s: 오류 %v", name, err)
		}
	}
}

// 켜진 정의가 이 바이너리에 없는 처리기를 가리키면 워커가 시작하지 않는다. 병합 전에 여기서 잡는다.
func TestHandlers_CoverDefinitions(t *testing.T) {
	for _, dir := range []string{"../../bots", "../../handler/example/bots"} {
		if _, err := handler.New(dir, handlers); err != nil {
			t.Errorf("%s: %v", dir, err)
		}
	}
}
