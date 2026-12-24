package dispatch

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/api/serviceerror"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"

	"github.com/bot-loop/bot-runtime/task"
)

// fakeBlocks는 DB 대신 list를 읽는다. fail이 있으면 읽기가 실패한다.
type fakeBlocks struct {
	*Blocks
	list []Block
	fail error
	log  bytes.Buffer
}

func newFakeBlocks(list ...Block) *fakeBlocks {
	f := &fakeBlocks{list: list}
	f.Blocks = &Blocks{log: slog.New(slog.NewTextHandler(&f.log, nil)), last: list}
	f.read = func(context.Context) ([]Block, error) { return f.list, f.fail }
	return f
}

func TestBlock_DispatcherStartsNothing(t *testing.T) {
	x := open300(t).Index()
	for name, c := range map[string]struct {
		blocks []Block
		want   []string
	}{
		"봇 하나":      {[]Block{{BotID: "bot-001", Scope: ScopeStart}}, []string{"bot-002:slack:key-2"}},
		"모든 봇":      {[]Block{{BotID: AllBots, Scope: ScopeStart}}, nil},
		"다른 범위의 차단": {[]Block{{BotID: AllBots, Scope: ScopeUnapproved}}, []string{"bot-001:slack:key-1", "bot-002:slack:key-2"}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFixture(t, x, mention("C001", ""), mention("C002", ""))
				f.Blocked = newFakeBlocks(c.blocks...).StartBlocked
				f.runFor(t, 3*time.Second/2)
				if got := slices.Sorted(maps.Keys(f.temporal.started)); !slices.Equal(got, c.want) {
					t.Errorf("시작한 실행 %v, 기대값 %v", got, c.want)
				}
				// 막힌 이벤트가 커서를 붙들면 다른 봇도 멈춘다
				if f.inbox.cursor != 2 || f.logged("msg=blocked ") != 2-len(c.want) {
					t.Errorf("커서 %d, 로그\n%s", f.inbox.cursor, f.log)
				}
			})
		})
	}
}

// 봇 넷에 나누는 이벤트에서 둘을 시작한 뒤 차단하면 나머지 둘은 시작하지 않는다.
func TestBlock_WhileStartingPage(t *testing.T) {
	x := open300(t).Index()
	synctest.Test(t, func(t *testing.T) {
		f, b := newFixture(t, x, mention("C0SHARED", "")), newFakeBlocks()
		f.Blocked = b.StartBlocked
		f.temporal.answer = func(_ context.Context, bot string, _ time.Duration) error {
			if bot == "bot-002" {
				b.list = []Block{{BotID: AllBots, Scope: ScopeStart}}
			}
			return nil
		}
		f.runFor(t, time.Second/2)
		if want := []string{"bot-001:slack:key-1", "bot-002:slack:key-1"}; !slices.Equal(slices.Sorted(maps.Keys(f.temporal.started)), want) {
			t.Errorf("시작한 실행 %v, 기대값 %v", f.temporal.started, want)
		}
	})
}

func TestBlock_ReadFailureKeepsLastList(t *testing.T) {
	broken := errors.New("DB 멈춤")
	b := newFakeBlocks(Block{BotID: "a", Scope: ScopeStart}, Block{BotID: "a", Scope: ScopeUnapproved})
	check := func(when string, blocked bool) {
		t.Helper()
		if got := b.StartBlocked(t.Context(), "a"); got != blocked {
			t.Errorf("%s: 새 실행 차단 %v", when, got)
		}
		if got := b.CheckApproval(t.Context(), "a", nil) != nil; got != blocked {
			t.Errorf("%s: 무승인 동작 거부 %v", when, got)
		}
		if b.StartBlocked(t.Context(), "b") {
			t.Errorf("%s: 차단하지 않은 봇을 막음", when)
		}
	}
	check("차단됨", true)
	b.list, b.fail = nil, broken
	check("차단된 뒤 읽기 실패", true)
	if got := strings.Count(b.log.String(), "DB 멈춤"); got != 3 {
		t.Errorf("오류 로그 %d줄\n%s", got, b.log.String())
	}
	b.fail = nil
	check("풀림", false)
	b.list, b.fail = []Block{{BotID: AllBots, Scope: ScopeStart}}, broken
	check("풀린 뒤 읽기 실패", false)
}

func TestBlock_HungReadKeepsLastList(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newFakeBlocks(Block{BotID: "a", Scope: ScopeStart})
		b.read = func(ctx context.Context) ([]Block, error) { <-ctx.Done(); return nil, ctx.Err() }
		began := time.Now()
		if !b.StartBlocked(t.Context(), "a") || time.Since(began) != blockTimeout {
			t.Errorf("%v 뒤에 차단이 풀리거나 늦게 답함", time.Since(began))
		}
	})
}

