//go:build integration

package budget

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	"github.com/bot-loop/bot-runtime/botdef"
	"github.com/bot-loop/bot-runtime/internal/testenv"
)

var noon = time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)

// 입력 100, 출력 100 토큰의 호출. testdata의 단가로 0.0007 USD를 예약한다.
var smallCall = Call{Provider: "example-provider", Model: "example-model", InputTokens: 100, MaxOutputTokens: 100}

const smallCost = 700_000

func roomy() botdef.Budget {
	return botdef.Budget{MaxRunsPerDay: 1000, MaxTokensPerRun: 1_000_000, MaxCostPerDay: 100}
}

// openDaily는 워커 하나처럼 연결 풀을 따로 연다. 시계는 noon에 멈춰 있다.
func openDaily(t *testing.T, db string, limits *botdef.Budget) *Daily {
	t.Helper()
	config, err := ReadConfig(configFile)
	if err != nil {
		t.Fatal(err)
	}
	d, err := OpenDaily(t.Context(), db, config, func(string) (botdef.Budget, error) { return *limits, nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	d.now = func() time.Time { return noon }
	return d
}

func start(t *testing.T, d *Daily, runID string) {
	t.Helper()
	if err := d.Start(t.Context(), "a", runID); err != nil {
		t.Fatal(err)
	}
}

// sender는 부른 횟수를 세는 가짜 모델이다.
type sender struct {
	calls     atomic.Int64
	maxOutput int64 // 마지막으로 받은 상한
	usage     *Usage
	err       error
}

func (s *sender) send(_ context.Context, maxOutput int64) (*Usage, error) {
	s.calls.Add(1)
	s.maxOutput = maxOutput
	return s.usage, s.err
}

// call은 활동 환경에서 Call을 부른다. 오류는 워크플로가 받는 모양으로 바뀐 것이다.
func call(d *Daily, runID string, c Call, send func(context.Context, int64) (*Usage, error)) error {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestActivityEnvironment()
	act := func(ctx context.Context) error { return d.Call(ctx, "a", runID, c, send) }
	env.RegisterActivity(act)
	_, err := env.ExecuteActivity(act)
	return err
}

func wantRefused(t *testing.T, err error, typ string, reason Reason) {
	t.Helper()
	var app *temporal.ApplicationError
	if !errors.As(err, &app) || app.Type() != typ || !app.NonRetryable() {
		t.Fatalf("오류 %v, 기대값 %s", err, typ)
	}
	var got Reason
	if reason != "" {
		if err := app.Details(&got); err != nil {
			t.Fatal(err)
		}
	}
	if got != reason {
		t.Fatalf("이유 %q, 기대값 %q", got, reason)
	}
}

func wantDay(t *testing.T, d *Daily, day time.Time, want dayUsage) {
	t.Helper()
	var got dayUsage
	err := d.pool.QueryRow(t.Context(), "SELECT runs, tokens, cost_nano FROM budget_day WHERE bot_id = 'a' AND day = $1", day).
		Scan(&got.runs, &got.tokens, &got.cost)
	if err != nil || got != want {
		t.Fatalf("%s의 사용량 %+v, %v. 기대값 %+v", day.Format(time.DateOnly), got, err, want)
	}
}

func TestDailyRuns_Limit(t *testing.T) {
	db := testenv.Postgres(t, migrations)
	limits := roomy()
	limits.MaxRunsPerDay = 3
	workers := []*Daily{openDaily(t, db, &limits), openDaily(t, db, &limits), openDaily(t, db, &limits)}
	var started atomic.Int64
	var wg sync.WaitGroup
	for i := range 60 {
		wg.Go(func() {
			err := workers[i%3].Start(t.Context(), "a", strconv.Itoa(i))
			var app *temporal.ApplicationError
			switch {
			case err == nil:
				started.Add(1)
			case !errors.As(err, &app) || app.Type() != Exceeded:
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if got := started.Load(); got != 3 {
		t.Errorf("실행 %d개가 시작됨. 상한 3", got)
	}
	wantRefused(t, workers[0].Start(t.Context(), "a", "late"), Exceeded, DailyRuns)
	wantDay(t, workers[0], noon, dayUsage{runs: 3})
	if err := workers[0].Start(t.Context(), "b", "0"); err != nil {
		t.Errorf("다른 봇의 실행 %v", err)
	}
}

func TestDailyRuns_StartAgain(t *testing.T) {
	db := testenv.Postgres(t, migrations)
	limits := roomy()
	limits.MaxRunsPerDay = 1
	d := openDaily(t, db, &limits)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if err := d.Start(t.Context(), "a", "one"); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	wantDay(t, d, noon, dayUsage{runs: 1})

	d.now = func() time.Time { return noon.AddDate(0, 0, 1) }
	start(t, d, "one") // 다음 날에 이어진 실행
	start(t, d, "two")
	wantRefused(t, d.Start(t.Context(), "a", "three"), Exceeded, DailyRuns)
}

func TestDaily_UTCBoundary(t *testing.T) {
	limits := roomy()
	limits.MaxRunsPerDay, limits.MaxCostPerDay = 2, smallCost/1e9
	d := openDaily(t, testenv.Postgres(t, migrations), &limits)
	midnight := time.Date(2026, 3, 11, 0, 0, 0, 0, time.UTC)
	seoul := time.FixedZone("KST", 9*60*60)
	before := midnight.Add(-time.Nanosecond)
	d.now = func() time.Time { return before.In(seoul) }
	start(t, d, "one")
	start(t, d, "two")
	wantRefused(t, d.Start(t.Context(), "a", "three"), Exceeded, DailyRuns)

	// 자정 전에 예약하고 자정 뒤에 정산한 호출은 자정 전의 날에 남는다.
	var refused error
	err := call(d, "one", smallCall, func(context.Context, int64) (*Usage, error) {
		refused = call(d, "two", smallCall, new(sender).send)
		d.now = func() time.Time { return midnight.In(seoul) }
		return &Usage{InputTokens: 100, OutputTokens: 10}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	wantRefused(t, refused, Exceeded, DailyCost)
	wantDay(t, d, before, dayUsage{runs: 2, tokens: 110, cost: 150_000})

	model := &sender{}
	if err := call(d, "two", smallCall, model.send); err != nil {
		t.Fatalf("다음 날의 호출 %v", err)
	}
	limits.MaxCostPerDay = 1
	start(t, d, "three")
	wantDay(t, d, midnight, dayUsage{runs: 1, tokens: 200, cost: smallCost})
}

func TestDailyCost_Limit(t *testing.T) {
	for name, c := range map[string]struct {
		capNano float64
		sent    int64
	}{
		"딱 맞음":   {10 * smallCost, 10},
		"하나 모자람": {10*smallCost - 1, 9},
	} {
		t.Run(name, func(t *testing.T) {
			db := testenv.Postgres(t, migrations)
			limits := roomy()
			limits.MaxCostPerDay = c.capNano / 1e9
			workers := []*Daily{openDaily(t, db, &limits), openDaily(t, db, &limits)}
			for i := range 40 {
				start(t, workers[0], strconv.Itoa(i))
			}
			model := &sender{}
			decided := make(chan struct{}, 40)
			release := make(chan struct{})
			var wg sync.WaitGroup
			for i := range 40 {
				wg.Go(func() {
					err := call(workers[i%2], strconv.Itoa(i), smallCall, func(context.Context, int64) (*Usage, error) {
						model.calls.Add(1)
						decided <- struct{}{}
						<-release // 모두 정산 전인 채로 겹치게 한다
						return &Usage{InputTokens: 100, OutputTokens: 100}, nil
					})
					var app *temporal.ApplicationError
					if err != nil {
						decided <- struct{}{}
						if !errors.As(err, &app) || app.Type() != Exceeded {
							t.Error(err)
						}
					}
				})
			}
			for range 40 {
				<-decided
			}
			close(release)
			wg.Wait()
			if got := model.calls.Load(); got != c.sent {
				t.Errorf("모델을 %d번 부름. 기대값 %d", got, c.sent)
			}
			// 정산한 비용은 예약보다 작아 다시 여유가 생긴다.
			wantDay(t, workers[0], noon, dayUsage{runs: 40, tokens: 200 * c.sent, cost: 600_000 * c.sent})
		})
	}
}

func TestDailyCost_StopsStart(t *testing.T) {
	limits := roomy()
	limits.MaxCostPerDay = smallCost / 1e9
	d := openDaily(t, testenv.Postgres(t, migrations), &limits)
	start(t, d, "one")
	if err := call(d, "one", smallCall, (&sender{}).send); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, d.Start(t.Context(), "a", "two"), Exceeded, DailyCost)
	limits.MaxCostPerDay += 1e-9
	wantRefused(t, d.Start(t.Context(), "a", "two"), Blocked, "") // 상한을 올려도 멈춤은 풀 때까지 남는다
	if _, err := d.pool.Exec(t.Context(), "UPDATE bot_block SET released_by = 'test', released_at = now()"); err != nil {
		t.Fatal(err)
	}
	start(t, d, "two")

	noModel := botdef.Budget{MaxRunsPerDay: 1}
	h := openDaily(t, testenv.Postgres(t, migrations), &noModel)
	start(t, h, "one") // 비용 상한 0은 모델이 없는 봇이다
	wantRefused(t, call(h, "one", smallCall, (&sender{}).send), Exceeded, RunTokens)
}

// 사용량을 모르는 호출은 예약한 만큼 쓴 것으로 남는다.
func TestDailyCall_Settles(t *testing.T) {
	failure := errors.New("연결 끊김")
	reserved := dayUsage{runs: 1, tokens: 200, cost: smallCost}
	for name, c := range map[string]struct {
		usage *Usage
		err   error
		want  dayUsage
	}{
		"사용량을 받음":      {&Usage{InputTokens: 10, CacheReadTokens: 20, CacheWriteTokens: 30, OutputTokens: 40}, nil, dayUsage{1, 100, 272_000}},
		"예약보다 많이 씀":    {&Usage{InputTokens: 100, OutputTokens: 1000}, nil, dayUsage{1, 1100, 5_100_000}},
		"사용량 없음":       {nil, nil, reserved},
		"사용량이 0으로 읽힘":  {&Usage{}, nil, reserved},
		"실패하고 사용량을 모름": {nil, failure, reserved},
		"실패했지만 토큰을 씀":  {&Usage{InputTokens: 100}, failure, dayUsage{1, 100, 100_000}},
		"처리되지 않은 실패":   {&Usage{}, failure, dayUsage{runs: 1}},
	} {
		t.Run(name, func(t *testing.T) {
			limits := roomy()
			d := openDaily(t, testenv.Postgres(t, migrations), &limits)
			start(t, d, "one")
			err := call(d, "one", smallCall, (&sender{usage: c.usage, err: c.err}).send)
			if (err != nil) != (c.err != nil) {
				t.Errorf("오류 %v, 기대값 %v", err, c.err)
			}
			wantDay(t, d, noon, c.want)
		})
	}
}

func TestDaily_SettleTogether(t *testing.T) {
	limits := roomy()
	d := openDaily(t, testenv.Postgres(t, migrations), &limits)
	start(t, d, "one")
	for i := range 10 {
		id := strconv.Itoa(i)
		if _, err := d.reserve(t.Context(), "a", "one", id, smallCall); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for range 4 { // 응답을 잃어 다시 보낸 정산이 겹친다
			wg.Go(func() {
				if err := d.settle(t.Context(), "a", "one", id, &Usage{InputTokens: 100, OutputTokens: 10}); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
	}
	wantDay(t, d, noon, dayUsage{runs: 1, tokens: 1100, cost: 1_500_000})
}

func TestDailyCall_SettlesAfterCancel(t *testing.T) {
	limits := roomy()
	d := openDaily(t, testenv.Postgres(t, migrations), &limits)
	start(t, d, "one")
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestActivityEnvironment()
	act := func(ctx context.Context) error {
		ctx, cancel := context.WithCancel(ctx)
		return d.Call(ctx, "a", "one", smallCall, func(context.Context, int64) (*Usage, error) {
			cancel()
			return &Usage{InputTokens: 100, OutputTokens: 1}, ctx.Err()
		})
	}
	env.RegisterActivity(act)
	if _, err := env.ExecuteActivity(act); err == nil {
		t.Error("취소한 실행이 성공함")
	}
	wantDay(t, d, noon, dayUsage{runs: 1, tokens: 101, cost: 105_000})
}

func TestDailyCall_RunLimits(t *testing.T) {
	for name, c := range map[string]struct {
		edit   func(*botdef.Budget)
		call   Call
		sent   int64 // 모두 넘겨야 할 호출
		output int64 // 마지막으로 넘긴 출력 상한
		reason Reason
	}{
		"정의의 단계 수":         {func(b *botdef.Budget) { b.MaxStepsPerRun = 3 }, smallCall, 3, 100, RunSteps},
		"설정의 단계 수":         {func(*botdef.Budget) {}, smallCall, 50, 100, RunSteps},
		"비용 딱 맞음":          {func(b *botdef.Budget) { b.MaxCostPerRun = 3 * smallCost / 1e9 }, smallCall, 3, 100, RunCost},
		"비용 하나 모자람":        {func(b *botdef.Budget) { b.MaxCostPerRun = (3*smallCost - 1) / 1e9 }, smallCall, 2, 100, RunCost},
		"정의에 없는 비용은 하루 비용": {func(b *botdef.Budget) { b.MaxCostPerDay = 2 * smallCost / 1e9 }, smallCall, 2, 100, RunCost},
		"토큰 딱 맞음":          {func(b *botdef.Budget) { b.MaxTokensPerRun = 600 }, smallCall, 3, 100, RunTokens},
		"남은 토큰만큼 줄인 출력":    {func(b *botdef.Budget) { b.MaxTokensPerRun = 501 }, smallCall, 3, 1, RunTokens},
		"입력만으로 토큰을 다 씀":    {func(b *botdef.Budget) { b.MaxTokensPerRun = 500 }, smallCall, 2, 100, RunTokens},
		"입력을 모르는 실행 전체": {func(b *botdef.Budget) { b.MaxTokensPerRun = 500 },
			Call{Provider: "example-provider", Model: "example-model", MaxOutputTokens: 500}, 1, 500, RunTokens},
	} {
		t.Run(name, func(t *testing.T) {
			limits := roomy()
			c.edit(&limits)
			d := openDaily(t, testenv.Postgres(t, migrations), &limits)
			start(t, d, "one")
			model := &sender{} // 사용량을 알려 주지 않아 예약이 그대로 쌓인다
			for range c.sent {
				if err := call(d, "one", c.call, model.send); err != nil {
					t.Fatalf("%d번 부른 뒤 %v", model.calls.Load(), err)
				}
			}
			wantRefused(t, call(d, "one", c.call, model.send), Exceeded, c.reason)
			if got := model.calls.Load(); got != c.sent || model.maxOutput != c.output {
				t.Errorf("모델을 %d번 부르고 마지막 출력 상한은 %d. 기대값 %d, %d", got, model.maxOutput, c.sent, c.output)
			}
		})
	}
}

// 같은 실행이 호출을 겹쳐 보내도 실행의 상한을 지킨다.
func TestDailyCall_ConcurrentInRun(t *testing.T) {
	limits := roomy()
	limits.MaxStepsPerRun = 5
	d := openDaily(t, testenv.Postgres(t, migrations), &limits)
	start(t, d, "one")
	var sent atomic.Int64
	var wg sync.WaitGroup
	for range 30 {
		wg.Go(func() {
			_ = call(d, "one", smallCall, func(context.Context, int64) (*Usage, error) { sent.Add(1); return nil, nil })
		})
	}
	wg.Wait()
	if got := sent.Load(); got != 5 {
		t.Errorf("모델을 %d번 부름. 상한 5", got)
	}
}

func TestDailyCall_Refuses(t *testing.T) {
	limits := roomy()
	d := openDaily(t, testenv.Postgres(t, migrations), &limits)
	start(t, d, "one")
	for name, c := range map[string]struct {
		run  string
		edit func(*Call)
		typ  string
	}{
		"단가 없는 모델":      {"one", func(c *Call) { c.Model = "other" }, PriceMissing},
		"다른 제공자의 같은 모델": {"one", func(c *Call) { c.Provider = "other" }, PriceMissing},
		"시작하지 않은 실행":    {"two", func(*Call) {}, InvalidCall},
		"음수 입력":         {"one", func(c *Call) { c.InputTokens = -1 }, InvalidCall},
		"너무 큰 입력":       {"one", func(c *Call) { c.InputTokens = maxTokens + 1 }, InvalidCall},
		"출력 상한 없음":      {"one", func(c *Call) { c.MaxOutputTokens = 0 }, InvalidCall},
	} {
		t.Run(name, func(t *testing.T) {
			request, model := smallCall, &sender{}
			c.edit(&request)
			wantRefused(t, call(d, c.run, request, model.send), c.typ, "")
			if model.calls.Load() != 0 {
				t.Error("모델을 부름")
			}
		})
	}
}

func TestDaily_UnknownBot(t *testing.T) {
	limits := roomy()
	d := openDaily(t, testenv.Postgres(t, migrations), &limits)
	d.limits = func(string) (botdef.Budget, error) {
		return botdef.Budget{}, temporal.NewNonRetryableApplicationError("없는 봇", "no_bot", nil)
	}
	wantRefused(t, d.Start(t.Context(), "a", "one"), "no_bot", "")
	wantRefused(t, call(d, "one", smallCall, (&sender{}).send), "no_bot", "")
}

func TestDaily_Spike(t *testing.T) {
	type day struct {
		ago    int
		tokens int64
	}
	for name, c := range map[string]struct {
		past    []day
		today   int64
		blocked bool
	}{
		"배수 직전":           {[]day{{1, 100_000}, {7, 60_000}}, 399_999, false},
		"배수에 닿음":          {[]day{{1, 100_000}, {7, 60_000}}, 400_000, true},
		"쓰지 않은 날은 평균에서 뺌": {[]day{{1, 100_000}, {2, 0}, {3, 0}}, 499_999, false},
		"기간 밖의 날":         {[]day{{8, 100}}, 900_000, false},
		"이전 사용 없음":        {nil, 900_000, false},
		"최소 토큰 직전":        {[]day{{1, 100}}, 199_999, false},
		"최소 토큰에 닿음":       {[]day{{1, 100}}, 200_000, true},
	} {
		t.Run(name, func(t *testing.T) {
			limits := roomy()
			d := openDaily(t, testenv.Postgres(t, migrations), &limits)
			start(t, d, "one")
			for _, p := range c.past {
				_, err := d.pool.Exec(t.Context(), "INSERT INTO budget_day (bot_id, day, tokens) VALUES ('a', $1, $2), ('b', $1, 1)", noon.AddDate(0, 0, -p.ago), p.tokens)
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, err := d.pool.Exec(t.Context(), "UPDATE budget_day SET tokens = $1 WHERE bot_id = 'a' AND day = $2", c.today, noon); err != nil {
				t.Fatal(err)
			}
			model := &sender{}
			startErr, callErr := d.Start(t.Context(), "a", "two"), call(d, "one", smallCall, model.send)
			if !c.blocked {
				if startErr != nil || callErr != nil || model.calls.Load() != 1 {
					t.Errorf("실행 %v, 호출 %v", startErr, callErr)
				}
				return
			}
			wantRefused(t, startErr, Exceeded, UsageSpike)
			wantRefused(t, callErr, Exceeded, UsageSpike)
			if model.calls.Load() != 0 {
				t.Error("급증한 뒤에 모델을 부름")
			}
		})
	}
}

func TestDaily_Notices(t *testing.T) {
	db := testenv.Postgres(t, migrations)
	limits := roomy()
	limits.MaxRunsPerDay, limits.MaxStepsPerRun = 1, 1
	d, other := openDaily(t, db, &limits), openDaily(t, db, &limits)
	start(t, d, "one")
	if err := call(d, "one", smallCall, (&sender{}).send); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		wantRefused(t, d.Start(t.Context(), "a", "two"), Exceeded, DailyRuns)
		wantRefused(t, call(d, "one", smallCall, (&sender{}).send), Exceeded, RunSteps)
	}

	broken := errors.New("게시 실패")
	if err := d.SendNotices(t.Context(), func(context.Context, Notice) error { return broken }); !errors.Is(err, broken) {
		t.Errorf("보내지 못한 알림의 오류 %v", err)
	}

	var mu sync.Mutex
	var sent []string
	send := func(_ context.Context, n Notice) error {
		mu.Lock()
		defer mu.Unlock()
		sent = append(sent, fmt.Sprint(n.BotID, " ", n.Day.Format(time.DateOnly), " ", n.Reason))
		return nil
	}
	sending := func(ctx context.Context, n Notice) error {
		// 보내는 중에 다른 프로세스가 불러도 같은 알림을 보내지 않는다.
		if err := other.SendNotices(ctx, func(ctx context.Context, o Notice) error {
			if o == n {
				t.Errorf("%+v를 함께 보냄", o)
			}
			return send(ctx, o)
		}); err != nil {
			t.Error(err)
		}
		return send(ctx, n)
	}
	for range 2 {
		if err := d.SendNotices(t.Context(), sending); err != nil {
			t.Fatal(err)
		}
		wantRefused(t, d.Start(t.Context(), "a", "two"), Exceeded, DailyRuns) // 알린 뒤에 또 넘음
	}
	slices.Sort(sent)
	if want := []string{"a 2026-03-10 daily_runs", "a 2026-03-10 run_steps"}; !slices.Equal(sent, want) {
		t.Errorf("보낸 알림 %q, 기대값 %q", sent, want)
	}

	d.now = func() time.Time { return noon.AddDate(0, 0, 1) }
	wantRefused(t, call(d, "one", smallCall, (&sender{}).send), Exceeded, RunSteps)
	if err := d.SendNotices(t.Context(), send); err != nil || len(sent) != 3 {
		t.Errorf("다음 날의 알림 %v, %q", err, sent)
	}
}

func TestDaily_Clean(t *testing.T) {
	limits := roomy()
	d := openDaily(t, testenv.Postgres(t, migrations), &limits)
	start(t, d, "one")
	if err := call(d, "one", smallCall, (&sender{}).send); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ days, left int }{{30, 1}, {31, 0}} {
		d.now = func() time.Time { return noon.AddDate(0, 0, c.days) }
		if err := d.Clean(t.Context()); err != nil {
			t.Fatal(err)
		}
		var runs, calls int
		err := d.pool.QueryRow(t.Context(), "SELECT (SELECT count(*) FROM budget_run), (SELECT count(*) FROM budget_call)").Scan(&runs, &calls)
		if err != nil || runs != c.left || calls != c.left {
			t.Errorf("%d일 뒤 실행 %d, 호출 %d, %v. 기대값 %d", c.days, runs, calls, err, c.left)
		}
	}
	wantDay(t, d, noon, dayUsage{runs: 1, tokens: 200, cost: smallCost})
}

func TestOpenDaily_NotMigrated(t *testing.T) {
	db := testenv.Postgres(t, "../internal/testenv/testdata/migrations")
	if d, err := OpenDaily(t.Context(), db, nil, nil); err == nil {
		d.Close()
		t.Error("bot_block이 없는데 열림")
	}
}
