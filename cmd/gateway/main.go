// gateway는 웹훅과 Slack 이벤트를 받아 inbox에 저장하는 관문이다. 설정은 환경 변수로 받는다(README.md 「관문」).
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/bot-loop/bot-runtime/gateway"
	"github.com/bot-loop/bot-runtime/gateway/github"
	"github.com/bot-loop/bot-runtime/inbox"
)

const (
	defaultListen   = "127.0.0.1:8080"
	shutdownTimeout = 15 * time.Second
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err := run(ctx, log)
	stop()
	if err != nil {
		log.Error("관문 종료", "err", err.Error())
		os.Exit(1)
	}
}

type config struct {
	listen string
	dsn    string
	traces string // span을 보낼 전체 주소
	hooks  []gateway.Webhook
	slack  []slackApp

	cleanEvery time.Duration // inbox를 정리하는 주기
}

func loadConfig() (config, error) {
	c := config{listen: os.Getenv("GATEWAY_LISTEN"), traces: os.Getenv(tracesEndpoint), cleanEvery: cleanEvery}
	if c.listen == "" {
		c.listen = defaultListen
	}
	password, passwordErr := secretFile("GATEWAY_DATABASE_PASSWORD_FILE")
	// 나머지 접속 정보는 pgx가 PGHOST 같은 libpq 환경 변수에서 읽는다.
	c.dsn = "postgres://?password=" + url.QueryEscape(string(password))
	github, githubErr := githubWebhook()
	jira, jiraErr := jiraWebhook()
	c.hooks = []gateway.Webhook{github, jira}
	var slackErr, tracesErr error
	c.slack, slackErr = slackApps()
	if c.traces == "" {
		tracesErr = fmt.Errorf("%s가 비어 있음", tracesEndpoint)
	}
	return c, errors.Join(passwordErr, githubErr, jiraErr, slackErr, tracesErr)
}

func githubWebhook() (gateway.Webhook, error) {
	secret, err := secretFile("GATEWAY_GITHUB_SECRET_FILE")
	if err != nil {
		return gateway.Webhook{}, err
	}
	hook, err := github.Webhook(secret, splitList(os.Getenv("GATEWAY_GITHUB_REPOS")))
	if err != nil {
		return gateway.Webhook{}, fmt.Errorf("GATEWAY_GITHUB_REPOS: %w", err)
	}
	return hook, nil
}

// secretFile은 환경 변수 key가 가리키는 파일의 비밀값을 읽는다. 앞뒤 공백은 뺀다.
func secretFile(key string) ([]byte, error) {
	path := os.Getenv(key)
	if path == "" {
		return nil, fmt.Errorf("%s가 비어 있음", key)
	}
	value, err := readSecret(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	return value, nil
}

func readSecret(path string) ([]byte, error) {
	value, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if value = bytes.TrimSpace(value); len(value) == 0 {
		return nil, fmt.Errorf("%s 파일이 비어 있음", path)
	}
	return value, nil
}

func splitList(value string) []string {
	var items []string
	for item := range strings.SplitSeq(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			items = append(items, item)
		}
	}
	return items
}

// run은 ctx가 끝날 때까지 받는다. 끝나면 받던 요청과 이벤트를 마치고 돌아온다.
func run(ctx context.Context, log *slog.Logger) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	return serve(ctx, log, cfg)
}

func serve(ctx context.Context, log *slog.Logger, cfg config) (err error) {
	store, err := inbox.Open(ctx, cfg.dsn)
	if err != nil {
		return err
	}
	defer store.Close()
	records, err := openRecords(ctx, cfg, log)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, records.close()) }()
	for i := range cfg.hooks {
		cfg.hooks[i].Recorder = records.Recorder
	}
	for _, app := range cfg.slack {
		app.Recorder = records.Recorder
	}
	server, err := gateway.NewServer(store, log, cfg.hooks...)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", cfg.listen)
	if err != nil {
		return err
	}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	log.Info("수신 시작", "address", listener.Addr().String(), "slack_apps", len(cfg.slack))
	stopClean := startClean(ctx, log, store, cfg.cleanEvery)
	defer stopClean()
	stopSlack := startSlack(ctx, store, log, cfg.slack)
	defer stopSlack()

	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	return server.Shutdown(shutdownCtx)
}
