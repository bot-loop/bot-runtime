package budget

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Blocked는 차단된 봇의 실행을 거부하는 ApplicationError의 종류다. 다시 시도하지 않는다.
const Blocked = "bot_blocked"

// spent는 정산을 기다리는 예약 open을 빼고도 다음 비용 next가 상한을 넘는지 본다.
// 예약은 가장 큰 비용이라, 겹친 호출의 예약만으로 멈추면 거의 쓰지 않은 봇이 하루를 쉰다.
func spent(cost, open, next, limit int64) bool { return cost-open+next > limit }

// nextDay는 day 다음 날이 시작하는 UTC 시각이다.
func nextDay(day time.Time) time.Time {
	y, m, d := day.UTC().Date()
	return time.Date(y, m, d+1, 0, 0, 0, 0, time.UTC)
}

// pause는 하루 비용 상한 때문에 거부한 봇의 새 실행을 다음 날까지 막는다. 이미 도는 실행은 멈추지 않는다.
// next는 거부한 비용이고 cost는 lockDay로 읽은 값이다. 그 잠금이 있어 같은 날 두 번 걸리지 않는다.
func (d *Daily) pause(ctx context.Context, tx pgx.Tx, botID string, day time.Time, cost, next, limit int64) error {
	var open int64
	err := tx.QueryRow(ctx, "SELECT coalesce(sum(cost_nano), 0)::bigint FROM budget_call WHERE bot_id = $1 AND day = $2 AND NOT settled",
		botID, day).Scan(&open)
	if err != nil || !spent(cost, open, next, limit) {
		return err
	}
	_, err = tx.Exec(ctx, `
INSERT INTO bot_block (bot_id, scope, reason, blocked_by, blocked_at, until)
SELECT $1, 'start', $2, 'budget', $3, $4
 WHERE NOT EXISTS (SELECT FROM bot_block_active($3) WHERE bot_id = $1 AND scope = 'start' AND blocked_by = 'budget')`,
		botID, DailyCost, day, nextDay(day))
	return err
}

// checkBlocked는 새 실행이 막힌 봇이면 Blocked다. 디스패처를 거치지 않는 실행과 차단 전에 큐에 들어간 실행을 여기서 막는다.
func checkBlocked(ctx context.Context, tx pgx.Tx, botID string, now time.Time) error {
	var by, reason string
	err := tx.QueryRow(ctx, "SELECT blocked_by, reason FROM bot_block_active($2) WHERE bot_id IN ($1, '*') AND scope = 'start' ORDER BY id LIMIT 1",
		botID, now).Scan(&by, &reason)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("차단 확인: %w", err)
	}
	return refuse(Blocked, "봇 %s의 새 실행이 차단됨. 건 사람 %s, 이유 %s", botID, by, reason)
}
