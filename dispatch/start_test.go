package dispatch

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"

	"github.com/bot-loop/bot-runtime/event"
	"github.com/bot-loop/bot-runtime/inbox"
	"github.com/bot-loop/bot-runtime/task"
)

// fakeInbox는 행을 하나씩 읽는 inbox다. fail은 부를 때마다 앞에서 하나씩 쓰고 nil이면 성공한다.
type fakeInbox struct {
	rows   []inbox.Row
	cursor int64
	fail   map[string][]error
	calls  []string
}

func (f *fakeInbox) call(name string) error {
	f.calls = append(f.calls, name)
	if len(f.fail[name]) == 0 {
		return nil
	}
	err := f.fail[name][0]
	f.fail[name] = f.fail[name][1:]
	return err
}

func (f *fakeInbox) Cursor(_ context.Context, consumer string) (int64, error) {
	if consumer != inbox.ConsumerDispatcher {
		return 0, errors.New("다른 소비자의 커서")
	}
	return f.cursor, f.call("cursor")
}

func (f *fakeInbox) Read(_ context.Context, after int64, _ int) (inbox.Page, error) {
	if err := f.call("read"); err != nil {
		return inbox.Page{}, err
	}
	for _, row := range f.rows {
		if row.ID > after {
			return inbox.Page{Rows: []inbox.Row{row}, Next: row.ID}, nil
		}
	}
	return inbox.Page{Next: after}, nil
}

func (f *fakeInbox) Advance(_ context.Context, consumer string, page inbox.Page) error {
	if consumer != inbox.ConsumerDispatcher {
		return errors.New("다른 소비자의 커서")
	}
	if err := f.call("advance"); err != nil {
		return err
	}
	f.cursor = page.Next
	return nil
}

type startCall struct {
	after    time.Duration // Run을 부른 뒤 지난 시간
	options  client.StartWorkflowOptions
	workflow any
	args     []any
}

// fakeTemporal은 answer가 nil을 돌려주면 시작하고, 이미 시작한 ID는 서버처럼 거부한다.
type fakeTemporal struct {
	calls   []startCall
	started map[string]bool
	answer  func(ctx context.Context, bot string, after time.Duration) error
	began   time.Time
}

func (f *fakeTemporal) ExecuteWorkflow(ctx context.Context, o client.StartWorkflowOptions, workflow any, args ...any) (client.WorkflowRun, error) {
	after := time.Since(f.began)
	f.calls = append(f.calls, startCall{after, o, workflow, args})
	bot, _, _ := strings.Cut(o.ID, ":")
	if err := f.answer(ctx, bot, after); err != nil {
		return nil, err
	}
	if f.started[o.ID] {
		return nil, serviceerror.NewWorkflowExecutionAlreadyStarted("이미 시작됨", "", "")
	}
	f.started[o.ID] = true
	return nil, nil
}

// times는 봇을 시작하려 한 시각이다.
func (f *fakeTemporal) times(bot string) []time.Duration {
	var at []time.Duration
	for _, c := range f.calls {
		if strings.HasPrefix(c.options.ID, bot+":") {
			at = append(at, c.after)
		}
	}
	return at
}

func noBlocks(context.Context, string) bool { return false }

type fixture struct {
	*Dispatcher
	inbox    *fakeInbox
	temporal *fakeTemporal
	log      *bytes.Buffer
}

func newFixture(t *testing.T, x *Index, received ...event.Received) *fixture {
	t.Helper()
	f := &fixture{
		inbox: &fakeInbox{rows: page(t, received...).Rows, fail: map[string][]error{}},
		temporal: &fakeTemporal{
			started: map[string]bool{},
			answer:  func(context.Context, string, time.Duration) error { return nil },
		},
		log: &bytes.Buffer{},
	}
	f.Dispatcher = &Dispatcher{
		Index: func() *Index { return x }, Queue: func(id string) (string, error) { return "queue-" + id, nil },
		Inbox: f.inbox, Temporal: f.temporal, Blocked: noBlocks, Log: slog.New(slog.NewTextHandler(f.log, nil)),
	}
	return f
}

