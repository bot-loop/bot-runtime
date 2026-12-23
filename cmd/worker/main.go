// worker는 Temporal 작업 큐에서 실행을 받는 공용 워커다. 지금은 agent 큐만 받는다.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
	_ "time/tzdata" // 시간대 DB가 없는 이미지에서도 정의의 timezone을 확인한다

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"github.com/bot-loop/bot-record/otelrecord"

	"github.com/bot-loop/bot-runtime/codec"
)

func main() {
	if err := run(context.Background(), os.Getenv, worker.InterruptCh()); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "worker:", err)
		os.Exit(1)
	}
}

// run은 interrupt를 받을 때까지 작업을 받는다.
func run(ctx context.Context, getenv func(string) string, interrupt <-chan any) (err error) {
	values, err := require(getenv, "TEMPORAL_ADDRESS", "TEMPORAL_NAMESPACE", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", codec.KeyringFileEnv)
	if err != nil {
		return err
	}
	payloads, err := codec.Load(values[3])
	if err != nil {
		return err
	}
	provider, err := otelrecord.NewProvider(ctx, otelrecord.ExportConfig{EndpointURL: values[2], ServiceName: "bot-runtime-worker"})
	if err != nil {
		return err
	}
	defer func() { // 남은 span을 내보낸다
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		err = errors.Join(err, provider.Shutdown(ctx))
	}()
	c, err := payloads.Dial(ctx, client.Options{HostPort: values[0], Namespace: values[1]})
	if err != nil {
		return err
	}
	defer c.Close()
	w, err := newAgentWorker(c, provider.Tracer("github.com/bot-loop/bot-runtime/worker"), getenv)
	if err != nil {
		return err
	}
	return w.Run(interrupt)
}

// require는 필수 환경 변수를 names 순서로 읽고, 빠진 이름을 한 번에 알린다.
func require(getenv func(string) string, names ...string) ([]string, error) {
	values := make([]string, len(names))
	var missing []error
	for i, name := range names {
		if values[i] = getenv(name); values[i] == "" {
			missing = append(missing, fmt.Errorf("환경 변수 %s가 없음", name))
		}
	}
	return values, errors.Join(missing...)
}
