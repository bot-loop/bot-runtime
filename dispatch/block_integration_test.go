//go:build integration

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"testing"
	"time"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/bot-loop/bot-runtime/internal/testenv"
)

func openBlocks(t *testing.T, db string) *Blocks {
	t.Helper()
	b, err := OpenBlocks(t.Context(), db, slog.New(slog.NewTextHandler(t.Output(), nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	return b
}

func TestBlock_NoNewRunsUntilUnblocked(t *testing.T) {
	s := newServer(t)
	s.blocked = openBlocks(t, s.DB).StartBlocked
	operator := openBlocks(t, s.DB) // 디스패처와 다른 프로세스에서 건다
	log := s.inProcess(t, s.temporal)
	send := func(round string) (first, second []string) {
		t.Helper()
		for i := range 2 * pageSize {
			key := fmt.Sprintf("%s-%02d", round, i)
			s.put(t, key+"-one", mention("C001", ""))
			s.put(t, key+"-two", mention("C002", ""))
			first, second = append(first, "bot-001:slack:"+key+"-one"), append(second, "bot-002:slack:"+key+"-two")
		}
		end := s.end(t)
		waitFor(t, round+"의 커서가 끝까지 감", func() bool { return s.cursor(t) == end })
		return first, second
	}
	if first, _ := send("before"); len(s.runs(t, first)) != len(first) {
		t.Fatal("차단 전의 실행이 시작되지 않음")
	}
	if err := operator.Block(t.Context(), "bot-001", ScopeStart, "운영자", "잘못된 답"); err != nil {
		t.Fatal(err)
	}
	blocked, other := send("blocked")
	if got := s.runs(t, blocked); len(got) != 0 {
		t.Errorf("차단 뒤 새 실행 %v", slices.Sorted(maps.Keys(got)))
	}
	if got := s.runs(t, other); len(got) != len(other) {
		t.Errorf("다른 봇의 실행 %d개, 기대값 %d", len(got), len(other))
	}
	if got := count(t, log, "msg=blocked "); got != len(blocked) {
		t.Errorf("버린 작업의 로그 %d줄, 기대값 %d", got, len(blocked))
	}
	if err := operator.Unblock(t.Context(), "bot-001", ScopeStart, "운영자"); err != nil {
		t.Fatal(err)
	}
	if first, _ := send("after"); len(s.runs(t, first)) != len(first) {
		t.Error("차단을 푼 뒤의 실행이 시작되지 않음")
	}
	if got := s.runs(t, blocked); len(got) != 0 {
		t.Errorf("버린 작업이 뒤늦게 시작됨 %v", slices.Sorted(maps.Keys(got)))
	}
}

func TestBlock_RecordsWhoAndWhen(t *testing.T) {
	b := openBlocks(t, testenv.Postgres(t, "../migrations"))
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	b.now = func() time.Time { return now }
	ctx := t.Context()
	for _, scope := range []Scope{ScopeStart, ScopeUnapproved} {
		for _, bot := range []string{"a", AllBots} {
			if err := b.Block(ctx, bot, scope, "건 사람", "이유"); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, err := range map[string]error{
		"누가 없음":   b.Block(ctx, "a", ScopeStart, "", "이유"),
		"이유 없음":   b.Block(ctx, "a", ScopeStart, "건 사람", ""),
		"모르는 범위":  b.Block(ctx, "a", "stop", "건 사람", "이유"),
		"푼 사람 없음": b.Unblock(ctx, "a", ScopeStart, ""),
	} {
		if err == nil {
			t.Errorf("%s: 받아들임", name)
		}
	}
	if !b.StartBlocked(ctx, "b") {
		t.Error("모든 봇의 차단이 걸리지 않음")
	}
	now = now.Add(time.Hour)
	if err := b.Unblock(ctx, AllBots, ScopeStart, "푼 사람"); err != nil {
		t.Fatal(err)
	}
	if err := b.Unblock(ctx, AllBots, ScopeStart, "푼 사람"); !errors.Is(err, ErrNotBlocked) {
		t.Errorf("두 번째로 풀 때의 오류 %v", err)
	}
	if !b.StartBlocked(ctx, "a") || b.StartBlocked(ctx, "b") || b.CheckApproval(ctx, "b", nil) == nil {
		t.Error("푼 것과 다른 봇이나 범위의 차단이 바뀜")
	}
	var got string
	err := b.pool.QueryRow(ctx, `
SELECT string_agg(concat_ws(' ', bot_id, scope, blocked_by, blocked_at AT TIME ZONE 'UTC', released_by, released_at AT TIME ZONE 'UTC'), '; ' ORDER BY id)
  FROM bot_block`).Scan(&got)
	if want := "a start 건 사람 2026-03-10 12:00:00; * start 건 사람 2026-03-10 12:00:00 푼 사람 2026-03-10 13:00:00; " +
		"a unapproved 건 사람 2026-03-10 12:00:00; * unapproved 건 사람 2026-03-10 12:00:00"; err != nil || got != want {
		t.Errorf("기록 %s, %v\n기대값 %s", got, err, want)
	}

	b.pool.Close() // DB에 닿지 못해도 멈춘 봇은 멈춰 있다
	if !b.StartBlocked(ctx, "a") || b.StartBlocked(ctx, "b") {
		t.Error("읽지 못한 뒤 이전 상태가 바뀜")
	}
}

func TestBlock_OpenFails(t *testing.T) {
	db := testenv.Postgres(t, "../internal/testenv/testdata/migrations")
	if b, err := OpenBlocks(t.Context(), db, slog.New(slog.DiscardHandler)); err == nil {
		b.Close()
		t.Error("차단 목록을 읽지 못했는데 열림")
	}
}

// 진행 중인 실행만 취소하고, 다른 봇과 새 실행, 예약 자체는 건드리지 않는다.
func TestBlockCancel_RunningWorkflows(t *testing.T) {
	c := testenv.Temporal(t)
	b := openBlocks(t, testenv.Postgres(t, "../migrations"))
	w := worker.New(c, queue, worker.Options{})
	w.RegisterWorkflowWithOptions(func(ctx workflow.Context) error { return workflow.Sleep(ctx, time.Hour) },
		workflow.RegisterOptions{Name: WorkflowType})
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Stop)
	start := func(id string) client.WorkflowRun {
		t.Helper()
		run, err := c.ExecuteWorkflow(t.Context(), client.StartWorkflowOptions{ID: id, TaskQueue: queue}, WorkflowType)
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	canceled := func(run client.WorkflowRun) bool {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		err := run.Get(ctx, nil)
		if err == nil {
			t.Fatalf("%s가 스스로 끝남", run.GetID())
		}
		return temporal.IsCanceledError(err)
	}
	schedule, err := c.ScheduleClient().Create(t.Context(), client.ScheduleOptions{
		ID: "a:schedule:daily", Action: &client.ScheduleWorkflowAction{ID: "a:schedule:daily", Workflow: WorkflowType, TaskQueue: queue},
	})
	if err != nil {
		t.Fatal(err)
	}
	trigger := func(want int) client.WorkflowRun {
		t.Helper()
		if err := schedule.Trigger(t.Context(), client.ScheduleTriggerOptions{}); err != nil {
			t.Fatal(err)
		}
		var id string
		waitFor(t, "예약 실행이 시작됨", func() bool {
			d, err := schedule.Describe(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if d.Info.NumActions == want {
				id = d.Info.RecentActions[want-1].StartWorkflowResult.WorkflowID
			}
			return id != ""
		})
		return c.GetWorkflow(t.Context(), id, "")
	}

	event, scheduled, other := start("a:slack:1"), trigger(1), start("a-b:slack:1")
	if n, err := b.Cancel(t.Context(), c, "a", "운영자", "반복 호출"); err != nil || n != 2 {
		t.Fatalf("취소 %d개, %v. 기대값 2", n, err)
	}
	if !canceled(event) || !canceled(scheduled) {
		t.Error("봇의 진행 중인 실행이 취소되지 않음")
	}
	if canceled(other) {
		t.Error("다른 봇의 실행을 취소함")
	}
	if b.StartBlocked(t.Context(), "a") || canceled(start("a:slack:2")) {
		t.Error("취소가 새 실행까지 막음")
	}

	if n, err := b.Cancel(t.Context(), c, AllBots, "운영자", "전체 중지"); err != nil || n != 2 {
		t.Fatalf("취소 %d개, %v. 기대값 2", n, err)
	}
	if !canceled(other) {
		t.Error("모든 봇의 취소가 닿지 않은 실행이 있음")
	}
	if canceled(trigger(2)) { // 네임스페이스에는 예약을 돌리는 Temporal의 워크플로도 있다
		t.Error("취소한 뒤의 예약 실행이 취소됨")
	}

	var got string
	err = b.pool.QueryRow(t.Context(), "SELECT string_agg(concat_ws(' ', bot_id, canceled_by, reason), '; ' ORDER BY id) FROM bot_cancel").Scan(&got)
	if want := "a 운영자 반복 호출; * 운영자 전체 중지"; err != nil || got != want {
		t.Errorf("기록 %q, %v. 기대값 %q", got, err, want)
	}
	running := start("a:slack:3")
	if n, err := b.Cancel(t.Context(), c, "a", "", "이유"); err == nil || n != 0 || canceled(running) {
		t.Errorf("누가 했는지 남기지 못했는데 %d개를 취소함, %v", n, err)
	}
}
