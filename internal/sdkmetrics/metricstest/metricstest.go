// Package metricstest는 테스트가 띄운 프로세스의 /metrics를 읽는다.
package metricstest

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// FreeAddress는 지금 비어 있는 로컬 주소다.
func FreeAddress(t testing.TB) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().String()
}

// scrape는 address의 /metrics에서 name으로 시작하고 labels를 모두 가진 줄을 돌려준다.
func scrape(t testing.TB, address, name string, labels []string) (lines []string, err error) {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+address+"/metrics", nil)
	if err != nil {
		return nil, err
	}
	response, err := http.DefaultClient.Do(r)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("상태 %d", response.StatusCode)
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
	return lines, nil
}

// Await는 줄이 나올 때까지 다시 읽는다. 지표는 1초마다 반영되고, 띄우는 중인 프로세스는 아직 주소를 열지 않았을 수 있다.
func Await(t testing.TB, address, name string, labels ...string) {
	t.Helper()
	var err error
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		var lines []string
		if lines, err = scrape(t, address, name, labels); len(lines) > 0 {
			return
		}
	}
	all, _ := scrape(t, address, name, nil)
	t.Errorf("%s에 라벨 %v가 있는 줄이 없음. 있는 줄: %q, 마지막 오류: %v", name, labels, all, err)
}
