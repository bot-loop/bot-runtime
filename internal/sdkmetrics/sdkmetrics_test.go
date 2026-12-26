package sdkmetrics_test

import (
	"testing"
	"time"

	"github.com/bot-loop/bot-runtime/internal/sdkmetrics"
	"github.com/bot-loop/bot-runtime/internal/sdkmetrics/metricstest"
)

// 이름과 라벨 값은 bot-deploy의 수집 목록과 기록 규칙이 읽는 것과 같아야 한다.
func TestServe(t *testing.T) {
	address := metricstest.FreeAddress(t)
	metrics, stop, err := sdkmetrics.Serve(address)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	tagged := metrics.WithTags(map[string]string{"task_queue": "domain-docs-team"})
	tagged.Timer("temporal_activity_schedule_to_start_latency").Record(20 * time.Millisecond)
	tagged.Counter("temporal_activity_execution_failed").Inc(1)
	const queue = `task_queue="domain-docs-team"`
	metricstest.Await(t, address, "temporal_activity_schedule_to_start_latency_seconds_bucket", queue, `le="0.05"`, "} 1")
	metricstest.Await(t, address, "temporal_activity_execution_failed_total", queue, "} 1")

	if _, _, err := sdkmetrics.Serve(address); err == nil {
		t.Error("이미 쓰는 주소를 오류 없이 받음")
	}
}
