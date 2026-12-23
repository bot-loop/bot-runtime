package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sync"

	"github.com/bot-loop/bot-runtime/gateway"
	"github.com/bot-loop/bot-runtime/gateway/slack"
	"github.com/bot-loop/bot-runtime/netout"
)

const slackTokenFiles = "GATEWAY_SLACK_APP_TOKEN_FILES"

type slackApp struct {
	*slack.App
	file string // 앱 id는 연결한 뒤에 알 수 있어 로그에서 앱을 가르는 이름으로 쓴다
}

// slackApps는 앱 수준 토큰 파일마다 앱 하나를 만든다. 목록이 비면 Slack을 받지 않는다.
func slackApps() ([]slackApp, error) {
	files := splitList(os.Getenv(slackTokenFiles))
	if len(files) == 0 {
		return nil, nil
	}
	client, err := netout.New(slack.OpenURL)
	if err != nil {
		return nil, err
	}
	var apps []slackApp
	for _, file := range files {
		token, err := readSecret(file)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", slackTokenFiles, err)
		}
		app, err := slack.New(token, client)
		if err != nil {
			return nil, fmt.Errorf("%s: %s: %w", slackTokenFiles, file, err)
		}
		apps = append(apps, slackApp{app, file})
	}
	return apps, nil
}

// startSlack은 앱마다 수신을 시작한다. 돌려준 함수는 수신을 멈추고 저장하던 이벤트를 기다린다.
func startSlack(ctx context.Context, store gateway.Store, log *slog.Logger, apps []slackApp) func() {
	ctx, cancel := context.WithCancel(ctx)
	var running sync.WaitGroup
	for _, app := range apps {
		running.Go(func() { app.Run(ctx, store, log.With("token_file", app.file)) })
	}
	return func() {
		cancel()
		running.Wait()
	}
}
