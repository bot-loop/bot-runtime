package main

import (
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// freeAddress는 지금 비어 있는 로컬 주소다.
func freeAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().String()
}

// scrape는 address의 /metrics에서 name으로 시작하고 labels를 모두 가진 줄을 돌려준다.
func scrape(t *testing.T, address, name string, labels ...string) (lines []string) {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+address+"/metrics", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("상태 %d, %v", response.StatusCode, err)
	}
next:
	for line := range strings.Lines(string(body)) {
		if !strings.HasPrefix(line, name+"{") {
			continue
		}
		for _, label := range labels {
			if !strings.Contains(line, label) {
				continue next
			}
		}
		lines = append(lines, line)
	}
	return lines
}

// awaitMetric은 줄이 나올 때까지 다시 읽는다. 지표는 1초마다 반영된다.
func awaitMetric(t *testing.T, address, name string, labels ...string) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if len(scrape(t, address, name, labels...)) > 0 {
			return
		}
	}
	t.Errorf("%s에 라벨 %v가 있는 줄이 없음. 있는 줄: %q", name, labels, scrape(t, address, name))
}

// 이름과 라벨 값은 bot-deploy의 수집 목록과 기록 규칙이 읽는 것과 같아야 한다.
func TestServeMetrics(t *testing.T) {
	address := freeAddress(t)
	metrics, stop, err := serveMetrics(address)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	tagged := metrics.WithTags(map[string]string{"task_queue": "domain-docs-team"})
	tagged.Timer("temporal_activity_schedule_to_start_latency").Record(20 * time.Millisecond)
	tagged.Counter("temporal_activity_execution_failed").Inc(1)
	const queue = `task_queue="domain-docs-team"`
	awaitMetric(t, address, "temporal_activity_schedule_to_start_latency_seconds_bucket", queue, `le="0.05"`, "} 1")
	awaitMetric(t, address, "temporal_activity_execution_failed_total", queue, "} 1")

	if _, _, err := serveMetrics(address); err == nil {
		t.Error("이미 쓰는 주소를 오류 없이 받음")
	}
}
