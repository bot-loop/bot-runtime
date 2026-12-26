//go:build integration

package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/bot-loop/bot-runtime/botdef"
	"github.com/bot-loop/bot-runtime/internal/sdkmetrics/metricstest"
	"github.com/bot-loop/bot-runtime/task"
	"github.com/bot-loop/bot-runtime/worker/agent"
)

// 가짜 bot-guard가 계약의 인자를 받았을 때만 답한다.
const launcher = `#!/bin/sh
[ "$1 $2 $4 $5" = "run --policy -- claude" ] || exit 1
cat >/dev/null
sleep 1
echo '{"type":"result","is_error":false,"result":"답"}'
`

const definition = `id: helper
owner: platform-team
tier: domain
enabled: true
kind: agent
triggers: [{source: schedule, name: daily, cron: "0 9 * * *", timezone: UTC, missed_run: skip}]
prompt: {file: prompt.md}
agent: {cli: claude-code, sandbox_policy: strict}
models: [{provider: example, name: example-model}]
tools: []
actions: []
output: {publish: none}
data_scope: internal
budget: {max_concurrency: 1, max_runs_per_day: 1, max_tokens_per_run: 1000, timeout: 1m, max_cost_per_day: 1}
`

func callAgent(ctx workflow.Context, t task.Task) (out task.Output, err error) {
	err = workflow.ExecuteActivity(workflow.WithActivityOptions(ctx, agent.Options(t)), agent.ActivityName, t).Get(ctx, &out)
	return out, err
}

// 워크플로는 다른 큐에서 돌고 활동만 agent 큐의 워커가 받는다.
func TestAgentWorker(t *testing.T) {
	root := t.TempDir()
	for file, text := range map[string]string{
		"bot-guard":             launcher,
		"policies/strict.toml":  "",
		"work/.keep":            "",
		"bots/runtime.yaml":     "max_total_concurrency: 1\n",
		"bots/helper/bot.yaml":  definition,
		"bots/helper/prompt.md": "답한다.\n",
	} {
		file = filepath.Join(root, file)
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	traces := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(traces.Close)
	c, metrics := startProcess(t, map[string]string{
		"WORKER_TASK_QUEUE": agent.TaskQueue, tracesEndpoint: traces.URL + "/v1/traces",
		"BOTS_DIR": filepath.Join(root, "bots"), "AGENT_LAUNCHER": filepath.Join(root, "bot-guard"),
		"AGENT_POLICY_DIR": filepath.Join(root, "policies"), "AGENT_WORK_DIR": filepath.Join(root, "work"),
	})
	caller := worker.New(c, "itest-caller", worker.Options{})
	caller.RegisterWorkflow(callAgent)
	if err := caller.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(caller.Stop)

	dir := filepath.Join(root, "bots", "helper")
	data, err := os.ReadFile(filepath.Join(dir, "bot.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	def, err := botdef.Parse("bot.yaml", data)
	if err != nil {
		t.Fatal(err)
	}
	version, err := botdef.Version(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	job, err := task.FromSchedule(task.Run{
		Bot: def, Version: version, Deadline: now.Add(time.Hour),
		TraceParent: "00-0af7651916cd43dd8448eb211c80319c-00f067aa0ba902b7-01",
	}, "daily", now, nil)
	if err != nil {
		t.Fatal(err)
	}
	run, err := c.ExecuteWorkflow(t.Context(), client.StartWorkflowOptions{TaskQueue: "itest-caller"}, callAgent, job)
	if err != nil {
		t.Fatal(err)
	}
	var out task.Output
	if err := run.Get(t.Context(), &out); err != nil {
		t.Fatal(err)
	}
	if err := task.CheckOutput(job, out); err != nil || out.Body != "답" || len(out.BodyOrigins) != 1 || out.BodyOrigins[0] != task.OriginAgentSandbox {
		t.Errorf("출력 %+v, %v", out, err)
	}
	metricstest.Await(t, metrics, activityWait, `task_queue="agent"`, `activity_type="agent_run"`)
}