func TestBlock_CheckApproval(t *testing.T) {
	policy := []string{"policy:post_review_comment@1"}
	for name, c := range map[string]struct {
		scope     Scope
		approvers []string
		want      error
	}{
		"회수 전 승인 없음": {ScopeStart, nil, nil},
		"회수 전 정책 승인": {ScopeStart, policy, nil},
		"승인 없음":      {ScopeUnapproved, nil, task.ErrNotApproved},
		"정책 승인":      {ScopeUnapproved, policy, task.ErrHumanApproval},
		"정책과 사람":     {ScopeUnapproved, append(policy, "user:reviewer"), task.ErrHumanApproval},
		"사람 승인":      {ScopeUnapproved, []string{"user:reviewer"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			b := newFakeBlocks(Block{BotID: "a", Scope: c.scope})
			if err := b.CheckApproval(t.Context(), "a", c.approvers); !errors.Is(err, c.want) {
				t.Errorf("오류 %v, 기대값 %v", err, c.want)
			}
			if err := b.CheckApproval(t.Context(), "b", nil); err != nil {
				t.Errorf("회수하지 않은 봇의 오류 %v", err)
			}
		})
	}
}

// fakeRuns는 진행 중인 실행의 목록이다. 한 쪽에 하나씩 돌려주고, 취소를 받은 실행도 목록에 남긴다.
type fakeRuns struct {
	runs     []string
	queries  []string
	canceled []string
	onList   func(pass int) error
	onCancel func(id string) error
	passes   int
}

func (f *fakeRuns) ListWorkflow(_ context.Context, r *workflowservice.ListWorkflowExecutionsRequest) (*workflowservice.ListWorkflowExecutionsResponse, error) {
	at := 0
	if len(r.NextPageToken) > 0 {
		at = int(r.NextPageToken[0])
	} else {
		f.passes++
		f.queries = append(f.queries, r.Query)
		if f.onList != nil {
			if err := f.onList(f.passes); err != nil {
				return nil, err
			}
		}
	}
	page := &workflowservice.ListWorkflowExecutionsResponse{}
	if at < len(f.runs) {
		page.Executions = []*workflowpb.WorkflowExecutionInfo{{
			Execution: &commonpb.WorkflowExecution{WorkflowId: f.runs[at], RunId: "run-" + f.runs[at]},
		}}
		if at+1 < len(f.runs) {
			page.NextPageToken = []byte{byte(at + 1)}
		}
	}
	return page, nil
}

func (f *fakeRuns) CancelWorkflow(_ context.Context, id, run string) error {
	if run != "run-"+id {
		return errors.New("다른 실행")
	}
	if f.onCancel != nil {
		if err := f.onCancel(id); err != nil {
			return err
		}
	}
	f.canceled = append(f.canceled, id)
	return nil
}

func TestBlockCancel(t *testing.T) {
	broken := errors.New("연결 끊김")
	for name, c := range map[string]struct {
		edit func(*fakeRuns)
		want []string
		err  error
	}{
		"모두 한 번씩": {func(*fakeRuns) {}, []string{"a:1", "a:2", "a:3"}, nil},
		"목록에 늦게 나온 실행": {func(f *fakeRuns) {
			f.onList = func(pass int) error {
				if pass == 3 {
					f.runs = append(f.runs, "a:late")
				}
				return nil
			}
		}, []string{"a:1", "a:2", "a:3", "a:late"}, nil},
		"목록을 읽지 못했다가 읽음": {func(f *fakeRuns) {
			f.onList = func(pass int) error {
				if pass < 3 {
					return broken
				}
				return nil
			}
		}, []string{"a:1", "a:2", "a:3"}, nil},
		"하나를 취소하지 못했다가 취소함": {func(f *fakeRuns) {
			f.onCancel = func(id string) error {
				if id == "a:1" && f.passes < 2 {
					return broken
				}
				return nil
			}
		}, []string{"a:2", "a:3", "a:1"}, nil},
		"끝까지 취소하지 못함": {func(f *fakeRuns) {
			f.onCancel = func(id string) error {
				if id == "a:2" {
					return broken
				}
				return nil
			}
		}, []string{"a:1", "a:3"}, broken},
		"그 사이 끝난 실행": {func(f *fakeRuns) {
			f.onCancel = func(id string) error {
				if id == "a:2" {
					return serviceerror.NewNotFound("끝남")
				}
				return nil
			}
		}, []string{"a:1", "a:3"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := &fakeRuns{runs: []string{"a:1", "a:2", "a:3"}}
				c.edit(f)
				n, err := cancelRuns(t.Context(), f, "a")
				if n != len(c.want) || !slices.Equal(f.canceled, c.want) || !errors.Is(err, c.err) {
					t.Errorf("취소 %d개 %v, 오류 %v. 기대값 %v, %v", n, f.canceled, err, c.want, c.err)
				}
				if want := `ExecutionStatus = "Running" AND WorkflowId STARTS_WITH "a:"`; f.queries[0] != want {
					t.Errorf("질의 %s, 기대값 %s", f.queries[0], want)
				}
			})
		})
	}
}
