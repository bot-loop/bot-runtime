package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"

	"github.com/bot-loop/bot-runtime/inbox"
	"github.com/bot-loop/bot-runtime/task"
)

// WorkflowType은 작업 하나를 실행하는 워크플로의 이름이다. 인자는 task.Task 하나다.
const WorkflowType = "task.v1"

// 측정값이 아닌 설계 값이다.
const (
	pageSize     = 20 // 본문이 하나에 2MiB까지라 한 번에 읽는 양을 작게 둔다
	pollEvery    = time.Second
	startTimeout = 10 * time.Second // SDK가 안에서 다시 시도하는 시간까지 포함한다
	minRetry     = time.Second
	maxRetry     = time.Minute
)

type store interface {
	Cursor(ctx context.Context, consumer string) (int64, error)
	Read(ctx context.Context, after int64, limit int) (inbox.Page, error)
	Advance(ctx context.Context, consumer string, page inbox.Page) error
}

type starter interface {
	ExecuteWorkflow(ctx context.Context, o client.StartWorkflowOptions, workflow any, args ...any) (client.WorkflowRun, error)
}

// Dispatcher는 inbox의 이벤트로 봇마다 워크플로를 한 번씩 시작한다. 모든 필드가 필수다.
// 같은 커서를 쓰는 프로세스를 여럿 띄워도 된다.
type Dispatcher struct {
	Index    func() *Index                                // 페이지마다 부른다
	Queue    func(botID string) (string, error)           // Index와 같은 고루틴에서 부른다
	Inbox    store                                        // *inbox.Store
	Temporal starter                                      // client.Client
	Blocked  func(ctx context.Context, botID string) bool // (*Blocks).StartBlocked. 작업마다 시작하기 직전에 부른다
	Log      *slog.Logger
}

// Run은 ctx가 끝나면 nil을 돌려준다. 오류는 이벤트와 관계없는 바이너리 결함이다.
// 읽기, 시작, 커서 옮기기가 실패하면 커서부터 다시 읽으므로 프로세스가 죽었다 살아난 것과 같은 길을 간다.
func (d *Dispatcher) Run(ctx context.Context) error {
	retry := minRetry
	for ctx.Err() == nil {
		after, page, err := d.read(ctx)
		if err == nil && page.Next != after {
			var r Result
			if r, err = d.Index().Route(page); err != nil {
				return err
			}
			err = d.start(ctx, page, r)
		}
		switch {
		case ctx.Err() != nil || errors.Is(err, inbox.ErrCursorBackward): // 다른 프로세스가 먼저 옮겼으면 바로 이어 읽는다
		case err != nil:
			d.Log.Error("커서를 두고 다시 시도함", "error", err, "wait", retry.String())
			sleep(ctx, retry)
			retry = min(2*retry, maxRetry)
			continue
		case page.Next == after:
			sleep(ctx, pollEvery)
		}
		retry = minRetry
	}
	return nil
}

func (d *Dispatcher) read(ctx context.Context) (after int64, page inbox.Page, err error) {
	if after, err = d.Inbox.Cursor(ctx, inbox.ConsumerDispatcher); err != nil {
		return 0, inbox.Page{}, err
	}
	page, err = d.Inbox.Read(ctx, after, pageSize)
	return after, page, err
}

// start는 page를 나눈 r에서 차단되지 않은 작업을 모두 시작한 뒤에만 커서를 옮긴다. 먼저 옮기고 죽으면 남은 작업이 사라진다.
func (d *Dispatcher) start(ctx context.Context, page inbox.Page, r Result) error {
	for _, t := range r.Tasks {
		if d.Blocked(ctx, t.BotID) { // 커서를 붙들면 다른 봇까지 멈추므로 버린다
			d.Log.Warn("blocked", "task_id", t.TaskID, "bot_version", t.BotVersion, "inbox_id", t.EventRef.InboxID)
			continue
		}
		if err := d.startWorkflow(ctx, t); err != nil {
			return fmt.Errorf("dispatch: 작업 %s 시작: %w", t.TaskID, err)
		}
	}
	if err := d.Inbox.Advance(ctx, inbox.ConsumerDispatcher, page); err != nil {
		return err
	}
	r.Log(d.Log)
	return nil
}

func (d *Dispatcher) startWorkflow(ctx context.Context, t task.Task) error {
	queue, err := d.Queue(t.BotID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	_, err = d.Temporal.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID:                       t.TaskID,
		TaskQueue:                queue,
		WorkflowIDReusePolicy:    enums.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
		WorkflowIDConflictPolicy: enums.WORKFLOW_ID_CONFLICT_POLICY_FAIL,
		// 기본값이면 SDK가 이미 시작됨 오류를 감춰 새로 시작한 것과 구분할 수 없다.
		WorkflowExecutionErrorWhenAlreadyStarted: true,
	}, WorkflowType, t)
	msg := "started"
	var already *serviceerror.WorkflowExecutionAlreadyStarted
	if errors.As(err, &already) {
		msg = "already_started"
	} else if err != nil {
		return err
	}
	d.Log.Info(msg, "task_id", t.TaskID, "bot_version", t.BotVersion, "inbox_id", t.EventRef.InboxID)
	return nil
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
