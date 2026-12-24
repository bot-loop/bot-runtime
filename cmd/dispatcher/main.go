// dispatcher는 inbox의 이벤트를 봇 정의에 맞춰 나누고, 봇을 배포 없이 멈추고 다시 켠다.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
	_ "time/tzdata" // 시간대 DB가 없는 이미지에서도 schedule의 timezone을 확인한다

	"go.temporal.io/sdk/client"

	"github.com/bot-loop/bot-runtime/codec"
	"github.com/bot-loop/bot-runtime/dispatch"
	"github.com/bot-loop/bot-runtime/inbox"
)

const usage = `사용법:
  dispatcher preview -bots <정의 디렉터리들의 상위 디렉터리> -settings <설정 JSON 파일>
  dispatcher block   -bot <봇 id> -scope <start|unapproved> -by <누가> -reason <이유> -bots <정의 디렉터리들의 상위 디렉터리>
  dispatcher unblock -bot <봇 id> -scope <start|unapproved> -by <누가>
  dispatcher cancel  -bot <봇 id> -by <누가> -reason <이유>
  dispatcher blocks

preview는 저장된 커서 뒤의 이벤트를 나눈 결과를 로그로만 낸다. 작업을 시작하지 않고 커서도 옮기지 않는다.
block은 새 실행(start)이나 사람 승인이 없는 게시와 쓰기(unapproved)를 막고 unblock은 푼다. blocks는 걸린 차단을 보여 준다.
cancel은 진행 중인 실행을 취소한다. 새 실행은 막지 않는다. TEMPORAL_ADDRESS, TEMPORAL_NAMESPACE, TEMPORAL_CODEC_KEYRING_FILE이 필요하다.
봇 id 자리에 '*'를 적으면 모든 봇이다.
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

// commands는 명령마다 모두 적어야 하는 플래그다.
var commands = map[string][]string{
	"preview": {"bots", "settings"},
	"block":   {"bot", "scope", "by", "reason", "bots"},
	"unblock": {"bot", "scope", "by"},
	"cancel":  {"bot", "by", "reason"},
	"blocks":  {},
}

// parse는 빠지거나 모르는 플래그, 남는 인자가 있으면 거짓이다.
func parse(args []string) (command string, values map[string]string, ok bool) {
	if len(args) == 0 || commands[args[0]] == nil {
		return "", nil, false
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	given := map[string]*string{}
	for _, name := range commands[args[0]] {
		given[name] = flags.String(name, "", "")
	}
	if flags.Parse(args[1:]) != nil || flags.NArg() > 0 {
		return "", nil, false
	}
	values = map[string]string{}
	for name, value := range given {
		if values[name] = *value; *value == "" {
			return "", nil, false
		}
	}
	return args[0], values, true
}

// run의 종료 코드: 0 명령을 마쳤거나 신호를 받고 끝남, 1 실패, 2 잘못된 사용.
func run(ctx context.Context, args []string, databaseURL string, stderr io.Writer) int {
	command, values, ok := parse(args)
	if !ok || databaseURL == "" {
		_, _ = io.WriteString(stderr, usage)
		return 2
	}
	log := slog.New(slog.NewJSONHandler(stderr, nil))
	var err error
	if command == "preview" {
		err = preview(ctx, values["bots"], values["settings"], databaseURL, log)
	} else {
		err = operate(ctx, command, values, databaseURL, log)
	}
	if err != nil {
		log.Error("dispatcher 종료", "error", err)
		return 1
	}
	return 0
}

// operate는 봇을 멈추거나 다시 켜고, 끝에 걸려 있는 차단을 모두 보여 준다.
func operate(ctx context.Context, command string, v map[string]string, databaseURL string, log *slog.Logger) error {
	blocks, err := dispatch.OpenBlocks(ctx, databaseURL, log)
	if err != nil {
		return err
	}
	defer blocks.Close()
	bot, scope := v["bot"], dispatch.Scope(v["scope"])
	switch command {
	case "block":
		if bot != dispatch.AllBots { // 오타가 난 id를 막으면 멈춘 것으로 알고 지나간다
			if _, err := os.Stat(filepath.Join(v["bots"], bot, "bot.yaml")); err != nil {
				return fmt.Errorf("정의가 없는 봇 %q: %w", bot, err)
			}
		}
		err = blocks.Block(ctx, bot, scope, v["by"], v["reason"])
	case "unblock":
		err = blocks.Unblock(ctx, bot, scope, v["by"])
	case "cancel":
		err = cancelRuns(ctx, blocks, v, log)
	}
	if err != nil {
		return err
	}
	active, err := blocks.Active(ctx)
	if err != nil {
		return err
	}
	for _, b := range active {
		until := "풀 때까지"
		if b.Until != nil {
			until = b.Until.UTC().Format(time.RFC3339)
		}
		log.Info("걸린 차단", "bot_id", b.BotID, "scope", b.Scope, "by", b.By, "reason", b.Reason, "at", b.At, "until", until)
	}
	log.Info("끝", "command", command, "blocks", len(active))
	return nil
}

func cancelRuns(ctx context.Context, blocks *dispatch.Blocks, v map[string]string, log *slog.Logger) error {
	payloads, err := codec.Load(os.Getenv(codec.KeyringFileEnv))
	if err != nil {
		return err
	}
	address, namespace := os.Getenv("TEMPORAL_ADDRESS"), os.Getenv("TEMPORAL_NAMESPACE")
	if address == "" || namespace == "" { // 비면 SDK가 기본 주소의 default 네임스페이스에 연결한다
		return errors.New("환경 변수 TEMPORAL_ADDRESS와 TEMPORAL_NAMESPACE가 모두 있어야 함")
	}
	c, err := payloads.Dial(ctx, client.Options{HostPort: address, Namespace: namespace, Logger: log})
	if err != nil {
		return err
	}
	defer c.Close()
	n, err := blocks.Cancel(ctx, c, v["bot"], v["by"], v["reason"])
	log.Info("취소를 요청함", "bot_id", v["bot"], "runs", n)
	return err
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
