package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"golang.org/x/sync/errgroup"

	"github.com/bot-loop/bot-runtime/botdef"
	"github.com/bot-loop/bot-runtime/codec"
	"github.com/bot-loop/bot-runtime/dispatch"
	"github.com/bot-loop/bot-runtime/inbox"
	"github.com/bot-loop/bot-runtime/internal/sdkmetrics"
	"github.com/bot-loop/bot-runtime/schedule"
)

// 측정값이 아닌 설계 값이다.
const (
	syncEvery   = time.Minute      // 정의를 고친 뒤 예약에 반영될 때까지는 여기에 reloadEvery를 더한 시간이다
	syncTimeout = 5 * time.Minute  // 응답 없는 서버를 끝없이 기다리지 않는다
	stopTimeout = 10 * time.Second // 예약 실행의 작업을 만드는 활동 하나의 상한과 같다
)

// dispatchEvents는 ctx가 끝날 때까지 이벤트로 워크플로를 시작하고, 예약을 정의에 맞추고, 예약 실행에 작업을 준다.
// 셋 중 하나라도 끝나면 나머지를 멈추고 오류를 돌려준다. 일부만 도는 프로세스는 밖에서 살아 있는 것으로 보인다.
func dispatchEvents(ctx context.Context, bots, settings, databaseURL string, log *slog.Logger) error {
	files, err := dispatch.OpenDefinitions(bots, settings)
	if err != nil {
		return err
	}
	defs := newDefinitions(files, log)
	metrics, stopMetrics, err := sdkmetrics.Serve(cmp.Or(os.Getenv(metricsAddress), sdkmetrics.DefaultAddress))
	if err != nil {
		return fmt.Errorf("%s: %w", metricsAddress, err)
	}
	defer stopMetrics()
	c, err := dial(ctx, log, metrics)
	if err != nil {
		return err
	}
	defer c.Close()
	store, err := inbox.Open(ctx, databaseURL)
	if err != nil {
		return err
	}
	defer store.Close()
	blocks, err := dispatch.OpenBlocks(ctx, databaseURL, log)
	if err != nil {
		return err
	}
	defer blocks.Close()

	var index *dispatch.Index // 큐는 페이지를 나눈 색인에서 찾는다
	events := &dispatch.Dispatcher{
		Index:    func() *dispatch.Index { index = defs.current(); return index },
		Queue:    func(botID string) (string, error) { return index.Queue(botID) },
		Inbox:    store,
		Temporal: c,
		Blocked:  blocks.StartBlocked,
		Log:      log,
	}
	schedules := schedule.New(c, schedule.Config{
		Workflow: dispatch.WorkflowType, TaskQueue: (*botdef.Definition).Queue, Blocked: blocks.StartBlocked,
	})
	tasks := worker.New(c, schedule.TaskQueue, worker.Options{DisableWorkflowWorker: true, WorkerStopTimeout: stopTimeout})
	schedules.Register(tasks)

	running, ctx := errgroup.WithContext(ctx)
	running.Go(func() error { return events.Run(ctx) })
	running.Go(func() error { syncSchedules(ctx, schedules, defs, log); return nil })
	running.Go(func() error {
		stop := make(chan any)
		context.AfterFunc(ctx, func() { close(stop) })
		if err := tasks.Run(stop); err != nil {
			return fmt.Errorf("%s 큐의 워커: %w", schedule.TaskQueue, err)
		}
		return nil
	})
	log.Info("run 시작")
	return running.Wait()
}

// dial은 환경 변수로 받은 네임스페이스에 Payload Codec을 켜고 연결한다.
// metrics가 nil이면 지표를 모으지 않는다.
func dial(ctx context.Context, log *slog.Logger, metrics client.MetricsHandler) (client.Client, error) {
	payloads, err := codec.Load(os.Getenv(codec.KeyringFileEnv))
	if err != nil {
		return nil, err
	}
	address, namespace := os.Getenv("TEMPORAL_ADDRESS"), os.Getenv("TEMPORAL_NAMESPACE")
	if address == "" || namespace == "" { // 비면 SDK가 기본 주소의 default 네임스페이스에 연결한다
		return nil, errors.New("환경 변수 TEMPORAL_ADDRESS와 TEMPORAL_NAMESPACE가 모두 있어야 함")
	}
	return payloads.Dial(ctx, os.Getenv, client.Options{HostPort: address, Namespace: namespace, Logger: log, MetricsHandler: metrics})
}

// definitions는 여러 고루틴이 함께 쓰는 정의다. 파일은 reloadEvery마다 다시 읽는다.
type definitions struct {
	log *slog.Logger

	mu       sync.Mutex
	files    *dispatch.Definitions
	reloaded time.Time
}

func newDefinitions(files *dispatch.Definitions, log *slog.Logger) *definitions {
	return &definitions{log: log, files: files, reloaded: time.Now()}
}

// current는 지금의 색인이다. 다시 읽지 못하면 이전 색인을 쓴다.
func (d *definitions) current() *dispatch.Index {
	d.mu.Lock()
	defer d.mu.Unlock()
	if time.Since(d.reloaded) >= reloadEvery {
		d.reloaded = time.Now()
		switch changed, err := d.files.Reload(); {
		case err != nil:
			d.log.Error("정의를 다시 읽지 못해 이전 정의를 씀", "error", err)
		case changed:
			d.log.Info("바뀐 정의를 읽음")
		}
	}
	return d.files.Index()
}

type syncer interface {
	Sync(ctx context.Context, x *dispatch.Index) (schedule.Changes, error)
}

// syncSchedules는 시작할 때 한 번, 그 뒤 ctx가 끝날 때까지 syncEvery마다 예약을 맞춘다.
// Temporal이 잠시 멈춰도 이벤트 처리까지 끝내지 않도록 실패는 기록하고 다음 주기에 다시 한다.
func syncSchedules(ctx context.Context, s syncer, defs *definitions, log *slog.Logger) {
	ticker := time.NewTicker(syncEvery)
	defer ticker.Stop()
	for ctx.Err() == nil {
		syncOnce(ctx, s, defs, log)
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

func syncOnce(ctx context.Context, s syncer, defs *definitions, log *slog.Logger) {
	limited, cancel := context.WithTimeout(ctx, syncTimeout)
	defer cancel()
	done, err := s.Sync(limited, defs.current())
	if len(done.Created)+len(done.Updated)+len(done.Deleted) > 0 {
		log.Info("예약을 맞춤", "created", done.Created, "updated", done.Updated, "deleted", done.Deleted)
	}
	if err != nil && ctx.Err() == nil { // 종료하며 끊은 것은 다음에 뜬 프로세스가 이어서 한다
		log.Error("예약을 맞추지 못해 다음 주기에 다시 함", "error", err)
	}
}