// runFor는 Run을 d 동안 실행한다. 기다리는 중에도 ctx가 끝나면 바로 돌아와야 한다.
func (f *fixture) runFor(t *testing.T, d time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	defer cancel()
	f.temporal.began = time.Now()
	if err := f.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(f.temporal.began); took != d {
		t.Errorf("%v 뒤에 돌아옴, 기대값 %v", took, d)
	}
}

func (f *fixture) logged(text string) int { return strings.Count(f.log.String(), text) }

func seconds(at ...int) []time.Duration {
	var d []time.Duration
	for _, s := range at {
		d = append(d, time.Duration(s)*time.Second)
	}
	return d
}

func TestDispatcher_StartOptions(t *testing.T) {
	x := open300(t).Index()
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, x, mention("C001", ""))
		f.runFor(t, time.Second/2)
		if len(f.temporal.calls) != 1 {
			t.Fatalf("시작 %d번", len(f.temporal.calls))
		}
		c := f.temporal.calls[0]
		if want := (client.StartWorkflowOptions{
			ID: "bot-001:slack:key-1", TaskQueue: "queue-bot-001",
			WorkflowIDReusePolicy:                    enums.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
			WorkflowIDConflictPolicy:                 enums.WORKFLOW_ID_CONFLICT_POLICY_FAIL,
			WorkflowExecutionErrorWhenAlreadyStarted: true,
		}); !reflect.DeepEqual(c.options, want) {
			t.Errorf("시작 옵션 %+v\n기대값 %+v", c.options, want)
		}
		if c.workflow != "task.v1" || len(c.args) != 1 || c.args[0].(task.Task).TaskID != c.options.ID {
			t.Errorf("워크플로 %v, 인자 %v", c.workflow, c.args)
		}
		if f.inbox.cursor != 1 || f.logged("msg=started task_id=bot-001:slack:key-1 ") != 1 {
			t.Errorf("커서 %d, 로그\n%s", f.inbox.cursor, f.log)
		}
	})
}

func TestDispatcher_AlreadyStartedMovesCursor(t *testing.T) {
	x := open300(t).Index()
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, x, mention("C001", ""), mention("C999", ""))
		f.temporal.started["bot-001:slack:key-1"] = true
		f.runFor(t, time.Second/2)
		if f.inbox.cursor != 2 || len(f.temporal.calls) != 1 {
			t.Errorf("커서 %d, 시작 %d번. 기대값 2, 1", f.inbox.cursor, len(f.temporal.calls))
		}
		if f.logged("msg=already_started task_id=bot-001:slack:key-1 ") != 1 || f.logged("msg=unrouted ") != 1 {
			t.Errorf("로그\n%s", f.log)
		}
	})
}

// 봇 넷에 나누는 첫 이벤트에서 셋째 봇을 200초 동안 시작하지 못하고, 둘째 이벤트에서 다시 실패한다.
func TestDispatcher_HoldsCursorAndBacksOff(t *testing.T) {
	x := open300(t).Index()
	unavailable := serviceerror.NewUnavailable("연결 실패")
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, x, mention("C0SHARED", ""), mention("C005", ""))
		f.temporal.answer = func(_ context.Context, bot string, after time.Duration) error {
			if bot == "bot-003" && after < 200*time.Second || bot == "bot-005" && after < 245*time.Second {
				if f.temporal.started["bot-004:slack:key-1"] != (bot == "bot-005") {
					t.Error("앞 작업을 시작하지 못했는데 다음 작업을 시작함")
				}
				if want := map[string]int64{"bot-003": 0, "bot-005": 1}[bot]; f.inbox.cursor != want {
					t.Errorf("%s를 시작하지 못했는데 커서 %d, 기대값 %d", bot, f.inbox.cursor, want)
				}
				return unavailable
			}
			return nil
		}
		f.runFor(t, 5*time.Minute)
		if got, want := f.temporal.times("bot-003"), seconds(0, 1, 3, 7, 15, 31, 63, 123, 183, 243); !slices.Equal(got, want) {
			t.Errorf("첫 이벤트를 시도한 시각 %v, 기대값 %v", got, want)
		}
		if got, want := f.temporal.times("bot-004"), seconds(243); !slices.Equal(got, want) {
			t.Errorf("남은 봇을 시작한 시각 %v, 기대값 %v", got, want)
		}
		// 성공하면 대기가 처음 값으로 돌아간다
		if got, want := f.temporal.times("bot-005"), seconds(243, 244, 246); !slices.Equal(got, want) {
			t.Errorf("둘째 이벤트를 시도한 시각 %v, 기대값 %v", got, want)
		}
		if f.inbox.cursor != 2 {
			t.Errorf("커서 %d, 기대값 2", f.inbox.cursor)
		}
	})
}

