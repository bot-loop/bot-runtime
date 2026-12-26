// Package workflow는 task.v1 워크플로가 함께 쓰는 규칙이다.
// 워크플로의 계약은 docs/design/tasks/rt-task-workflow.md, 긴 실행을 새 실행으로 넘기는 계약은 docs/design/tasks/rt-can.md.
package workflow

import (
	"fmt"

	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/bot-loop/bot-runtime/task"
)

// 히스토리가 둘 중 하나에 닿으면 새 실행으로 넘긴다. 서버는 10,240건이나 10MiB부터 경고하고 51,200건이나 50MiB에서 실행을 끝낸다.
const (
	MaxEvents = 10_000
	MaxBytes  = 10 << 20
)

// MaxState는 넘기는 상태의 상한이다. 이보다 큰 값은 claim.Store에 두고 참조를 넘긴다.
const MaxState = task.MaxBodyBytes

// ErrTypeState는 상태를 넘길 수 없어 실패한 실행의 ApplicationError 종류다.
const ErrTypeState = "continue_state"

// Signals는 신호를 처리기에 나누고, 처리하지 않은 신호가 없을 때만 새 실행으로 넘긴다.
// 넘길 수 있는 워크플로는 신호를 모두 OnSignal로 받는다. 채널에서 바로 읽으면 받는 중인 신호를 여기서 알 수 없다.
type Signals struct {
	handled map[string]bool
	running int
}

// OnSignal은 name 신호를 온 순서대로 하나씩 handle에 넘긴다. 워크플로를 시작하자마자 부른다.
func OnSignal[T any](ctx workflow.Context, s *Signals, name string, handle func(workflow.Context, T)) {
	if s.handled == nil {
		s.handled = map[string]bool{}
	}
	s.handled[name] = true
	signals := workflow.GetSignalChannel(ctx, name)
	workflow.Go(ctx, func(ctx workflow.Context) {
		waiting, cancel := workflow.NewDisconnectedContext(ctx) // 취소를 정리하는 동안 온 신호도 처리한다
		defer cancel()
		// Receive로 기다리면 SDK가 채널에서 꺼낸 신호를 이 고루틴이 받기 전에 Continue가 먼저 돌아 신호를 잃는다.
		for workflow.Await(waiting, func() bool { return signals.Len() > 0 }) == nil {
			var v T
			if !signals.ReceiveAsync(&v) {
				continue // SDK가 해석하지 못해 버린 신호
			}
			s.running++
			handle(ctx, v)
			s.running--
		}
	})
}

// Due는 새 실행으로 넘길 때가 됐는지다. 워크플로가 기다리는 조건에 함께 넣는다.
// OnSignal로 받지 않는 신호가 남아 있으면 false다. 넘기면 그 신호를 잃는다.
func (s *Signals) Due(ctx workflow.Context) bool {
	info := workflow.GetInfo(ctx)
	return (info.GetContinueAsNewSuggested() || info.GetCurrentHistoryLength() >= MaxEvents || info.GetCurrentHistorySize() >= MaxBytes) &&
		!s.stray(ctx)
}

// Continue는 Due면 신호와 업데이트의 처리기가 모두 끝나기를 기다려 Continue-As-New 오류를 돌려준다. 워크플로는 이 오류를 그대로 돌려준다.
// nil이면 이 실행을 계속한다. 새 실행은 같은 워크플로이고 인자는 t와 state의 결과다. state는 처리기가 모두 끝난 뒤에 부른다.
func (s *Signals) Continue(ctx workflow.Context, t task.Task, state func() any) error {
	if !s.Due(ctx) {
		return nil
	}
	if err := workflow.Await(ctx, func() bool { return s.idle(ctx) || s.stray(ctx) }); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil { // 취소 요청은 새 실행으로 넘어가지 않는다
		return err
	}
	if s.stray(ctx) {
		return nil
	}
	next := state()
	p, err := converter.GetDefaultDataConverter().ToPayload(next)
	if err != nil {
		return temporal.NewNonRetryableApplicationError("새 실행에 넘길 상태를 JSON으로 바꾸지 못함", ErrTypeState, err)
	}
	if size := len(p.GetData()); size > MaxState {
		return temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("새 실행에 넘길 상태가 %d바이트로 상한 %d를 넘음", size, MaxState), ErrTypeState, nil)
	}
	return workflow.NewContinueAsNewError(ctx, workflow.GetInfo(ctx).WorkflowType.Name, t, next)
}

func (s *Signals) idle(ctx workflow.Context) bool {
	return s.running == 0 && len(workflow.GetUnhandledSignalNames(ctx)) == 0 && workflow.AllHandlersFinished(ctx)
}

// stray는 OnSignal로 받지 않는 신호가 남아 있는지다.
func (s *Signals) stray(ctx workflow.Context) bool {
	for _, name := range workflow.GetUnhandledSignalNames(ctx) {
		if !s.handled[name] {
			return true
		}
	}
	return false
}
