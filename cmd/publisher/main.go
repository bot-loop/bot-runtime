// publisher는 publisher 큐의 게시 활동을 받는다. Slack과 GitHub의 게시 토큰을 갖고 모델을 부르지 않는다.
// 설정은 환경 변수로 받는다(README.md 「게시기」).
package main

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"time"
	_ "time/tzdata" // 시간대 DB가 없는 이미지에서도 정의의 timezone을 확인한다

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"github.com/bot-loop/bot-runtime/codec"
	"github.com/bot-loop/bot-runtime/dispatch"
	"github.com/bot-loop/bot-runtime/inbox"
	"github.com/bot-loop/bot-runtime/internal/sdkmetrics"
	"github.com/bot-loop/bot-runtime/netout"
	"github.com/bot-loop/bot-runtime/publish"
)

// 환경 변수. _FILE과 _FILES는 비밀값이나 설정 파일의 경로다.
const (
	temporalAddress   = "TEMPORAL_ADDRESS"
	temporalNamespace = "TEMPORAL_NAMESPACE"
	botsDir           = "BOTS_DIR"
	settingsFile      = "PUBLISHER_SETTINGS_FILE"
	databasePassword  = "PUBLISHER_DATABASE_PASSWORD_FILE"
	slackTokens       = "PUBLISHER_SLACK_TOKEN_FILES"
	githubToken       = "PUBLISHER_GITHUB_TOKEN_FILE"
	approvalKeys      = "PUBLISHER_APPROVAL_KEYS_FILE"
	metricsAddress    = "PUBLISHER_METRICS_ADDRESS" // 선택. 비우면 sdkmetrics.DefaultAddress
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(context.Background(), os.Getenv, log, worker.InterruptCh()); err != nil {
		log.Error("게시기 종료", "error", err.Error())
		os.Exit(1)
	}
}

// run은 interrupt를 받을 때까지 게시한다. 정의와 설정은 시작할 때 한 번 읽는다.
func run(ctx context.Context, getenv func(string) string, log *slog.Logger, interrupt <-chan any) error {
	env, err := require(getenv, temporalAddress, temporalNamespace, codec.KeyringFileEnv, botsDir, settingsFile,
		databasePassword, slackTokens, githubToken, approvalKeys)
	if err != nil {
		return err
	}
	p, err := offline(env)
	if err != nil {
		return err
	}
	password, err := readSecret(env[databasePassword])
	if err != nil {
		return err
	}
	// 나머지 접속 정보는 pgx가 PGHOST 같은 libpq 환경 변수에서 읽는다.
	dsn := "postgres://?password=" + url.QueryEscape(password)
	events, err := inbox.Open(ctx, dsn)
	if err != nil {
		return err
	}
	defer events.Close()
	blocks, err := dispatch.OpenBlocks(ctx, dsn, log)
	if err != nil {
		return err
	}
	defer blocks.Close()
	once, err := publish.OpenOnce(ctx, dsn)
	if err != nil {
		return err
	}
	defer once.Close()
	p.Inbox, p.Allow, p.Once = events, blocks.CheckApproval, once

	payloads, err := codec.Load(env[codec.KeyringFileEnv])
	if err != nil {
		return err
	}
	metrics, stopMetrics, err := sdkmetrics.Serve(cmp.Or(getenv(metricsAddress), sdkmetrics.DefaultAddress))
	if err != nil {
		return fmt.Errorf("%s: %w", metricsAddress, err)
	}
	defer stopMetrics()
	c, err := payloads.Dial(ctx, getenv, client.Options{HostPort: env[temporalAddress], Namespace: env[temporalNamespace], MetricsHandler: metrics})
	if err != nil {
		return err
	}
	defer c.Close()
	w := worker.New(c, publish.TaskQueue, worker.Options{
		DisableWorkflowWorker: true,
		WorkerStopTimeout:     time.Minute, // 보내던 게시를 끝내고 기록한다
	})
	p.Register(w)
	return w.Run(interrupt)
}

// offline은 파일과 환경 변수만으로 정할 수 있는 부분을 만든다.
func offline(env map[string]string) (*publish.Publisher, error) {
	defs, err := dispatch.OpenDefinitions(env[botsDir], env[settingsFile])
	if err != nil {
		return nil, err
	}
	keysJSON, err := os.ReadFile(env[approvalKeys])
	if err != nil {
		return nil, err
	}
	var keys map[string]string
	if err := json.Unmarshal(keysJSON, &keys); err != nil {
		return nil, fmt.Errorf("%s: %w", approvalKeys, err)
	}
	verifier, err := publish.NewVerifier(keys)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", approvalKeys, err)
	}
	external, err := netout.New(publish.SlackURL, publish.GitHubURL)
	if err != nil {
		return nil, err
	}
	github, err := tokenFile(env[githubToken], "")
	if err != nil {
		return nil, err
	}
	p := &publish.Publisher{
		Index: defs.Index(), Verifier: verifier,
		Slack: map[string]*publish.Slack{}, GitHub: publish.NewGitHub(github, external),
	}
	for item := range strings.SplitSeq(env[slackTokens], ",") {
		app, path, ok := strings.Cut(strings.TrimSpace(item), "=")
		if !ok || p.Slack[app] != nil || app != "chat" && app != "approval" && app != "notify" {
			return nil, fmt.Errorf("%s: %q는 <chat|approval|notify>=<파일> 형식이고 앱마다 하나여야 함", slackTokens, item)
		}
		token, err := tokenFile(path, "xoxb-")
		if err != nil {
			return nil, err
		}
		p.Slack[app] = publish.NewSlack(token, external)
	}
	return p, nil
}

// tokenFile은 path의 토큰을 부를 때마다 다시 읽는다. 지금 읽을 수 없거나 prefix가 다르면 오류다.
func tokenFile(path, prefix string) (publish.Token, error) {
	read := func() (string, error) {
		token, err := readSecret(path)
		if err == nil && !strings.HasPrefix(token, prefix) {
			err = fmt.Errorf("%s의 토큰이 %s로 시작하지 않음", path, prefix)
		}
		return token, err
	}
	_, err := read()
	return read, err
}

// readSecret은 파일의 비밀값을 읽는다. 앞뒤 공백은 뺀다.
func readSecret(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	value := strings.TrimSpace(string(data))
	if value == "" {
		return "", fmt.Errorf("%s 파일이 비어 있음", path)
	}
	return value, nil
}

// require는 필수 환경 변수를 읽고, 빠진 이름을 한 번에 알린다.
func require(getenv func(string) string, names ...string) (map[string]string, error) {
	values := map[string]string{}
	var missing []error
	for _, name := range names {
		if values[name] = getenv(name); values[name] == "" {
			missing = append(missing, fmt.Errorf("환경 변수 %s가 없음", name))
		}
	}
	return values, errors.Join(missing...)
}
