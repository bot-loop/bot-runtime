package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/bot-loop/bot-record/otelrecord"

	"github.com/bot-loop/bot-runtime/gateway/daily"
	"github.com/bot-loop/bot-runtime/gateway/telemetry"
)

const tracesEndpoint = "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"

// records는 수신 기록을 내보내는 곳이다.
type records struct {
	*telemetry.Recorder
	provider *sdktrace.TracerProvider
	counter  *daily.Counter
	pool     *pgxpool.Pool
	stop     func() // 주기 저장을 멈추고 기다린다
}

// openRecords는 빈 저장을 한 번 해서 표와 권한을 확인한다. 수를 남기지 못하는 관문은 시작하지 않는다.
func openRecords(ctx context.Context, cfg config, log *slog.Logger) (*records, error) {
	poolConfig, err := pgxpool.ParseConfig(cfg.dsn)
	if err != nil {
		return nil, err
	}
	poolConfig.MaxConns = 1 // 수신이 쓰는 연결과 섞이지 않게 따로 하나만 연다
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		return nil, err
	}
	counter := daily.NewCounter()
	if err := counter.Flush(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	provider, err := otelrecord.NewProvider(ctx, otelrecord.ExportConfig{EndpointURL: cfg.traces, ServiceName: "bot-runtime-gateway"})
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("%s: %w", tracesEndpoint, err)
	}
	flushing, cancel := context.WithCancel(context.Background())
	var running sync.WaitGroup
	running.Go(func() { counter.Run(flushing, pool, log) })
	return &records{
		Recorder: telemetry.New(provider.Tracer("github.com/bot-loop/bot-runtime/gateway"), counter, log),
		provider: provider, counter: counter, pool: pool,
		stop: func() { cancel(); running.Wait() },
	}, nil
}

// close는 남은 수와 span을 내보낸다. 수신을 모두 멈춘 뒤에 부른다.
func (r *records) close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r.stop()
	defer r.pool.Close()
	return errors.Join(r.counter.Flush(ctx, r.pool), r.Close(ctx), r.provider.Shutdown(ctx))
}
