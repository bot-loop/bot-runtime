// Package budget은 봇 정의의 budget을 실행 중에 지키게 한다.
package budget

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

// 측정값이 아닌 설계 값이다. 대기 간격은 slotLease보다 짧아야 기다리는 실행이 대기 수에서 빠지지 않는다.
const (
	slotLease   = time.Minute
	slotCall    = 10 * time.Second // DB 호출 활동 하나의 시간
	slotPoll    = time.Second      // 첫 대기. 두 배씩 늘린다
	slotPollMax = 15 * time.Second
)

// SlotHeartbeatTimeout은 Hold를 쓰는 활동의 HeartbeatTimeout이다.
// 임대의 절반이라 워커가 죽으면 임대가 끝나기 전에 같은 자리로 다시 시도한다.
const SlotHeartbeatTimeout = slotLease / 2

// SlotWaitTimeout은 startBy까지 자리를 받지 못한 실행의 ApplicationError 종류다.
const SlotWaitTimeout = "slot_wait_timeout"

const (
	acquireSlot = "budget.acquire_slot"
	releaseSlot = "budget.release_slot"
)

var errSlotLost = temporal.NewNonRetryableApplicationError("실행 자리의 임대가 끝남", "slot_lost", nil)

func isSlotLost(err error) bool {
	var app *temporal.ApplicationError
	return errors.As(err, &app) && app.Type() == "slot_lost"
}

// Limits는 동시에 도는 실행 수의 상한이다.
type Limits struct {
	Bot   int // 정의의 budget.max_concurrency
	Total int // runtime.yaml의 max_total_concurrency
}

// Slots는 봇별·전체 동시 실행의 자리다. 워커 여럿이 DB의 slot 표 하나를 함께 쓴다.
type Slots struct {
	pool   *pgxpool.Pool
	limits func(botID string) (Limits, error)
	lease  time.Duration
}

// OpenSlots는 연결 풀을 연다. limits는 자리를 물을 때마다 불러서 바뀐 정의가 기다리는 실행에도 적용된다.
// limits의 오류는 다시 시도하므로 없는 봇이면 재시도하지 않는 ApplicationError를 돌려준다.
func OpenSlots(ctx context.Context, connString string, limits func(botID string) (Limits, error)) (*Slots, error) {
	pool, err := pgxpool.New(ctx, connString)
	if err != nil {
		return nil, fmt.Errorf("budget: 연결 설정: %w", err)
	}
	var migrated bool
	err = pool.QueryRow(ctx, "SELECT to_regproc('slot_acquire') IS NOT NULL").Scan(&migrated)
	if err == nil && !migrated {
		err = errors.New("마이그레이션이 적용되지 않음")
	}
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("budget: slot_acquire 확인: %w", err)
	}
	return &Slots{pool: pool, limits: limits, lease: slotLease}, nil
}

// Close는 연결 풀을 닫는다.
func (s *Slots) Close() { s.pool.Close() }

// Register는 WithSlot이 부르는 로컬 활동을 등록한다. WithSlot을 쓰는 워크플로의 워커에 등록한다.
func (s *Slots) Register(r worker.ActivityRegistry) {
	r.RegisterActivityWithOptions(s.acquire, activity.RegisterOptions{Name: acquireSlot})
	r.RegisterActivityWithOptions(s.release, activity.RegisterOptions{Name: releaseSlot})
}

// acquire는 자리를 얻었는지 돌려준다. 얻지 못하면 대기로 적힌다.
func (s *Slots) acquire(ctx context.Context, botID, holder string) (bool, error) {
	limits, err := s.limits(botID)
	if err != nil {
		return false, fmt.Errorf("budget: 봇 %s의 상한: %w", botID, err)
	}
	var granted bool
	err = s.pool.QueryRow(ctx, "SELECT slot_acquire($1, $2, $3, $4, $5)",
		botID, holder, limits.Bot, limits.Total, s.lease).Scan(&granted)
	if err != nil {
		return false, fmt.Errorf("budget: 자리 얻기: %w", err)
	}
	return granted, nil
}

// release는 자리나 대기를 지운다. 이미 반납했거나 회수된 holder면 아무것도 하지 않는다.
func (s *Slots) release(ctx context.Context, holder string) error {
	if _, err := s.pool.Exec(ctx, "DELETE FROM slot WHERE holder = $1", holder); err != nil {
		return fmt.Errorf("budget: 자리 반납: %w", err)
	}
	return nil
}

