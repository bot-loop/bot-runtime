package inbox

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
)

// Blocked는 보관 기간이 지났지만 읽지 않은 행이 있어 지우지 않은 파티션이다.
type Blocked struct {
	Day       time.Time `db:"day"`
	Consumers []string  `db:"blocked_by"` // 읽지 않은 행이 있는 소비자
}

// Cleanup은 Clean 한 번의 결과다.
type Cleanup struct {
	Dropped []time.Time // 지운 파티션의 UTC 날짜
	Blocked []Blocked
	Keys    int64 // 지운 중복 키 수
}

// Clean은 30일이 지난 중복 키와 파티션을 지우고 다음 날 파티션을 미리 만든다. 하루에 한 번 이상 부른다.
// 읽지 않은 행이 있는 파티션은 남기고 경보를 log에 낸다. 보관 기간은 DB 함수에 있고 인자로 바꾸지 못한다.
// 오류면 그때까지 한 일을 돌려준다. 남은 일은 다음에 부를 때 이어서 한다.
func (s *Store) Clean(ctx context.Context, log *slog.Logger) (Cleanup, error) {
	var done Cleanup
	rows, err := s.pool.Query(ctx, "SELECT day, blocked_by FROM inbox_expired_partitions()")
	if err != nil {
		return done, fmt.Errorf("inbox: 지난 파티션 찾기: %w", err)
	}
	expired, err := pgx.CollectRows(rows, pgx.RowToStructByName[Blocked])
	if err != nil {
		return done, fmt.Errorf("inbox: 지난 파티션 찾기: %w", err)
	}
	var free []time.Time
	for _, p := range expired {
		if len(p.Consumers) == 0 {
			free = append(free, p.Day)
			continue
		}
		done.Blocked = append(done.Blocked, p)
		log.ErrorContext(ctx, "경보 inbox: 읽지 않은 이벤트가 있어 30일이 지난 파티션을 지우지 않음",
			"day", p.Day.Format(time.DateOnly), "consumers", p.Consumers)
	}
	if _, err := s.pool.Exec(ctx, "SELECT inbox_add_partition((now() AT TIME ZONE 'UTC')::date + 1)"); err != nil {
		return done, fmt.Errorf("inbox: 다음 날 파티션 만들기: %w", err)
	}
	if err := s.pool.QueryRow(ctx, "SELECT inbox_delete_expired_keys()").Scan(&done.Keys); err != nil {
		return done, fmt.Errorf("inbox: 지난 중복 키 지우기: %w", err)
	}
	for _, day := range free {
		dropped, err := s.dropPartition(ctx, day)
		if err != nil {
			return done, fmt.Errorf("inbox: %s 파티션 지우기: %w", day.Format(time.DateOnly), err)
		}
		if dropped {
			done.Dropped = append(done.Dropped, day)
		}
	}
	return done, nil
}

// dropPartition은 waitSQL처럼 두 문장을 simple query 하나로 보낸다. 나눠 보내다 멈추면 inbox 전체의 잠금이 남는다.
// 잠금을 기다리는 동안 넣기도 줄을 서므로 대기를 1초로 제한한다.
func (s *Store) dropPartition(ctx context.Context, day time.Time) (dropped bool, err error) {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Release()
	results, err := conn.Conn().PgConn().Exec(ctx, fmt.Sprintf(
		"SET LOCAL lock_timeout = '1s'; SELECT inbox_drop_partition('%s')", day.Format(time.DateOnly))).ReadAll()
	if err != nil {
		return false, err
	}
	return string(results[1].Rows[0][0]) == "t", nil
}
