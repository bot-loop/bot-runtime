package daily

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/bot-loop/bot-runtime/inbox"
)

var results = []Result{Stored, Duplicate, RejectedSignature, RejectedSize, RejectedBody, Forwarded, Ignored, Error}

// table은 flushSQL처럼 (날짜, 출처, 결과, 프로세스)마다 가장 큰 값을 남기는 가짜 표다.
type table struct {
	rows map[[4]string]int64
	last int // 마지막 저장이 보낸 행 수
	fail error
}

func (d *table) Exec(_ context.Context, _ string, args ...any) (pgconn.CommandTag, error) {
	if d.fail != nil {
		return pgconn.CommandTag{}, d.fail
	}
	if d.rows == nil {
		d.rows = map[[4]string]int64{}
	}
	days, sources, results, counts := args[1].([]string), args[2].([]string), args[3].([]string), args[4].([]int64)
	d.last = len(days)
	for i := range days {
		k := [4]string{days[i], sources[i], results[i], args[0].(string)}
		d.rows[k] = max(d.rows[k], counts[i])
	}
	return pgconn.CommandTag{}, nil
}

func (d *table) sum(day string) (n int64) {
	for k, count := range d.rows {
		if k[0] == day {
			n += count
		}
	}
	return n
}

func flush(t *testing.T, c *Counter, d *table) {
	t.Helper()
	if err := c.Flush(t.Context(), d); err != nil {
		t.Fatal(err)
	}
}

func TestFlush_KeepsCountsUntilStored(t *testing.T) {
	c, d := NewCounter(), &table{fail: errors.New("DB 연결 실패")}
	at := time.Now()
	day := at.UTC().Format(time.DateOnly)
	c.Add(at, "slack", Stored)
	if err := c.Flush(t.Context(), d); !errors.Is(err, d.fail) {
		t.Fatalf("오류 %v, 기대값 %v", err, d.fail)
	}
	d.fail = nil
	c.Add(at, "slack", Error)
	flush(t, c, d)
	flush(t, c, d) // 같은 값을 다시 보내도 늘지 않는다
	if got := d.sum(day); got != 2 {
		t.Errorf("저장된 수 %d, 기대값 2", got)
	}
	other := NewCounter()
	other.Add(at, "slack", Stored)
	flush(t, other, d)
	if got := d.sum(day); got != 3 {
		t.Errorf("관문 둘의 합 %d, 기대값 3", got)
	}
}

// 받은 시각의 UTC 날짜로 센다. 자정 전에 받아 자정 뒤에 끝난 것도 앞의 날에 더한다.
func TestFlush_DayBoundary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // 가짜 시계는 2000-01-01T00:00:00Z에서 시작한다
		c, d := NewCounter(), &table{}
		time.Sleep(24*time.Hour - time.Second)
		before := time.Now().In(time.FixedZone("KST", 9*3600))
		c.Add(before, "jira", Stored)
		time.Sleep(2 * time.Second)
		flush(t, c, d)
		c.Add(before, "jira", Stored)
		c.Add(time.Now(), "jira", Stored)
		flush(t, c, d)
		if first, second := d.sum("2000-01-01"), d.sum("2000-01-02"); first != 2 || second != 1 {
			t.Errorf("1일 %d건, 2일 %d건. 기대값 2건, 1건", first, second)
		}
		time.Sleep(24 * time.Hour)
		flush(t, c, d) // 이틀 전 수를 저장하고 메모리에서 뺀다
		flush(t, c, d)
		if d.last != 1 || d.sum("2000-01-01") != 2 {
			t.Errorf("이틀 뒤에 보낸 행 %d개, 1일 %d건. 기대값 1개, 2건", d.last, d.sum("2000-01-01"))
		}
	})
}

func TestRun_FlushesPeriodically(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, d := NewCounter(), &table{}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); c.Run(ctx, d, slog.New(slog.DiscardHandler)) }()
		c.Add(time.Now(), "github", Ignored)
		time.Sleep(flushEvery + time.Second)
		cancel()
		<-done
		if got := d.sum("2000-01-01"); got != 1 {
			t.Errorf("한 주기 뒤에 저장된 수 %d, 기대값 1", got)
		}
	})
}

// 표가 거부하는 결과가 하나라도 있으면 그 관문의 수가 모두 저장되지 않는다.
func TestResults_MatchMigration(t *testing.T) {
	sql, err := os.ReadFile("../../migrations/0003_gateway_receipt.sql")
	if err != nil {
		t.Fatal(err)
	}
	check := regexp.MustCompile(`(?s)CHECK \(result IN \((.*?)\)\)`).FindSubmatch(sql)
	if check == nil {
		t.Fatal("result의 CHECK가 없음")
	}
	var allowed []Result
	for _, name := range regexp.MustCompile(`'(\w+)'`).FindAllSubmatch(check[1], -1) {
		allowed = append(allowed, Result(name[1]))
	}
	if !slices.Equal(allowed, results) {
		t.Errorf("표의 결과 %q, 코드의 결과 %q", allowed, results)
	}
	for _, r := range []inbox.Result{inbox.Stored, inbox.Duplicate, inbox.RejectedSize, inbox.RejectedBody} {
		if !slices.Contains(results, Result(r)) {
			t.Errorf("inbox의 결과 %q가 없음", r)
		}
	}
}
