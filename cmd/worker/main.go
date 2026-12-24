// worker는 Temporal 작업 큐 하나에서 실행을 받는 공용 워커다. 받는 활동은 큐가 정한다.
// 설정은 환경 변수로 받는다(README.md 「워커」).
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	_ "time/tzdata" // 시간대 DB가 없는 이미지에서도 정의의 timezone을 확인한다

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"github.com/bot-loop/bot-runtime/codec"
	"github.com/bot-loop/bot-runtime/worker/agent"
)

func main() {
	if err := run(context.Background(), os.Getenv, worker.InterruptCh()); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "worker:", err)
		os.Exit(1)
	}
}

// run은 interrupt를 받을 때까지 작업을 받는다. agent 큐면 에이전트 워커, 아니면 처리기 워커다.
// 한 프로세스에서 둘을 띄우지 않는다. 샌드박스 호스트가 처리기를, 처리기 호스트가 런처를 떠안게 된다.
func run(ctx context.Context, getenv func(string) string, interrupt <-chan any) error {
	names := []string{"TEMPORAL_ADDRESS", "TEMPORAL_NAMESPACE", "WORKER_TASK_QUEUE", "BOTS_DIR", codec.KeyringFileEnv}
	if getenv("WORKER_TASK_QUEUE") == agent.TaskQueue {
		names = append(names, tracesEndpoint)
	}
	values, err := require(getenv, names...)
	if err != nil {
		return err
	}
	payloads, err := codec.Load(values[4])
	if err != nil {
		return err
	}
	c, err := payloads.Dial(ctx, client.Options{HostPort: values[0], Namespace: values[1]})
	if err != nil {
		return err
	}
	defer c.Close()
	if values[2] == agent.TaskQueue {
		return runAgentWorker(ctx, c, getenv, interrupt)
	}
	w, err := newHandlerWorker(c, values[2], values[3])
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