func TestDispatcher_HungStartTimesOut(t *testing.T) {
	x := open300(t).Index()
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, x, mention("C001", ""))
		f.temporal.answer = func(ctx context.Context, _ string, _ time.Duration) error {
			<-ctx.Done()
			return ctx.Err()
		}
		f.runFor(t, 12*time.Second)
		if got, want := f.temporal.times("bot-001"), seconds(0, 11); !slices.Equal(got, want) || f.inbox.cursor != 0 {
			t.Errorf("시도한 시각 %v, 커서 %d. 기대값 %v, 0", got, f.inbox.cursor, want)
		}
	})
}

func TestDispatcher_UnknownQueueHoldsCursor(t *testing.T) {
	x := open300(t).Index()
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, x, mention("C001", ""))
		f.Queue = func(string) (string, error) { return "", errors.New("큐 없음") }
		f.runFor(t, 2*time.Second)
		if f.inbox.cursor != 0 || len(f.temporal.calls) != 0 || f.logged("큐 없음") != 2 {
			t.Errorf("커서 %d, 시작 %d번, 로그\n%s", f.inbox.cursor, len(f.temporal.calls), f.log)
		}
	})
}

func TestDispatcher_InboxFailureRetries(t *testing.T) {
	x := open300(t).Index()
	for _, name := range []string{"cursor", "read", "advance"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFixture(t, x, mention("C999", ""))
				f.inbox.fail[name] = []error{errors.New("DB 멈춤"), errors.New("DB 멈춤")}
				f.runFor(t, 3500*time.Millisecond)
				if f.inbox.cursor != 1 || f.logged("DB 멈춤") != 2 {
					t.Errorf("커서 %d, 오류 로그 %d줄. 기대값 1, 2", f.inbox.cursor, f.logged("DB 멈춤"))
				}
				// 커서를 옮긴 뒤에 세지 않으면 advance에서 세 번 나온다
				if n := f.logged("msg=unrouted"); n != 1 {
					t.Errorf("작업이 되지 않은 이벤트를 %d번 셈\n%s", n, f.log)
				}
			})
		})
	}
}

// 다른 디스패처가 커서를 먼저 옮긴 경우다. 기다리지 않고 바로 다시 읽는다.
func TestDispatcher_CursorMovedByAnother(t *testing.T) {
	x := open300(t).Index()
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, x, mention("C999", ""))
		f.inbox.fail["advance"] = []error{inbox.ErrCursorBackward}
		f.runFor(t, time.Second/2)
		if f.inbox.cursor != 1 || f.logged("level=ERROR") != 0 || f.logged("msg=unrouted") != 1 {
			t.Errorf("커서 %d, 로그\n%s", f.inbox.cursor, f.log)
		}
	})
}

func TestDispatcher_PollsWithoutWriting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, &Index{})
		f.runFor(t, 2500*time.Millisecond)
		if want := []string{"cursor", "read", "cursor", "read", "cursor", "read"}; !slices.Equal(f.inbox.calls, want) {
			t.Errorf("새 이벤트가 없는 2.5초 동안 %v, 기대값 %v", f.inbox.calls, want)
		}
	})
}

func TestDispatcher_UsesLatestIndex(t *testing.T) {
	x := open300(t).Index()
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, x, mention("C001", ""))
		used := &Index{}
		f.Index = func() *Index { defer func() { used = x }(); return used }
		f.inbox.fail["advance"] = []error{errors.New("DB 멈춤")}
		f.runFor(t, 1500*time.Millisecond)
		if got, want := f.temporal.times("bot-001"), seconds(1); !slices.Equal(got, want) {
			t.Errorf("기다리는 동안 더해진 정의로 시작한 시각 %v, 기대값 %v", got, want)
		}
	})
}
