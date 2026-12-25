//go:build integration

package daily

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/bot-loop/bot-record/reconcile"

	"github.com/bot-loop/bot-runtime/internal/testenv"
)

type traces map[string]int

func (m traces) CountTraces(context.Context, reconcile.Day) (map[string]int, error) { return m, nil }

func TestCalls_ReconcileInput(t *testing.T) {
	conn, err := pgx.Connect(t.Context(), testenv.Postgres(t, "../../migrations"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	synctest.Test(t, func(t *testing.T) { // 가짜 시계라 실제 날짜와 자정이 결과를 바꾸지 않는다
		day, err := reconcile.ParseDay(time.Now().UTC().Format(time.DateOnly))
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(24 * time.Hour) // 대사하는 날은 Flush가 메모리에 남기는 마지막 날인 어제다
		expect := []reconcile.Expectation{{Bot: "gateway-slack"}, {Bot: "gateway-github"}}
		collect := func(m traces) (reconcile.Report, []error) {
			return reconcile.Collect(t.Context(), day, expect, Calls{conn}, m)
		}
		if _, errs := collect(traces{}); len(errs) != 1 {
			t.Errorf("행이 없는 날의 오류 %v, 기대값은 호출 수 수집 오류 하나", errs)
		}

		first, second := NewCounter(), NewCounter()
		for _, c := range []*Counter{first, second} {
			for _, r := range results { // 결과마다 하나씩, 관문 둘
				c.Add(day.Start, "slack", r)
				c.Add(day.End.Add(-time.Nanosecond), "github", r)
				c.Add(day.End, "github", r) // 다음 날
			}
			for range 2 { // 두 번 저장해도 한 번과 같다
				if err := c.Flush(t.Context(), conn); err != nil {
					t.Fatal(err)
				}
			}
		}
		first.Add(day.Start, "slack", Error)
		if err := first.Flush(t.Context(), conn); err != nil {
			t.Fatal(err)
		}
		received := 2 * len(results)
		if report, errs := collect(traces{"gateway-slack": received + 1, "gateway-github": received}); !report.OK() || len(errs) != 0 {
			t.Errorf("대사 문제 %+v, 오류 %v", report.Problems, errs)
		}
		report, _ := collect(traces{"gateway-slack": received, "gateway-github": received})
		if len(report.Problems) != 1 || report.Problems[0].Kind != reconcile.Mismatch || report.Problems[0].Bot != "gateway-slack" {
			t.Errorf("span 하나가 빠진 날의 문제 %+v, 기대값은 gateway-slack 불일치 하나", report.Problems)
		}
	})
}

// 늦게 커밋된 앞선 저장이 새 값을 줄이면 안 된다.
func TestFlush_NeverDecreases(t *testing.T) {
	conn, err := pgx.Connect(t.Context(), testenv.Postgres(t, "../../migrations"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	for _, n := range []int64{5, 3} {
		if _, err := conn.Exec(t.Context(), flushSQL, "p", []string{"2026-12-23"}, []string{"jira"}, []string{"stored"}, []int64{n}); err != nil {
			t.Fatal(err)
		}
	}
	var got int64
	if err := conn.QueryRow(t.Context(), "SELECT count FROM gateway_receipt").Scan(&got); err != nil || got != 5 {
		t.Errorf("저장된 수 %d, 오류 %v, 기대값 5", got, err)
	}
}
