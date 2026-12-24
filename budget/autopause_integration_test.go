//go:build integration

package budget

import (
	"context"
	"log/slog"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/bot-loop/bot-runtime/dispatch"
	"github.com/bot-loop/bot-runtime/internal/testenv"
)

func openBlocks(t *testing.T, db string) *dispatch.Blocks {
	t.Helper()
	b, err := dispatch.OpenBlocks(t.Context(), db, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	return b
}

func active(t *testing.T, b *dispatch.Blocks) []dispatch.Block {
	t.Helper()
	list, err := b.Active(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return list
}

// 상한에 닿은 봇은 디스패처와 예산 모두에서 다음 날까지 멈추고, 도는 실행은 남은 돈으로 이어 간다.
func TestPause_DailyCostUntilNextDay(t *testing.T) {
	db := testenv.Postgres(t, migrations)
	limits := roomy()
	limits.MaxCostPerDay = 1.5 * smallCost / 1e9
	d, blocks := openDaily(t, db, &limits), openBlocks(t, db)
	at := time.Now().UTC().AddDate(0, 0, 1) // blocks는 실제 시계를 쓴다. 하루 앞서면 자정 근처에 돌아도 멈춤이 남아 있다
	d.now = func() time.Time { return at }
	start(t, d, "one")
	start(t, d, "two")
	if err := call(d, "one", smallCall, (&sender{}).send); err != nil {
		t.Fatal(err)
	}
	if got := active(t, blocks); len(got) != 0 {
		t.Fatalf("상한에 닿기 전의 차단 %+v", got)
	}
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() { wantRefused(t, call(d, "two", smallCall, (&sender{}).send), Exceeded, DailyCost) })
	}
	wg.Wait()
	got := active(t, blocks)
	if len(got) != 1 || got[0].BotID != "a" || got[0].Scope != dispatch.ScopeStart || got[0].By != "budget" || got[0].Reason != string(DailyCost) ||
		got[0].At.Sub(at).Abs() > time.Millisecond || got[0].Until == nil || !got[0].Until.Equal(nextDay(at)) {
		t.Fatalf("차단 %+v", got)
	}
	if !blocks.StartBlocked(t.Context(), "a") || blocks.StartBlocked(t.Context(), "b") {
		t.Error("디스패처가 멈춘 봇만 막지 않음")
	}
	wantRefused(t, d.Start(t.Context(), "a", "three"), Blocked, "") // 비용은 아직 상한보다 적다
	if err := d.Start(t.Context(), "b", "one"); err != nil {
		t.Errorf("다른 봇의 실행 %v", err)
	}
	start(t, d, "one")
	cheap := smallCall
	cheap.InputTokens, cheap.MaxOutputTokens = 1, 1
	if err := call(d, "one", cheap, (&sender{}).send); err != nil {
		t.Errorf("도는 실행의 남은 돈으로 낼 수 있는 호출 %v", err)
	}

	d.now = func() time.Time { return nextDay(at).Add(-time.Microsecond) }
	wantRefused(t, d.Start(t.Context(), "a", "three"), Blocked, "")
	d.now = func() time.Time { return nextDay(at) }
	start(t, d, "three")
}

// 겹친 호출의 예약만으로 상한에 닿으면 그 호출만 거부한다.
func TestPause_IgnoresOpenReservations(t *testing.T) {
	db := testenv.Postgres(t, migrations)
	limits := roomy()
	limits.MaxCostPerDay = smallCost / 1e9
	d := openDaily(t, db, &limits)
	start(t, d, "one")
	start(t, d, "two")
	err := call(d, "one", smallCall, func(context.Context, int64) (*Usage, error) {
		wantRefused(t, call(d, "two", smallCall, (&sender{}).send), Exceeded, DailyCost)
		wantRefused(t, d.Start(t.Context(), "a", "three"), Exceeded, DailyCost)
		return &Usage{InputTokens: 1, OutputTokens: 1}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	start(t, d, "three")
}

// 상한을 올려도 멈춤은 남고, 푼 뒤에 다시 닿으면 다시 멈춘다.
func TestPause_Released(t *testing.T) {
	db := testenv.Postgres(t, migrations)
	limits := roomy()
	limits.MaxCostPerDay = smallCost / 1e9
	d, blocks := openDaily(t, db, &limits), openBlocks(t, db)
	at := time.Now().UTC().AddDate(0, 0, 1)
	d.now = func() time.Time { return at }
	start(t, d, "one")
	if err := call(d, "one", smallCall, (&sender{}).send); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		wantRefused(t, d.Start(t.Context(), "a", strconv.Itoa(i)), Exceeded, DailyCost)
		if got := active(t, blocks); len(got) != 1 {
			t.Fatalf("걸린 차단 %+v, 기대값 하나", got)
		}
		if err := blocks.Unblock(t.Context(), "a", dispatch.ScopeStart, "운영자"); err != nil {
			t.Fatal(err)
		}
	}
	limits.MaxCostPerDay *= 2
	start(t, d, "two")
}

func TestBlock_StopsStart(t *testing.T) {
	for _, bot := range []string{"a", dispatch.AllBots} {
		t.Run(bot, func(t *testing.T) {
			db := testenv.Postgres(t, migrations)
			limits := roomy()
			d, blocks := openDaily(t, db, &limits), openBlocks(t, db)
			start(t, d, "one")
			if err := blocks.Block(t.Context(), bot, dispatch.ScopeUnapproved, "운영자", "이유"); err != nil {
				t.Fatal(err)
			}
			start(t, d, "two") // 다른 범위의 차단
			if err := blocks.Block(t.Context(), bot, dispatch.ScopeStart, "운영자", "이유"); err != nil {
				t.Fatal(err)
			}
			for i := range 20 {
				wantRefused(t, d.Start(t.Context(), "a", "late-"+strconv.Itoa(i)), Blocked, "")
			}
			wantDay(t, d, noon, dayUsage{runs: 2})
			start(t, d, "one") // 재시도로 이어진 실행
			post(t, budgetAPI(d), "a", "runs", `{"run_id":"outside"}`, 422, `{"error":"bot_blocked"}`)
			if err := blocks.Unblock(t.Context(), bot, dispatch.ScopeStart, "운영자"); err != nil {
				t.Fatal(err)
			}
			start(t, d, "three")
		})
	}
}
