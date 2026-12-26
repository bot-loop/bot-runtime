package main

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/bot-loop/bot-runtime/inbox"
)

// 측정값이 아닌 설계 값이다.
const (
	cleanEvery   = 6 * time.Hour // 하루에 한 번 이상 끝나야 하므로 실패해도 그날 다시 부를 수 있게 둔다
	cleanTimeout = 5 * time.Minute
)

type cleaner interface {
	Clean(ctx context.Context, log *slog.Logger) (inbox.Cleanup, error)
}

// cleanInbox는 시작할 때 한 번, 그 뒤 ctx가 끝날 때까지 every마다 정리한다.
// 시작할 때 부르지 않으면 every보다 자주 다시 뜨는 관문이 한 번도 정리하지 못한다.
func cleanInbox(ctx context.Context, log *slog.Logger, c cleaner, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for ctx.Err() == nil {
		cleanOnce(ctx, log, c)
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

func cleanOnce(ctx context.Context, log *slog.Logger, c cleaner) {
	cleanCtx, cancel := context.WithTimeout(ctx, cleanTimeout)
	defer cancel()
	done, err := c.Clean(cleanCtx, log)
	if err != nil && ctx.Err() != nil {
		return // 종료하며 끊은 정리는 다음에 뜬 관문이 이어서 한다
	}
	log = log.With("dropped", len(done.Dropped), "blocked", len(done.Blocked), "keys", done.Keys)
	if err != nil {
		log.Error("경보 inbox: 정리하지 못해 다음 주기에 다시 함", "err", err.Error())
		return
	}
	log.Info("inbox 정리")
}

// startClean은 정리를 시작한다. 돌려준 함수는 정리를 멈추고 기다린다.
func startClean(ctx context.Context, log *slog.Logger, c cleaner, every time.Duration) func() {
	ctx, cancel := context.WithCancel(ctx)
	var running sync.WaitGroup
	running.Go(func() { cleanInbox(ctx, log, c, every) })
	return func() {
		cancel()
		running.Wait()
	}
}
