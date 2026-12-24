//go:build integration

package budget

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/bot-loop/bot-runtime/internal/testenv"
)

const migrations = "../migrations"

// openSlots는 워커 하나처럼 연결 풀을 따로 연다.
func openSlots(t *testing.T, db string, lease time.Duration, total int, bots map[string]int) *Slots {
	t.Helper()
	s, err := OpenSlots(t.Context(), db, func(botID string) (Limits, error) {
		return Limits{Bot: bots[botID], Total: total}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	s.lease = lease
	return s
}

func wantAcquire(t *testing.T, s *Slots, bot, holder string, want bool) {
	t.Helper()
	if got, err := s.acquire(t.Context(), bot, holder); err != nil || got != want {
		t.Fatalf("%s의 %s: 자리 %v, %v. 기대값 %v", bot, holder, got, err, want)
	}
}

func wantUsage(t *testing.T, s *Slots, want ...SlotUsage) {
	t.Helper()
	if got, err := s.Usage(t.Context()); err != nil || !slices.Equal(got, want) {
		t.Fatalf("실행 수와 대기 수 %v, %v. 기대값 %v", got, err, want)
	}
}

func release(t *testing.T, s *Slots, holder string) {
	t.Helper()
	if err := s.release(t.Context(), holder); err != nil {
		t.Fatal(err)
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("1분 안에 되지 않음: %s", what)
		}
	}
}

func TestSlot_1000ConcurrentStarts(t *testing.T) {
	const starts = 1000
	bots := map[string]int{"a": 5, "b": 3, "c": 2, "d": 1}
	for name, c := range map[string]struct{ total, granted int }{
		"봇별 상한": {100, 11},
		"전체 상한": {7, 7},
	} {
		t.Run(name, func(t *testing.T) {
			db := testenv.Postgres(t, migrations)
			workers := make([]*Slots, 4)
			for i := range workers {
				workers[i] = openSlots(t, db, time.Minute, c.total, bots)
			}
			// 셈은 자리를 받은 뒤에 늘리고 반납하기 전에 줄이므로 DB와 별개로 겹친 실행을 센다.
			var total atomic.Int64
			running := map[string]*atomic.Int64{}
			for bot := range bots {
				running[bot] = &atomic.Int64{}
			}
			begin := func(bot string) {
				if n := running[bot].Add(1); n > int64(bots[bot]) {
					t.Errorf("%s가 동시에 %d개 실행됨. 상한 %d", bot, n, bots[bot])
				}
				if n := total.Add(1); n > int64(c.total) {
					t.Errorf("전체 %d개 실행됨. 상한 %d", n, c.total)
				}
			}
			var granted [starts]bool
			each := func(run func(i int, s *Slots, bot, holder string) error) {
				var wg sync.WaitGroup
				for i := range starts {
					wg.Go(func() {
						if err := run(i, workers[i/4%4], string("abcd"[i%4]), strconv.Itoa(i)); err != nil {
							t.Error(err)
						}
					})
				}
				wg.Wait()
			}

			start := time.Now()
			each(func(i int, s *Slots, bot, holder string) (err error) {
				if granted[i], err = s.acquire(t.Context(), bot, holder); granted[i] {
					begin(bot)
				}
				return err
			})
			t.Logf("%d건의 자리 확인에 %s", starts, time.Since(start))
			if got := total.Load(); got != int64(c.granted) {
				t.Errorf("한꺼번에 시작해 %d개가 자리를 얻음. 기대값 %d", got, c.granted)
			}
			usage, err := workers[0].Usage(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			waiting := 0
			for _, u := range usage {
				waiting += u.Waiting
				if int64(u.Running) != running[u.BotID].Load() || u.Running+u.Waiting != starts/len(bots) {
					t.Errorf("%+v. 실행 중 %d", u, running[u.BotID].Load())
				}
			}
			if waiting != starts-c.granted {
				t.Errorf("대기 %d, 기대값 %d", waiting, starts-c.granted)
			}

			each(func(i int, s *Slots, bot, holder string) error {
				for !granted[i] {
					time.Sleep(rand.N(500 * time.Millisecond))
					var err error
					if granted[i], err = s.acquire(t.Context(), bot, holder); err != nil {
						return err
					}
					if granted[i] {
						begin(bot)
					}
				}
				time.Sleep(time.Millisecond)
				running[bot].Add(-1)
				total.Add(-1)
				return s.release(t.Context(), holder)
			})
			wantUsage(t, workers[0])
		})
	}
}

func TestSlot_AcquireAgain(t *testing.T) {
	db := testenv.Postgres(t, migrations)
	s := openSlots(t, db, time.Minute, 10, map[string]int{"a": 1})
	wantAcquire(t, s, "a", "one", true)
	wantAcquire(t, s, "a", "two", false)
	wantAcquire(t, s, "a", "one", true) // 응답을 잃어 다시 부른 활동
	wantAcquire(t, s, "a", "two", false)
	wantUsage(t, s, SlotUsage{"a", 1, 1})

	raised := openSlots(t, db, time.Minute, 10, map[string]int{"a": 2})
	wantAcquire(t, raised, "a", "two", true)
	wantUsage(t, s, SlotUsage{"a", 2, 0})
}

func TestSlot_ReleaseTwice(t *testing.T) {
	s := openSlots(t, testenv.Postgres(t, migrations), time.Minute, 10, map[string]int{"a": 1})
	wantAcquire(t, s, "a", "one", true)
	release(t, s, "one")
	wantAcquire(t, s, "a", "two", true)
	release(t, s, "one")
	wantUsage(t, s, SlotUsage{"a", 1, 0})
	wantAcquire(t, s, "a", "three", false)
}

func TestSlot_ExpiredLease(t *testing.T) {
	const lease = time.Second
	s := openSlots(t, testenv.Postgres(t, migrations), lease, 10, map[string]int{"a": 2})
	wantAcquire(t, s, "a", "dead", true)
	wantAcquire(t, s, "a", "alive", true)
	wantAcquire(t, s, "a", "gone", false) // 기다리다 사라진 실행
	time.Sleep(lease / 2)
	if _, err := s.renew(t.Context(), "alive"); err != nil {
		t.Fatal(err)
	}
	wantAcquire(t, s, "a", "next", false)
	time.Sleep(lease/2 + 100*time.Millisecond)
	wantUsage(t, s, SlotUsage{"a", 1, 1})
	if _, err := s.renew(t.Context(), "dead"); !isSlotLost(err) {
		t.Errorf("회수되기 전에 끝난 임대의 갱신 %v", err)
	}
	wantAcquire(t, s, "a", "next", true)
	if _, err := s.renew(t.Context(), "dead"); !isSlotLost(err) {
		t.Errorf("회수된 임대의 갱신 %v", err)
	}
	wantAcquire(t, s, "a", "late", false)
	if _, err := s.renew(t.Context(), "late"); !isSlotLost(err) {
		t.Errorf("대기의 갱신 %v", err)
	}
	wantUsage(t, s, SlotUsage{"a", 2, 1})
}

// 임대가 끝나는 순간에 커밋되는 갱신은 자리를 지킨다.
func TestSlot_RenewDuringReclaim(t *testing.T) {
	db := testenv.Postgres(t, migrations)
	s := openSlots(t, db, 500*time.Millisecond, 10, map[string]int{"a": 1})
	conn, err := pgx.Connect(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	wantAcquire(t, s, "a", "one", true)
	tx, err := conn.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), "UPDATE slot SET expires_at = now() + interval '1 hour' WHERE expires_at > now()"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(600 * time.Millisecond)
	granted := make(chan bool, 1)
	go func() {
		got, err := s.acquire(t.Context(), "a", "two")
		if err != nil {
			t.Error(err)
		}
		granted <- got
	}()
	eventually(t, "회수가 갱신을 기다림", func() bool {
		var waiting bool
		err := s.pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT FROM pg_locks l JOIN pg_stat_activity a USING (pid)
			WHERE NOT l.granted AND a.datname = current_database())`).Scan(&waiting)
		return err == nil && waiting
	})
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if <-granted {
		t.Error("갱신된 자리를 다른 실행이 받음")
	}
}

// hold는 활동 환경에서 Hold를 부른다.
func hold(s *Slots, holder string, run func(context.Context) error) error {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestActivityEnvironment()
	act := func(ctx context.Context) error { return s.Hold(ctx, holder, run) }
	env.RegisterActivity(act)
	_, err := env.ExecuteActivity(act)
	return err
}

func TestSlotHold_KeepsLease(t *testing.T) {
	const lease = time.Second
	s := openSlots(t, testenv.Postgres(t, migrations), lease, 10, map[string]int{"a": 1})
	wantAcquire(t, s, "a", "one", true)
	err := hold(s, "one", func(ctx context.Context) error {
		for range 10 {
			time.Sleep(lease / 4)
			wantAcquire(t, s, "a", "two", false)
		}
		return ctx.Err()
	})
	if err != nil {
		t.Error(err)
	}
	time.Sleep(lease * 5 / 4)
	wantAcquire(t, s, "a", "two", true) // 실행이 끝나면 갱신도 끝난다
	if err := hold(s, "one", func(context.Context) error { t.Error("자리 없이 실행함"); return nil }); !isSlotLost(err) {
		t.Errorf("잃은 자리의 실행 %v", err)
	}
}

func TestSlotHold_StopsWhenLost(t *testing.T) {
	const lease = 2 * time.Second
	for name, c := range map[string]struct {
		lose   func(*Slots) error
		within time.Duration
	}{
		"회수됨":      {func(s *Slots) error { return s.release(context.Background(), "one") }, lease * 3 / 4},
		"DB 연결 끊김": {func(s *Slots) error { s.pool.Close(); return nil }, lease},
	} {
		t.Run(name, func(t *testing.T) {
			s := openSlots(t, testenv.Postgres(t, migrations), lease, 10, map[string]int{"a": 1})
			wantAcquire(t, s, "a", "one", true)
			start := time.Now()
			err := hold(s, "one", func(ctx context.Context) error {
				if err := c.lose(s); err != nil {
					t.Error(err)
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(5 * lease):
					return errors.New("실행을 멈추지 않음")
				}
			})
			if !isSlotLost(err) {
				t.Errorf("오류 %v", err)
			}
			if took := time.Since(start); took >= c.within {
				t.Errorf("%s 뒤에 멈춤. %s 안이어야 함", took, c.within)
			}
		})
	}
}

// 전용 워커의 역할은 slot 표의 권한 없이 slot_renew만 받는다.
func TestSlotRenew_Privileges(t *testing.T) {
	conn, err := pgx.Connect(t.Context(), testenv.Postgres(t, migrations))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	var asOwner, everyone bool
	err = conn.QueryRow(t.Context(), `SELECT prosecdef, has_function_privilege('public', oid, 'EXECUTE')
		FROM pg_proc WHERE oid = 'slot_renew(text, interval)'::regprocedure`).Scan(&asOwner, &everyone)
	if err != nil {
		t.Fatal(err)
	}
	if !asOwner || everyone {
		t.Errorf("소유자 권한으로 실행 %v, 모두에게 실행 권한 %v. 기대값 true, false", asOwner, everyone)
	}
}

func TestOpenSlots_NotMigrated(t *testing.T) {
	db := testenv.Postgres(t, "../internal/testenv/testdata/migrations")
	if s, err := OpenSlots(t.Context(), db, nil); err == nil {
		s.Close()
		t.Error("slot_renew가 없는데 열림")
	}
}

// 아래는 워커 프로세스를 SIGKILL로 죽이는 테스트다. 죽는 워커는 이 테스트 바이너리를 다시 실행한 것이다.

const (
	killedLease = 4 * time.Second
	doomedEnv   = "SLOT_TEST_DOOMED_QUEUE"
)

func TestMain(m *testing.M) {
	if queue := os.Getenv(doomedEnv); queue != "" {
		log.Fatal(runDoomedWorker(queue))
	}
	os.Exit(m.Run())
}

func runDoomedWorker(queue string) error {
	s, err := OpenSlots(context.Background(), os.Getenv("SLOT_TEST_DB"), oneSlot)
	if err != nil {
		return err
	}
	c, err := dialTemporal()
	if err != nil {
		return err
	}
	return slotWorker(c, s, queue, func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}).Run(nil)
}

func oneSlot(string) (Limits, error) { return Limits{Bot: 1, Total: 10}, nil }

// dialTemporal은 다른 프로세스와 함께 쓰려고 개발 서버의 기본 네임스페이스에 연결한다. 테스트는 작업 큐로 나뉜다.
func dialTemporal() (client.Client, error) {
	return client.Dial(client.Options{HostPort: os.Getenv("ITEST_TEMPORAL_ADDRESS")})
}

// slotWorker는 자리를 얻어 run을 실행하는 워크플로의 워커다. 결과는 실행이 시작된 횟수다.
func slotWorker(c client.Client, s *Slots, queue string, run func(context.Context) error) worker.Worker {
	s.lease = killedLease
	w := worker.New(c, queue, worker.Options{MaxConcurrentActivityExecutionSize: 1})
	s.Register(w)
	w.RegisterActivityWithOptions(func(ctx context.Context, holder string) error {
		return s.Hold(ctx, holder, run)
	}, activity.RegisterOptions{Name: "run"})
	w.RegisterWorkflowWithOptions(func(ctx workflow.Context, heartbeat time.Duration) (runs int, err error) {
		err = WithSlot(ctx, "a", workflow.Now(ctx).Add(time.Hour), func(ctx workflow.Context, holder string) error {
			runs++
			return workflow.ExecuteActivity(workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
				StartToCloseTimeout: time.Hour, HeartbeatTimeout: heartbeat,
			}), "run", holder).Get(ctx, nil)
		})
		return runs, err
	}, workflow.RegisterOptions{Name: "slot"})
	return w
}

// 워커의 활동 수를 실행이 다 써도 다른 실행은 자리를 묻고 대기로 남는다.
func TestSlot_WaitsWhileActivitiesAreFull(t *testing.T) {
	db := testenv.Postgres(t, migrations)
	c, err := dialTemporal()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	s, err := OpenSlots(t.Context(), db, oneSlot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	queue := fmt.Sprintf("slot-%d", rand.Uint64())
	running, finish := make(chan struct{}, 2), make(chan struct{})
	w := slotWorker(c, s, queue, func(ctx context.Context) error {
		running <- struct{}{}
		select {
		case <-finish:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Stop)
	var started [2]client.WorkflowRun
	for i := range started {
		started[i], err = c.ExecuteWorkflow(t.Context(), client.StartWorkflowOptions{TaskQueue: queue}, "slot", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			<-running // 둘째가 묻기 전에 첫 실행이 활동을 차지한다
		}
	}
	eventually(t, "하나는 실행되고 하나는 기다림", func() bool {
		u, err := s.Usage(t.Context())
		return err == nil && slices.Equal(u, []SlotUsage{{"a", 1, 1}})
	})
	close(finish)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	for _, run := range started {
		if err := run.Get(ctx, nil); err != nil {
			t.Fatal(err)
		}
	}
	wantUsage(t, s)
}

func TestSlot_WorkerKilled(t *testing.T) {
	for name, c := range map[string]struct {
		heartbeat time.Duration
		abandoned bool // 죽은 워커의 워크플로도 끝나서 반납할 쪽이 없음
	}{
		"임대가 끝나면 기다리던 실행이 받음":      {time.Hour, true},
		"임대가 끝나기 전에 재시도해 같은 자리를 씀": {killedLease / 2, false},
	} {
		t.Run(name, func(t *testing.T) {
			db := testenv.Postgres(t, migrations)
			tc, err := dialTemporal()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(tc.Close)
			s, err := OpenSlots(t.Context(), db, oneSlot)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(s.Close)
			queue := fmt.Sprintf("slot-%d", rand.Uint64())
			usage := func() SlotUsage {
				u, err := s.Usage(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				if len(u) == 0 {
					return SlotUsage{}
				}
				return u[0]
			}
			start := func() client.WorkflowRun {
				run, err := tc.ExecuteWorkflow(t.Context(), client.StartWorkflowOptions{TaskQueue: queue}, "slot", c.heartbeat)
				if err != nil {
					t.Fatal(err)
				}
				return run
			}

			doomed := exec.CommandContext(t.Context(), os.Args[0])
			doomed.Env = append(os.Environ(), doomedEnv+"="+queue, "SLOT_TEST_DB="+db)
			doomed.Stdout, doomed.Stderr = os.Stdout, os.Stderr
			if err := doomed.Start(); err != nil {
				t.Fatal(err)
			}
			first := start()
			eventually(t, "첫 실행이 자리를 받음", func() bool { return usage().Running == 1 })
			time.Sleep(killedLease * 3 / 2)
			if got := usage(); got.Running != 1 {
				t.Fatalf("워커가 살아 있는데 임대가 끝남: %+v", got)
			}
			desc, err := tc.DescribeWorkflow(t.Context(), first.GetID(), first.GetRunID())
			if err != nil {
				t.Fatal(err)
			}
			if a := desc.RawResponse.GetPendingActivities(); len(a) != 1 || a[0].GetAttempt() != 1 {
				t.Fatalf("워커가 살아 있는데 다시 시도함: %v", a)
			}
			if err := doomed.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			_ = doomed.Wait() // SIGKILL로 끝나 늘 오류다
			killed := time.Now()

			w := slotWorker(tc, s, queue, func(context.Context) error { return nil })
			if err := w.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(w.Stop)
			last := first
			if c.abandoned {
				if err := tc.TerminateWorkflow(t.Context(), first.GetID(), first.GetRunID(), "테스트"); err != nil {
					t.Fatal(err)
				}
				last = start()
				eventually(t, "둘째 실행이 기다림", func() bool { return usage() == SlotUsage{"a", 1, 1} })
			}
			var runs int
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			if err := last.Get(ctx, &runs); err != nil {
				t.Fatal(err)
			}
			if took := time.Since(killed); c.abandoned && took < killedLease/2 {
				t.Errorf("워커가 죽고 %s 만에 자리를 받음. 임대가 끝나기 전임", took)
			}
			if runs != 1 {
				t.Errorf("자리를 %d번 받음. 기대값 1", runs)
			}
			if got := usage(); got != (SlotUsage{}) {
				t.Errorf("끝난 뒤에 남은 자리 %+v", got)
			}
		})
	}
}
