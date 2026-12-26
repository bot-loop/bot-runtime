//go:build integration

package main

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/bot-loop/bot-runtime/codec"
	"github.com/bot-loop/bot-runtime/internal/sdkmetrics/metricstest"
	"github.com/bot-loop/bot-runtime/internal/testenv"
	"github.com/bot-loop/bot-runtime/publish"
	"github.com/bot-loop/bot-runtime/task"
)

// 운영과 같은 설정으로 떠서 큐를 받고, 멈추라면 멈춘다. 비밀번호가 틀리면 시작하지 않는다.
func TestRun_StartsAndStops(t *testing.T) {
	testenv.Temporal(t) // 서버 주소가 없으면 여기서 실패한다
	db, err := url.Parse(testenv.Postgres(t, "../../migrations"))
	if err != nil {
		t.Fatal(err)
	}
	password, _ := db.User.Password()
	for name, value := range map[string]string{
		"PGHOST": db.Hostname(), "PGPORT": db.Port(), "PGUSER": db.User.Username(),
		"PGDATABASE": strings.TrimPrefix(db.Path, "/"), "PGSSLMODE": "disable",
	} {
		t.Setenv(name, value)
	}
	env := settings(t)
	env[temporalAddress], env[temporalNamespace] = os.Getenv("ITEST_TEMPORAL_ADDRESS"), "default"
	env[codec.KeyringFileEnv] = file(t, `{"write":"a","keys":{"a":"`+base64.StdEncoding.EncodeToString(make([]byte, 32))+`"}}`)
	env[databasePassword] = file(t, password)
	env[metricsAddress] = "127.0.0.1:0"

	stop := make(chan any)
	close(stop)
	if err := run(t.Context(), getenv(env), slog.New(slog.DiscardHandler), stop); err != nil {
		t.Error(err)
	}
	env[databasePassword] = file(t, "wrong")
	if err := run(t.Context(), getenv(env), slog.New(slog.DiscardHandler), stop); err == nil {
		t.Error("틀린 비밀번호로 시작함")
	}
	env[databasePassword], env[codec.TLSServerNameEnv] = file(t, password), "temporal-frontend"
	if err := run(t.Context(), getenv(env), slog.New(slog.DiscardHandler), stop); err == nil || !strings.Contains(err.Error(), codec.TLSCertEnv) {
		t.Errorf("일부만 준 TLS 설정: 오류 %v", err)
	}

	// 지표 주소를 열지 못하면 지표 없이 돌지 않는다.
	used, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = used.Close() }()
	delete(env, codec.TLSServerNameEnv)
	env[metricsAddress] = used.Addr().String()
	if err := run(t.Context(), getenv(env), slog.New(slog.DiscardHandler), stop); err == nil || !strings.Contains(err.Error(), metricsAddress) {
		t.Errorf("이미 쓰는 지표 주소: 오류 %v", err)
	}
}

// SDK 지표를 내고, 멈추라는 신호를 받아도 보내던 게시의 활동은 끝내고 결과를 보낸다.
func TestRun_MetricsAndStopWaitsForActivity(t *testing.T) {
	o := testenv.TemporalOptions(t)
	db := testenv.Postgres(t, "../../migrations")
	u, err := url.Parse(db)
	if err != nil {
		t.Fatal(err)
	}
	password, _ := u.User.Password()
	for name, value := range map[string]string{
		"PGHOST": u.Hostname(), "PGPORT": u.Port(), "PGUSER": u.User.Username(),
		"PGDATABASE": strings.TrimPrefix(u.Path, "/"), "PGSSLMODE": "disable",
	} {
		t.Setenv(name, value)
	}
	env := settings(t)
	keyring := file(t, `{"write":"a","keys":{"a":"`+base64.StdEncoding.EncodeToString(make([]byte, 32))+`"}}`)
	metrics := metricstest.FreeAddress(t)
	env[temporalAddress], env[temporalNamespace] = o.HostPort, o.Namespace
	env[codec.KeyringFileEnv], env[databasePassword], env[metricsAddress] = keyring, file(t, password), metrics
	env[botsDir] = "../../examples/bots"
	env[settingsFile] = file(t, `{"slack_apps": {"chat": "A0CHAT"}, "values": {"doc_answer_rooms": [], "code_research_rooms": [],
		"deploy_config_repositories": ["example-org/deploy"], "deploy_report_room": ["C0REPORT"]}}`)
	payloads, err := codec.Load(keyring)
	if err != nil {
		t.Fatal(err)
	}
	c, err := payloads.Dial(t.Context(), getenv(env), o)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// 게시기가 작업을 다시 만들 때 읽는 inbox를 잠가 활동이 끝나지 않게 한다.
	conn, err := pgx.Connect(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	lock, err := conn.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lock.Exec(t.Context(), "LOCK TABLE inbox IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}

	stop, done := make(chan any), make(chan error, 1)
	go func() { done <- run(t.Context(), getenv(env), slog.New(slog.DiscardHandler), stop) }()

	const queue = "publisher-test"
	job := task.Task{
		TaskID: "deploy-verify:github:none", BotID: "deploy-verify", BotVersion: "0000000000000000",
		EventRef: task.EventRef{Source: "github", Tenant: "example-org", Type: "push", DedupeKey: "none", ReceivedAt: time.Now().UTC().Truncate(time.Second), InboxID: 1},
		Trigger:  task.TriggerHuman, OnBehalfOf: "github:example-org/operator", DataScope: "internal",
		Deadline:    time.Now().Add(time.Hour).UTC().Truncate(time.Second),
		Budget:      task.Budget{MaxTokens: 1000, TimeoutSeconds: 60},
		TraceParent: "00-0af7651916cd43dd8448eb211c80319c-00f067aa0ba902b7-01",
		Input:       &task.Input{BodyRole: "data", BodyOrigin: "github_webhook", Body: []byte("{}")},
		ReplyTo:     &task.Target{Kind: "slack", App: "chat", Channel: "C0REPORT"},
	}
	out, err := job.NewOutput(task.Result{Body: "답"})
	if err != nil {
		t.Fatal(err)
	}
	caller := worker.New(c, queue, worker.Options{})
	call := func(ctx workflow.Context) error {
		return workflow.ExecuteActivity(workflow.WithActivityOptions(ctx, publish.Options()), publish.OutputActivity, job, out).Get(ctx, nil)
	}
	caller.RegisterWorkflowWithOptions(call, workflow.RegisterOptions{Name: "call"})
	if err := caller.Start(); err != nil {
		t.Fatal(err)
	}
	defer caller.Stop()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	started, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{TaskQueue: queue}, "call")
	if err != nil {
		t.Fatal(err)
	}
	metricstest.Await(t, metrics, "temporal_activity_schedule_to_start_latency_seconds_bucket", `task_queue="publisher"`)

	close(stop)
	select {
	case err := <-done:
		t.Fatalf("보내던 게시를 두고 끝남: %v", err)
	case <-time.After(3 * time.Second):
	}
	if err := lock.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-ctx.Done():
		t.Fatal("게시를 끝낸 뒤에도 멈추지 않음")
	}
	// inbox에 그 이벤트가 없어 게시 거부로 끝난다. 활동이 끊겼으면 다른 오류이거나 결과가 오지 않는다.
	var rejected *temporal.ApplicationError
	if err := started.Get(ctx, nil); !errors.As(err, &rejected) || !strings.Contains(rejected.Error(), "부른 이벤트나 예약이 없음") {
		t.Errorf("멈추는 동안 끝냈어야 할 게시: %v", err)
	}
}
