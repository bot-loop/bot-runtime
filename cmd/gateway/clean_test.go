package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bot-loop/bot-runtime/inbox"
)

// cleanFunc는 부른 횟수(1부터)를 받는 정리다.
type cleanFunc struct {
	calls int
	clean func(ctx context.Context, call int) (inbox.Cleanup, error)
}

func (c *cleanFunc) Clean(ctx context.Context, _ *slog.Logger) (inbox.Cleanup, error) {
	c.calls++
	return c.clean(ctx, c.calls)
}

// runClean은 정리를 운영 주기로 d 동안 돌리고 로그를 돌려준다. 멈추면 바로 끝나는지도 확인한다.
func runClean(t *testing.T, d time.Duration, clean func(ctx context.Context, call int) (inbox.Cleanup, error)) string {
	t.Helper()
	var buf bytes.Buffer
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		cleanInbox(ctx, slog.New(slog.NewTextHandler(&buf, nil)), &cleanFunc{clean: clean}, cleanEvery)
	}()
	time.Sleep(d)
	synctest.Wait()
	cancel()
	synctest.Wait()
	select {
	case <-done:
	default:
		t.Error("멈춰도 정리가 끝나지 않음")
	}
	return buf.String()
}

func TestCleanInbox_EveryPeriod(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var at []time.Duration
		log := runClean(t, 24*time.Hour, func(context.Context, int) (inbox.Cleanup, error) {
			at = append(at, time.Since(start))
			return inbox.Cleanup{Dropped: make([]time.Time, 2), Blocked: make([]inbox.Blocked, 1), Keys: 3}, nil
		})
		if want := []time.Duration{0, 6 * time.Hour, 12 * time.Hour, 18 * time.Hour, 24 * time.Hour}; !slices.Equal(at, want) {
			t.Errorf("정리한 시각 %v, 기대값 %v", at, want)
		}
		if n := strings.Count(log, `level=INFO msg="inbox 정리" dropped=2 blocked=1 keys=3`); n != 5 {
			t.Errorf("결과 로그 %d줄, 기대값 5줄: %s", n, log)
		}
	})
}

func TestCleanInbox_FailureIsLoggedAndRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		log := runClean(t, cleanEvery, func(_ context.Context, call int) (inbox.Cleanup, error) {
			calls = call
			if call == 1 {
				return inbox.Cleanup{Keys: 7}, errors.New("잠금 대기 초과")
			}
			return inbox.Cleanup{}, nil
		})
		if calls != 2 {
			t.Errorf("정리 %d번, 기대값은 실패한 뒤 한 번 더", calls)
		}
		failed, next, _ := strings.Cut(log, "\n")
		for _, want := range []string{"level=ERROR", "경보 inbox:", "keys=7", "잠금 대기 초과"} {
			if !strings.Contains(failed, want) {
				t.Errorf("실패 로그 %q에 %q가 없음", failed, want)
			}
		}
		if !strings.Contains(next, "level=INFO") || strings.Contains(next, "level=ERROR") {
			t.Errorf("다음 정리의 로그 %q", next)
		}
	})
}

func TestCleanInbox_StuckCleanTimesOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		log := runClean(t, cleanEvery, func(ctx context.Context, call int) (inbox.Cleanup, error) {
			if calls = call; call == 1 {
				<-ctx.Done()
			}
			return inbox.Cleanup{}, ctx.Err()
		})
		if calls != 2 || !strings.Contains(log, context.DeadlineExceeded.Error()) {
			t.Errorf("정리 %d번, 로그 %q. 기대값은 멈춘 정리를 끊고 다음 주기에 다시 함", calls, log)
		}
	})
}

func TestCleanInbox_ShutdownIsNotAFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log := runClean(t, time.Second, func(ctx context.Context, _ int) (inbox.Cleanup, error) {
			<-ctx.Done()
			return inbox.Cleanup{}, ctx.Err()
		})
		if log != "" {
			t.Errorf("종료할 때의 로그 %q, 기대값은 없음", log)
		}
	})
}
