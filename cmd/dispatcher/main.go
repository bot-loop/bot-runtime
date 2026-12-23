// dispatcher는 inbox의 이벤트를 봇 정의에 맞춰 나눈다.
package main

import (
	"context"
	"flag"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata" // 시간대 DB가 없는 이미지에서도 schedule의 timezone을 확인한다

	"github.com/bot-loop/bot-runtime/dispatch"
	"github.com/bot-loop/bot-runtime/inbox"
)

const usage = `사용법:
  dispatcher preview -bots <정의 디렉터리들의 상위 디렉터리> -settings <설정 JSON 파일>

preview는 저장된 커서 뒤의 이벤트를 나눈 결과를 로그로만 낸다. 작업을 시작하지 않고 커서도 옮기지 않는다.
DB 접속 문자열은 환경 변수 DATABASE_URL로 받는다.
`

// 측정값이 아닌 설계 값이다.
const (
	pageSize    = 20 // 본문이 하나에 2MiB까지라 한 번에 읽는 양을 작게 둔다
	pollEvery   = time.Second
	reloadEvery = 30 * time.Second
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Getenv("DATABASE_URL"), os.Stderr))
}

// run의 종료 코드: 0 신호를 받고 끝남, 1 실패, 2 잘못된 사용.
func run(ctx context.Context, args []string, databaseURL string, stderr io.Writer) int {
	flags := flag.NewFlagSet("preview", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	bots, settings := flags.String("bots", "", ""), flags.String("settings", "", "")
	if len(args) == 0 || args[0] != "preview" || flags.Parse(args[1:]) != nil || flags.NArg() > 0 ||
		*bots == "" || *settings == "" || databaseURL == "" {
		_, _ = io.WriteString(stderr, usage)
		return 2
	}
	log := slog.New(slog.NewJSONHandler(stderr, nil))
	if err := preview(ctx, *bots, *settings, databaseURL, log); err != nil {
		log.Error("dispatcher 종료", "error", err)
		return 1
	}
	return 0
}

func preview(ctx context.Context, bots, settings, databaseURL string, log *slog.Logger) error {
	defs, err := dispatch.OpenDefinitions(bots, settings)
	if err != nil {
		return err
	}
	store, err := inbox.Open(ctx, databaseURL)
	if err != nil {
		return err
	}
	defer store.Close()
	after, err := store.Cursor(ctx, inbox.ConsumerDispatcher)
	if err != nil {
		return err
	}
	log.Info("preview 시작. 작업을 시작하지 않고 커서도 옮기지 않음", "after", after)
	return follow(ctx, defs, store, after, log)
}

type reader interface {
	Read(ctx context.Context, after int64, limit int) (inbox.Page, error)
}

// follow는 ctx가 끝날 때까지 after 뒤의 이벤트를 나눈다.
func follow(ctx context.Context, defs *dispatch.Definitions, store reader, after int64, log *slog.Logger) error {
	reloaded := time.Now()
	for ctx.Err() == nil {
		if time.Since(reloaded) >= reloadEvery {
			reloaded = time.Now()
			switch changed, err := defs.Reload(); {
			case err != nil:
				log.Error("정의를 다시 읽지 못해 이전 정의를 씀", "error", err)
			case changed:
				log.Info("바뀐 정의를 읽음")
			}
		}
		page, err := store.Read(ctx, after, pageSize)
		if err != nil && ctx.Err() == nil {
			log.Error("inbox를 읽지 못해 다시 시도함", "error", err)
		}
		if err != nil || page.Next == after {
			select {
			case <-ctx.Done():
			case <-time.After(pollEvery):
			}
			continue
		}
		result, err := defs.Index().Route(page)
		if err != nil {
			return err
		}
		for _, t := range result.Tasks {
			log.Info("routed", "task_id", t.TaskID, "bot_version", t.BotVersion, "inbox_id", t.EventRef.InboxID)
		}
		result.Log(log)
		after = result.Next
	}
	return nil
}
