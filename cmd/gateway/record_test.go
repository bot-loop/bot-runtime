package main

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/bot-loop/bot-runtime/gateway/daily"
	"github.com/bot-loop/bot-runtime/gateway/telemetry"
)

// slowSpans는 수신기가 느린 것처럼 span 하나를 끝내는 데 100ms를 쓰고, 멈출 때까지 끝난 span을 센다.
type slowSpans struct {
	ended      int
	atShutdown int
}

func (*slowSpans) OnStart(context.Context, sdktrace.ReadWriteSpan) {}
func (s *slowSpans) OnEnd(sdktrace.ReadOnlySpan) {
	time.Sleep(100 * time.Millisecond)
	s.ended++
}
func (s *slowSpans) Shutdown(context.Context) error { s.atShutdown = s.ended; return nil }
func (*slowSpans) ForceFlush(context.Context) error { return nil }

// 종료할 때 쌓인 span을 모두 끝낸 뒤에 provider를 멈춘다. 먼저 멈추면 남은 span을 버려 대사가 맞지 않는다.
// DB에 닿지 않아 수를 저장하지 못해도 span은 내보내고 저장 실패를 알린다.
func TestRecordsClose_EndsQueuedSpans(t *testing.T) {
	pool, err := pgxpool.New(t.Context(), "postgres://gateway@127.0.0.1:1/runtime?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	spans, counter, log := &slowSpans{}, daily.NewCounter(), slog.New(slog.DiscardHandler)
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	r := &records{
		Recorder: telemetry.New(provider.Tracer("test"), counter, log),
		provider: provider, counter: counter, pool: pool, stop: func() {},
	}
	const received = 5
	for range received {
		r.Begin("github", time.Now()).End(daily.Stored)
	}
	err = r.close()
	if _, ok := errors.AsType[*pgconn.ConnectError](err); !ok {
		t.Errorf("종료 오류 %v, 기대값은 DB 연결 실패", err)
	}
	if spans.atShutdown != received {
		t.Errorf("provider를 멈출 때까지 끝난 span %d개, 기대값 %d개", spans.atShutdown, received)
	}
}
