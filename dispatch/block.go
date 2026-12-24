package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"

	"github.com/bot-loop/bot-runtime/task"
)

// AllBots는 봇 id 자리에 적어 모든 봇을 가리킨다.
const AllBots = "*"

// Scope는 차단이 막는 동작이다.
type Scope string

// 차단의 범위. 둘은 서로 영향을 주지 않는다.
const (
	ScopeStart      Scope = "start"      // 새 실행
	ScopeUnapproved Scope = "unapproved" // 사람 승인이 없는 게시와 쓰기. 정책 승인도 여기에 든다
)

// 측정값이 아닌 설계 값이다.
const (
	blockTimeout = 2 * time.Second // 차단 목록을 한 번 읽는 시간
	cancelPasses = 5               // 방금 시작한 실행은 Temporal의 목록에 늦게 나온다
	cancelEvery  = time.Second
)

// ErrNotBlocked는 풀 차단이 없을 때의 오류다.
var ErrNotBlocked = errors.New("dispatch: 걸린 차단이 없음")

// Block은 걸려 있는 차단 하나다.
type Block struct {
	BotID  string // AllBots면 모든 봇
	Scope  Scope
	By     string
	Reason string
	At     time.Time
	Until  *time.Time // 없으면 풀 때까지
}

// Blocks는 DB의 차단 목록이다. 물을 때마다 다시 읽어 배포나 재시작 없이 바로 적용된다.
type Blocks struct {
	pool *pgxpool.Pool
	log  *slog.Logger
	now  func() time.Time
	read func(context.Context) ([]Block, error)

	mu   sync.Mutex
	last []Block // 마지막으로 읽은 목록
}

// OpenBlocks는 연결 풀을 열고 목록을 한 번 읽는다. 처음 읽기가 실패하면 지킬 이전 상태가 없으므로 오류다.
func OpenBlocks(ctx context.Context, connString string, log *slog.Logger) (*Blocks, error) {
	pool, err := pgxpool.New(ctx, connString)
	if err != nil {
		return nil, fmt.Errorf("dispatch: 연결 설정: %w", err)
	}
	b := &Blocks{pool: pool, log: log, now: time.Now}
	b.read = b.Active
	if b.last, err = b.read(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return b, nil
}

// Close는 연결 풀을 닫는다.
func (b *Blocks) Close() { b.pool.Close() }

// Active는 지금 걸려 있는 차단을 건 순서로 돌려준다.
func (b *Blocks) Active(ctx context.Context) ([]Block, error) {
	rows, err := b.pool.Query(ctx,
		"SELECT bot_id, scope, blocked_by, reason, blocked_at, until FROM bot_block_active($1) ORDER BY id", b.now())
	if err != nil {
		return nil, fmt.Errorf("dispatch: 차단 목록: %w", err)
	}
	active, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Block])
	if err != nil {
		return nil, fmt.Errorf("dispatch: 차단 목록: %w", err)
	}
	return active, nil
}

// Block은 차단을 건다. 이미 걸려 있어도 따로 남는다.
func (b *Blocks) Block(ctx context.Context, botID string, scope Scope, by, reason string) error {
	_, err := b.pool.Exec(ctx, "INSERT INTO bot_block (bot_id, scope, blocked_by, reason, blocked_at) VALUES ($1, $2, $3, $4, $5)",
		botID, scope, by, reason, b.now())
	if err != nil {
		return fmt.Errorf("dispatch: 봇 %s 차단: %w", botID, err)
	}
	return nil
}

// Unblock은 botID에 걸린 scope의 차단을 모두 푼다. 예산이 건 것도 푼다. 모든 봇에 건 차단은 AllBots로만 풀린다.
func (b *Blocks) Unblock(ctx context.Context, botID string, scope Scope, by string) error {
	tag, err := b.pool.Exec(ctx, `
UPDATE bot_block SET released_by = $3, released_at = $4
 WHERE id IN (SELECT id FROM bot_block_active($4) WHERE bot_id = $1 AND scope = $2)`, botID, scope, by, b.now())
	if err != nil {
		return fmt.Errorf("dispatch: 봇 %s 차단 풀기: %w", botID, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: 봇 %s, 범위 %s", ErrNotBlocked, botID, scope)
	}
	return nil
}

// blocked는 목록을 다시 읽어 확인한다. 읽지 못하면 마지막으로 읽은 목록을 쓴다.
// 실패를 차단 없음으로 보면 DB가 흔들릴 때 멈춘 봇이 다시 돌고, 모두 차단으로 보면 멀쩡한 봇이 멈춘다.
func (b *Blocks) blocked(ctx context.Context, botID string, scope Scope) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	reading, cancel := context.WithTimeout(ctx, blockTimeout)
	defer cancel()
	if active, err := b.read(reading); err == nil {
		b.last = active
	} else if ctx.Err() == nil {
		b.log.Error("차단 목록을 읽지 못해 이전 목록을 씀", "error", err)
	}
	return slices.ContainsFunc(b.last, func(x Block) bool {
		return x.Scope == scope && (x.BotID == botID || x.BotID == AllBots)
	})
}

