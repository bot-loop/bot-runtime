package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func serve(t *testing.T, c Config) *httptest.Server {
	t.Helper()
	d, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(d.Handler())
	t.Cleanup(s.Close)
	return s
}

func post(t *testing.T, s *httptest.Server, body string) int {
	t.Helper()
	resp, err := http.Post(s.URL+"/events", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode
}

func stats(t *testing.T, s *httptest.Server) Stats {
	t.Helper()
	resp, err := http.Get(s.URL + "/stats")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var st Stats
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestRoutesDedupAndBadEvent(t *testing.T) {
	s := serve(t, Config{Limit: 10, Queue: 10, Work: time.Hour})
	ev := `{"id":"a","source":"slack","type":"t1","channel":"c2"}`
	for range 2 {
		if code := post(t, s, ev); code != http.StatusOK {
			t.Fatalf("code = %d", code)
		}
	}
	for _, bad := range []string{`{`, `{"source":"slack"}`} {
		if code := post(t, s, bad); code != http.StatusBadRequest {
			t.Fatalf("%s: code = %d", bad, code)
		}
	}
	st := stats(t, s)
	if st.Accepted != 1 || st.Dups != 1 || st.Rejected != 0 {
		t.Fatalf("stats = %+v", st)
	}
	if st.RSSKB <= 0 || st.CPUs <= 0 {
		t.Fatalf("rss, cpus = %d, %d", st.RSSKB, st.CPUs)
	}
}

func TestFullQueueCountsRejected(t *testing.T) {
	s := serve(t, Config{Limit: 1, Queue: 1, Work: time.Hour})
	for i := range 10 {
		post(t, s, fmt.Sprintf(`{"id":"%d","source":"jira","type":"t0","channel":"c0"}`, i))
	}
	st := stats(t, s)
	// 실행 1, 상한 대기 1, 큐 1까지만 받는다.
	if st.Rejected < 7 || st.Accepted+st.Rejected != 10 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestInvalidConfig(t *testing.T) {
	for _, c := range []Config{{Limit: 0, Queue: 1}, {Limit: 1, Queue: 0}, {Limit: 1, Queue: 1, Work: -1}} {
		if _, err := New(c); err == nil {
			t.Fatalf("%+v: 오류 없음", c)
		}
	}
}