// renew는 임대를 늘리고 다음 갱신이 성공해야 하는 시각을 돌려준다.
// 그 시각은 임대가 끝나기 전이라 실행을 멈출 시간이 임대의 4분의 1만큼 남는다.
func (s *Slots) renew(ctx context.Context, holder string) (time.Time, error) {
	until := time.Now().Add(s.lease * 3 / 4)
	tag, err := s.pool.Exec(ctx,
		"UPDATE slot SET expires_at = now() + $2::interval WHERE holder = $1 AND running AND expires_at > now()",
		holder, s.lease)
	if err != nil {
		return time.Time{}, fmt.Errorf("budget: 임대 갱신: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return time.Time{}, errSlotLost
	}
	return until, nil
}

// Hold는 활동 안에서 임대를 갱신하고 heartbeat를 보내며 run을 실행한다.
// 갱신하지 못한 채 임대가 끝나 가면 run의 ctx를 취소한다. 다른 실행이 그 자리를 받을 수 있기 때문이다.
// 자리를 잃은 오류는 그대로 돌려줘야 WithSlot이 다시 기다린다.
func (s *Slots) Hold(ctx context.Context, holder string, run func(context.Context) error) error {
	until, err := s.renew(ctx, holder)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		s.keep(ctx, cancel, holder, until)
	}()
	defer func() { // run이 panic해도 갱신을 멈춘다
		cancel(nil)
		<-stopped
	}()
	if err = run(ctx); err != nil && context.Cause(ctx) == error(errSlotLost) {
		return errSlotLost
	}
	return err
}

func (s *Slots) keep(ctx context.Context, cancel context.CancelCauseFunc, holder string, until time.Time) {
	ticker := time.NewTicker(s.lease / 4)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		activity.RecordHeartbeat(ctx)
		call, stop := context.WithDeadline(ctx, until)
		next, err := s.renew(call, holder)
		stop()
		switch {
		case err == nil:
			until = next
		case isSlotLost(err) || !time.Now().Before(until):
			activity.GetLogger(ctx).Error("자리를 잃어 실행을 멈춤", "holder", holder, "error", err)
			cancel(errSlotLost)
			return
		}
	}
}

// SlotUsage는 봇 하나의 실행 수와 대기 수다.
type SlotUsage struct {
	BotID            string
	Running, Waiting int
}

// Usage는 실행 중이거나 기다리는 봇을 id 순서로 돌려준다.
func (s *Slots) Usage(ctx context.Context) ([]SlotUsage, error) {
	rows, err := s.pool.Query(ctx, `
SELECT bot_id, count(*) FILTER (WHERE running), count(*) FILTER (WHERE NOT running)
  FROM slot WHERE expires_at > now() GROUP BY bot_id ORDER BY bot_id`)
	if err != nil {
		return nil, fmt.Errorf("budget: 실행 수와 대기 수: %w", err)
	}
	usage, err := pgx.CollectRows(rows, pgx.RowToStructByPos[SlotUsage])
	if err != nil {
		return nil, fmt.Errorf("budget: 실행 수와 대기 수: %w", err)
	}
	return usage, nil
}

// WithSlot은 워크플로에서 자리를 얻은 뒤 run을 부르고 끝나면 반납한다. run은 holder를 활동에 넘기고 활동은 Hold로 감싼다.
// 상한에 닿아 있으면 타이머로 기다린다. startBy(작업의 deadline에서 timeout을 뺀 시각)가 지나면 SlotWaitTimeout이다.
// 실행하다 자리를 잃으면 다시 기다려 run을 처음부터 부른다.
func WithSlot(ctx workflow.Context, botID string, startBy time.Time, run func(ctx workflow.Context, holder string) error) error {
	for {
		var holder string
		err := workflow.SideEffect(ctx, func(workflow.Context) any { return rand.Text() }).Get(&holder)
		if err != nil {
			return err
		}
		if err = waitSlot(ctx, botID, holder, startBy); err == nil {
			err = run(ctx, holder)
		}
		giveBack(ctx, holder)
		if !isSlotLost(err) {
			return err
		}
	}
}

func waitSlot(ctx workflow.Context, botID, holder string, startBy time.Time) error {
	for wait := slotPoll; ; wait = min(wait*2, slotPollMax) {
		left := startBy.Sub(workflow.Now(ctx))
		if left <= 0 {
			return temporal.NewNonRetryableApplicationError("동시 실행 상한에서 기다리다 시작할 시각이 지남", SlotWaitTimeout, nil)
		}
		var granted bool
		err := workflow.ExecuteLocalActivity(slotActivity(ctx, left), acquireSlot, botID, holder).Get(ctx, &granted)
		if err != nil || granted {
			return err
		}
		if err := workflow.Sleep(ctx, min(wait, left)); err != nil {
			return err
		}
	}
}

// giveBack은 워크플로가 취소돼도 반납한다. 실패하면 임대가 끝날 때 회수된다.
func giveBack(ctx workflow.Context, holder string) {
	ctx, cancel := workflow.NewDisconnectedContext(ctx)
	defer cancel()
	if err := workflow.ExecuteLocalActivity(slotActivity(ctx, slotLease), releaseSlot, holder).Get(ctx, nil); err != nil {
		workflow.GetLogger(ctx).Error("자리를 반납하지 못해 임대 만료를 기다림", "holder", holder, "error", err)
	}
}

// slotActivity가 로컬 활동인 이유: 큐의 동시 활동 수는 정의의 상한 합이라 실행이 그 수를 다 쓰면 보통 활동은 시작되지 못한다.
func slotActivity(ctx workflow.Context, total time.Duration) workflow.Context {
	return workflow.WithLocalActivityOptions(ctx, workflow.LocalActivityOptions{
		StartToCloseTimeout:    slotCall,
		ScheduleToCloseTimeout: total,
		RetryPolicy:            &temporal.RetryPolicy{MaximumInterval: slotPollMax},
	})
}