// StartBlocked는 봇의 새 실행이 막혀 있는지 본다. 실행을 시작하기 직전마다 부른다.
func (b *Blocks) StartBlocked(ctx context.Context, botID string) bool {
	return b.blocked(ctx, botID, ScopeStart)
}

// CheckApproval은 게시하거나 승인된 쓰기를 실행하기 직전에 부른다. 권한을 회수한 봇이면 사람 승인만 통과시킨다.
// approvers는 서명을 확인한 승인 문서 v2의 값이고, 승인 없이 게시하는 출력이면 비운다.
// 회수하지 않은 봇이면 nil이므로 task.CheckApprovers를 대신하지 않는다.
func (b *Blocks) CheckApproval(ctx context.Context, botID string, approvers []string) error {
	if !b.blocked(ctx, botID, ScopeUnapproved) {
		return nil
	}
	// 외부 글을 읽은 실행으로 다루면 정책 승인이 거부된다. 액션이 비어 있어 그 규칙의 예외에도 걸리지 않는다.
	if err := task.CheckApprovers([]string{"revoked"}, "", "", approvers); err != nil {
		return fmt.Errorf("dispatch: 봇 %s의 무승인 동작 권한이 회수됨: %w", botID, err)
	}
	return nil
}

type canceler interface {
	ListWorkflow(ctx context.Context, r *workflowservice.ListWorkflowExecutionsRequest) (*workflowservice.ListWorkflowExecutionsResponse, error)
	CancelWorkflow(ctx context.Context, workflowID, runID string) error
}

// Cancel은 봇의 진행 중인 실행에 취소를 요청하고 그 수를 돌려준다. temporal은 client.Client다.
// 새 실행은 막지 않으므로 함께 멈추려면 Block을 먼저 부른다. 누가 했는지 남기지 못하면 취소하지 않는다.
func (b *Blocks) Cancel(ctx context.Context, temporal canceler, botID, by, reason string) (int, error) {
	_, err := b.pool.Exec(ctx, "INSERT INTO bot_cancel (bot_id, canceled_by, reason, canceled_at) VALUES ($1, $2, $3, $4)",
		botID, by, reason, b.now())
	if err != nil {
		return 0, fmt.Errorf("dispatch: 봇 %s 취소 기록: %w", botID, err)
	}
	return cancelRuns(ctx, temporal, botID)
}

func cancelRuns(ctx context.Context, temporal canceler, botID string) (int, error) {
	query := `ExecutionStatus = "Running"`
	if botID != AllBots { // 워크플로 ID는 이벤트와 예약 모두 봇 id와 콜론으로 시작한다
		query += fmt.Sprintf(` AND WorkflowId STARTS_WITH "%s:"`, botID)
	}
	asked := map[string]bool{} // 취소를 받은 실행도 정리가 끝날 때까지 목록에 남는다
	var err error
	for pass := range cancelPasses {
		if pass > 0 {
			sleep(ctx, cancelEvery)
		}
		// 앞에서 실패한 것은 다음 차례에 다시 하므로 마지막 차례의 오류만 남긴다.
		err = cancelPass(ctx, temporal, query, asked)
	}
	return len(asked), err
}

func cancelPass(ctx context.Context, temporal canceler, query string, asked map[string]bool) error {
	var errs []error
	for r := (&workflowservice.ListWorkflowExecutionsRequest{Query: query}); ; {
		page, err := temporal.ListWorkflow(ctx, r)
		if err != nil {
			return errors.Join(append(errs, fmt.Errorf("dispatch: 진행 중인 실행 목록: %w", err))...)
		}
		for _, e := range page.GetExecutions() {
			id, run := e.GetExecution().GetWorkflowId(), e.GetExecution().GetRunId()
			if asked[run] {
				continue
			}
			err := temporal.CancelWorkflow(ctx, id, run)
			if _, ended := errors.AsType[*serviceerror.NotFound](err); ended { // 그 사이 끝난 실행
				continue
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("dispatch: 실행 %s 취소: %w", id, err))
				continue
			}
			asked[run] = true
		}
		if r.NextPageToken = page.GetNextPageToken(); len(r.NextPageToken) == 0 {
			return errors.Join(errs...)
		}
	}
}
