// Package inbox는 관문이 받은 이벤트를 Postgres에 한 번만 남기고 커서 뒤부터 차례로 읽는다.
package inbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/bot-loop/bot-runtime/event"
)

// MaxBodyBytes는 저장하는 본문의 상한이다. bot-deploy 경계 프록시의 상한과 같다.
const MaxBodyBytes = 2 << 20

// Result는 Put이 이벤트를 어떻게 처리했는지 나타낸다. Duplicate가 아닌 값은 inbox.state와 같다.
type Result string

// Put의 결과.
const (
	Stored       Result = "stored"
	Duplicate    Result = "duplicate"
	RejectedSize Result = "rejected_size"
	RejectedBody Result = "rejected_body"
)

const missingColumnsSQL = `
SELECT coalesce(string_agg(want.tab || '.' || want.col, ', '), '')
  FROM (SELECT 'inbox', unnest(ARRAY['id', 'received_at', 'state', 'source', 'app', 'dedupe_key', 'tenant',
                                     'type', 'body_role', 'body_origin', 'traceparent', 'body'])
        UNION ALL
        SELECT 'inbox_dedupe', unnest(ARRAY['source', 'dedupe_key', 'received_at'])
        UNION ALL
        SELECT 'inbox_cursor', unnest(ARRAY['consumer', 'last_id'])
        UNION ALL
        SELECT 'inbox_duplicate', unnest(ARRAY['day', 'source', 'count'])) want (tab, col)
 WHERE NOT EXISTS (SELECT FROM pg_attribute
                    WHERE attrelid = to_regclass(want.tab) AND attname = want.col AND NOT attisdropped)`

// 공유 잠금은 id를 받기 전에 잡혀 커밋까지 간다. Read가 이 잠금으로 앞선 넣기를 기다린다.
// 문장을 나누면 관문이 멈췄을 때 잠금이 남으므로 한 문장으로 둔다. 중복이면 출처별 수만 늘린다.
const insertSQL = `
WITH gate AS MATERIALIZED (
    SELECT pg_advisory_xact_lock_shared(1768841839, 1)
), fresh AS (
    INSERT INTO inbox_dedupe (source, dedupe_key, received_at)
    SELECT $1, $2, $3 FROM gate
    ON CONFLICT (source, dedupe_key) DO NOTHING
    RETURNING 1
), counted AS (
    INSERT INTO inbox_duplicate (day, source, count)
    SELECT ($3 AT TIME ZONE 'UTC')::date, $1, 1 WHERE NOT EXISTS (SELECT FROM fresh)
    ON CONFLICT (day, source) DO UPDATE SET count = inbox_duplicate.count + 1
)
INSERT INTO inbox (source, dedupe_key, received_at, state, app, tenant, type,
                   body_role, body_origin, traceparent, body)
SELECT $1, $2, $3, $4, nullif($5, ''), $6, $7, $8, $9, nullif($10, ''), $11 FROM fresh`

const boundSQL = `
SELECT max(id) FROM (SELECT id FROM inbox WHERE id > $1 ORDER BY id LIMIT $2) ids`

// 인자가 없으면 pgx가 simple query 하나로 보내므로 두 문장이 암묵 트랜잭션 하나가 되고 잠금은 바로 풀린다.
const waitSQL = `SET LOCAL lock_timeout = '1s'; SELECT pg_advisory_xact_lock(1768841839, 1)`

const readSQL = `
SELECT id, source, coalesce(app, ''), dedupe_key, received_at, tenant, type,
       body_role, body_origin, coalesce(traceparent, ''), body
  FROM inbox WHERE id > $1 AND id <= $2 AND state = 'stored' ORDER BY id`

// Store는 inbox 표의 연결 풀이다.
type Store struct {
	pool *pgxpool.Pool
	now  func() time.Time
}

// Open은 연결 풀을 열고 표와 열이 있는지 확인한다. DDL은 실행하지 않는다.
func Open(ctx context.Context, connString string) (*Store, error) {
	pool, err := pgxpool.New(ctx, connString)
	if err != nil {
		return nil, fmt.Errorf("inbox: 연결 설정: %w", err)
	}
	// 관문과 소비자의 표 권한이 달라 표를 읽지 않고 카탈로그로 확인한다.
	var missing string
	if err := pool.QueryRow(ctx, missingColumnsSQL).Scan(&missing); err != nil {
		pool.Close()
		return nil, fmt.Errorf("inbox: 표 확인: %w", err)
	}
	if missing != "" {
		pool.Close()
		return nil, fmt.Errorf("inbox: 마이그레이션이 적용되지 않음. 없는 열: %s", missing)
	}
	return &Store{pool: pool, now: time.Now}, nil
}

