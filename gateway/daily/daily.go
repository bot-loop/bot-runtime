// Package daily는 관문이 받은 수를 출처·결과별로 세어 Postgres에 남기고 bot-record 대사에 넘긴다.
// 계약: docs/design/tasks/rt-gw-record.md
package daily

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/bot-loop/bot-record/reconcile"
)

// Result는 요청이나 envelope 하나를 어떻게 끝냈는지다. 하나는 결과 하나로만 센다.
type Result string

// inbox.Result와 이름이 같은 값은 뜻도 같다.
const (
	Stored            Result = "stored"
	Duplicate         Result = "duplicate"
	RejectedSignature Result = "rejected_signature"
	RejectedSize      Result = "rejected_size"
	RejectedBody      Result = "rejected_body"
	Forwarded         Result = "forwarded" // 저장하지 않고 승인 게이트에 넘겼고, 게이트가 반영했다고 답함
	Ignored           Result = "ignored"   // 성공으로 답했지만 받을 대상이 아니라 저장하지 않음
	Error             Result = "error"     // 위에 해당하지 않는 실패. 출처에 성공으로 답하지 않음
)

const (
	flushEvery   = 10 * time.Second
	flushTimeout = 5 * time.Second
)

// Name은 대사에서 출처 하나를 가리키는 이름이다. 관문 span의 trace 이름과 같아야 두 수를 맞춰 본다.
func Name(source string) string { return "gateway-" + source }

type key struct {
	day    string // UTC, 2006-01-02
	source string
	result Result
}

// Counter는 이 프로세스가 받은 수를 메모리에 센다. 서명을 확인하지 못한 요청이 저마다 DB에 쓰지 못하게 한다.
type Counter struct {
	process string
	mu      sync.Mutex
	counts  map[key]int64
}

// NewCounter는 0부터 세는 Counter를 만든다.
func NewCounter() *Counter { return &Counter{process: rand.Text(), counts: map[key]int64{}} }

// Add는 at에 받은 하나를 센다.
func (c *Counter) Add(at time.Time, source string, result Result) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.counts[key{at.UTC().Format(time.DateOnly), source, result}]++
}

// 늦게 커밋된 앞선 Flush가 새 값을 줄이지 못하게 커질 때만 고친다.
const flushSQL = `
INSERT INTO gateway_receipt (day, source, result, process, count)
SELECT day, source, result, $1, count
  FROM unnest($2::date[], $3::text[], $4::text[], $5::bigint[]) r (day, source, result, count)
ON CONFLICT (day, source, result, process) DO UPDATE SET count = excluded.count
 WHERE gateway_receipt.count < excluded.count`

// Execer는 pgx의 연결이나 풀이다.
type Execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Flush는 지금까지의 누적값을 저장한다. 실패하면 메모리의 수가 그대로라 다음 Flush가 함께 저장한다.
func (c *Counter) Flush(ctx context.Context, db Execer) error {
	// 자정 전에 받아 자정 뒤에 끝난 요청이 있어 어제 것까지는 메모리에 남긴다.
	yesterday := time.Now().UTC().AddDate(0, 0, -1).Format(time.DateOnly)
	var days, sources, results []string
	var counts []int64
	var old []key
	c.mu.Lock()
	for k, n := range c.counts {
		days, sources = append(days, k.day), append(sources, k.source)
		results, counts = append(results, string(k.result)), append(counts, n)
		if k.day < yesterday {
			old = append(old, k)
		}
	}
	c.mu.Unlock()
	if _, err := db.Exec(ctx, flushSQL, c.process, days, sources, results, counts); err != nil {
		return fmt.Errorf("daily: 수신 수 저장: %w", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, k := range old {
		delete(c.counts, k)
	}
	return nil
}

// Run은 ctx가 끝날 때까지 주기마다 저장한다. 마지막 수는 수신을 모두 멈춘 뒤 Flush로 저장해야 한다.
func (c *Counter) Run(ctx context.Context, db Execer, log *slog.Logger) {
	ticker := time.NewTicker(flushEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		flushCtx, cancel := context.WithTimeout(ctx, flushTimeout)
		err := c.Flush(flushCtx, db)
		cancel()
		if err != nil && ctx.Err() == nil {
			log.Error("수신 수를 저장하지 못해 다음 주기에 다시 저장함", "err", err.Error())
		}
	}
}

// Querier는 pgx의 연결이나 풀이다.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// Calls는 저장된 수신 수를 bot-record 대사의 호출 수로 준다.
type Calls struct{ DB Querier }

var _ reconcile.CallCounter = Calls{}

// CountCalls는 그날 출처마다 받은 수, 곧 모든 결과의 합을 Name별로 돌려준다.
// 행이 없으면 받은 것이 없는 날과 관문이 세지 못한 날을 가를 수 없어 오류다.
func (c Calls) CountCalls(ctx context.Context, d reconcile.Day) (map[string]int, error) {
	rows, err := c.DB.Query(ctx,
		"SELECT source, sum(count)::bigint FROM gateway_receipt WHERE day = $1::date GROUP BY source", d.Label)
	if err != nil {
		return nil, fmt.Errorf("daily: %s 수신 수 읽기: %w", d.Label, err)
	}
	calls := map[string]int{}
	var source string
	var count int
	if _, err := pgx.ForEachRow(rows, []any{&source, &count}, func() error {
		calls[Name(source)] = count
		return nil
	}); err != nil {
		return nil, fmt.Errorf("daily: %s 수신 수 읽기: %w", d.Label, err)
	}
	if len(calls) == 0 {
		return nil, fmt.Errorf("daily: %s에 저장된 수신 수가 없음", d.Label)
	}
	return calls, nil
}