// Close는 연결 풀을 닫는다.
func (s *Store) Close() { s.pool.Close() }

// Put은 이벤트 하나를 남긴다. 오류가 nil이면 결과가 커밋된 것이고 이때만 ack한다.
func (s *Store) Put(ctx context.Context, r event.Received) (Result, error) {
	at, state := s.now(), Stored
	if len(r.Body) > MaxBodyBytes {
		r.Body, state = []byte("{}"), RejectedSize
	}
	e, err := event.New(r, at)
	if errors.Is(err, event.ErrBody) {
		r.Body, state = []byte("{}"), RejectedBody
		e, err = event.New(r, at)
	}
	if err != nil {
		return "", err
	}
	inserted, err := s.insert(ctx, e, state)
	if state == Stored && refusedByJSONB(err) {
		state = RejectedBody
		inserted, err = s.insert(ctx, e, state)
	}
	if err != nil {
		return "", fmt.Errorf("inbox: 넣기: %w", err)
	}
	if !inserted {
		return Duplicate, nil
	}
	return state, nil
}

// insert는 행이 들어갔는지 돌려준다. 그날 파티션이 없으면 만들고 한 번 더 넣는다.
func (s *Store) insert(ctx context.Context, e event.Event, state Result) (bool, error) {
	var body json.RawMessage
	if state == Stored {
		body = e.Body
	}
	args := []any{e.Source, e.DedupeKey, e.ReceivedAt, state, e.App, e.Tenant, e.Type,
		e.BodyRole, e.BodyOrigin, e.TraceParent, body}
	tag, err := s.pool.Exec(ctx, insertSQL, args...)
	if missingPartition(err) {
		if _, err := s.pool.Exec(ctx, "SELECT inbox_add_partition($1::date)", e.ReceivedAt); err != nil {
			return false, fmt.Errorf("파티션 만들기: %w", err)
		}
		tag, err = s.pool.Exec(ctx, insertSQL, args...)
	}
	return tag.RowsAffected() == 1, err
}

// missingPartition은 CHECK 위반과 SQLSTATE가 같은 파티션 없음을 제약 이름이 비었는지로 가른다.
func missingPartition(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23514" && pgErr.ConstraintName == ""
}

// refusedByJSONB는 다시 받아도 저장할 수 없는 본문의 오류인지 본다. 54001은 중첩이 깊어 서버의 스택 상한을 넘은 것이다.
func refusedByJSONB(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (strings.HasPrefix(pgErr.Code, "22") || pgErr.Code == "54001")
}

// Row는 저장된 이벤트 하나다.
type Row struct {
	ID    int64
	Event event.Event
}

// Page는 Read 한 번의 결과다. Next는 다음 Read에 넘길 값이고 거절된 행만 있어 Rows가 비어도 앞으로 간다.
type Page struct {
	Rows []Row
	Next int64

	after, bound int64 // Read가 읽은 범위 (after, bound]. Advance가 확인한다
}

// Read는 id가 after보다 큰 이벤트를 id 순서로 읽는다. 처음에는 after에 0을 넘긴다.
// 늦게 커밋된 행 때문에 limit보다 많이 돌려줄 수 있다. 오류면 커서를 그대로 두고 다음 주기에 다시 읽는다.
func (s *Store) Read(ctx context.Context, after int64, limit int) (Page, error) {
	var bound *int64
	if err := s.pool.QueryRow(ctx, boundSQL, after, limit).Scan(&bound); err != nil {
		return Page{}, fmt.Errorf("inbox: 읽을 범위 정하기: %w", err)
	}
	if bound == nil {
		return Page{Next: after, after: after, bound: after}, nil
	}
	if _, err := s.pool.Exec(ctx, waitSQL); err != nil {
		return Page{}, fmt.Errorf("inbox: 앞선 넣기 기다리기: %w", err)
	}
	rows, err := s.pool.Query(ctx, readSQL, after, *bound)
	if err != nil {
		return Page{}, fmt.Errorf("inbox: 읽기: %w", err)
	}
	page := Page{Next: *bound, after: after, bound: *bound}
	page.Rows, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (Row, error) {
		var r Row
		e := &r.Event
		err := row.Scan(&r.ID, &e.Source, &e.App, &e.DedupeKey, &e.ReceivedAt, &e.Tenant, &e.Type,
			&e.BodyRole, &e.BodyOrigin, &e.TraceParent, &e.Body)
		e.ReceivedAt = e.ReceivedAt.UTC()
		return r, err
	})
	if err != nil {
		return Page{}, fmt.Errorf("inbox: 읽기: %w", err)
	}
	return page, nil
}
