//go:build integration

package main

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"

	"github.com/bot-loop/bot-runtime/inbox"
	"github.com/bot-loop/bot-runtime/internal/testenv"
)

func TestPreview_ReadsAfterCursorAndLeavesIt(t *testing.T) {
	db := testenv.Postgres(t, "../../migrations")
	store, err := inbox.Open(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	put := func(key, repository string) {
		t.Helper()
		if got, err := store.Put(t.Context(), push(key, repository)); err != nil || got != inbox.Stored {
			t.Fatalf("Put = %q, %v", got, err)
		}
	}
	put("handled", "example-org/deploy")
	page, err := store.Read(t.Context(), 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Advance(t.Context(), inbox.ConsumerDispatcher, page.Next); err != nil {
		t.Fatal(err)
	}
	put("waiting", "example-org/deploy")
	put("elsewhere", "example-org/other")

	bots, settings := files(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var stderr lockedBuffer
	code := make(chan int, 1)
	go func() {
		code <- run(ctx, []string{"preview", "-bots", bots, "-settings", settings}, db, &stderr)
	}()
	wait := func(want string) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); !strings.Contains(stderr.String(), want); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("10초 안에 %q가 나오지 않음\n%s", want, stderr.String())
			}
		}
	}
	wait(`"msg":"unrouted","source":"github","type":"push","count":1`)
	put("later", "example-org/deploy") // 이 이벤트가 나왔으면 앞 페이지의 처리가 모두 끝났다
	wait("deploy-verify:github:later")
	cancel()
	if got := <-code; got != 0 {
		t.Errorf("종료 코드 %d", got)
	}
	if out := stderr.String(); !strings.Contains(out, "deploy-verify:github:waiting") || strings.Contains(out, "github:handled") {
		t.Errorf("커서 뒤의 이벤트만 나누지 않음\n%s", out)
	}
	if got, err := store.Cursor(t.Context(), inbox.ConsumerDispatcher); err != nil || got != page.Next {
		t.Errorf("커서 %d, %v. 기대값 %d", got, err, page.Next)
	}
}

func TestOperate(t *testing.T) {
	db := testenv.Postgres(t, "../../migrations")
	bots, _ := files(t)
	execute := func(want int, args ...string) string {
		t.Helper()
		var stderr strings.Builder
		if code := run(t.Context(), args, db, &stderr); code != want {
			t.Fatalf("%v: 종료 코드 %d, 기대값 %d\n%s", args, code, want, stderr.String())
		}
		return stderr.String()
	}
	expect := func(out string, lines ...string) {
		t.Helper()
		for _, want := range lines {
			if !strings.Contains(out, want) {
				t.Errorf("출력에 %q가 없음\n%s", want, out)
			}
		}
	}
	const blocked = `"bot_id":"deploy-verify","scope":"start","by":"operator","reason":"잘못된 보고"`
	expect(execute(1, "block", "-bot", "deploy-verfy", "-scope", "start", "-by", "operator", "-reason", "r", "-bots", bots), "정의가 없는 봇")
	execute(1, "block", "-bot", "deploy-verify", "-scope", "all", "-by", "operator", "-reason", "r", "-bots", bots)
	expect(execute(0, "blocks"), `"blocks":0`)
	expect(execute(0, "block", "-bot", "deploy-verify", "-scope", "start", "-by", "operator", "-reason", "잘못된 보고", "-bots", bots), blocked, `"blocks":1`)
	expect(execute(0, "block", "-bot", "*", "-scope", "unapproved", "-by", "operator", "-reason", "점검", "-bots", bots), blocked, `"bot_id":"*","scope":"unapproved"`)
	expect(execute(1, "unblock", "-bot", "deploy-verify", "-scope", "unapproved", "-by", "operator"), "걸린 차단이 없음")
	expect(execute(0, "unblock", "-bot", "deploy-verify", "-scope", "start", "-by", "operator"), `"bot_id":"*"`, `"blocks":1`)
	expect(execute(0, "unblock", "-bot", "*", "-scope", "unapproved", "-by", "operator"), `"blocks":0`)

	o := testenv.TemporalOptions(t)
	c, err := client.DialContext(t.Context(), o)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	running, err := c.ExecuteWorkflow(t.Context(), client.StartWorkflowOptions{ID: "deploy-verify:github:1", TaskQueue: "none"}, "task.v1")
	if err != nil {
		t.Fatal(err)
	}
	cancel := []string{"cancel", "-bot", "deploy-verify", "-by", "operator", "-reason", "반복 호출"}
	keyring := filepath.Join(t.TempDir(), "keyring.json")
	write(t, keyring, `{"write":"a","keys":{"a":"`+base64.StdEncoding.EncodeToString(make([]byte, 32))+`"}}`)
	t.Setenv("TEMPORAL_ADDRESS", "")
	t.Setenv("TEMPORAL_NAMESPACE", "")
	t.Setenv("TEMPORAL_CODEC_KEYRING_FILE", "")
	expect(execute(1, cancel...), "키 파일")
	t.Setenv("TEMPORAL_CODEC_KEYRING_FILE", keyring)
	expect(execute(1, cancel...), "TEMPORAL_ADDRESS")
	t.Setenv("TEMPORAL_ADDRESS", os.Getenv("ITEST_TEMPORAL_ADDRESS"))
	t.Setenv("TEMPORAL_NAMESPACE", o.Namespace)
	expect(execute(0, cancel...), `"bot_id":"deploy-verify","runs":1`)
	// 워커가 없어 실행이 끝나지는 않으므로 이력에 남은 요청을 본다.
	history := c.GetWorkflowHistory(t.Context(), running.GetID(), running.GetRunID(), false, enums.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	requested := false
	for history.HasNext() {
		e, err := history.Next()
		if err != nil {
			t.Fatal(err)
		}
		requested = requested || e.GetWorkflowExecutionCancelRequestedEventAttributes() != nil
	}
	if !requested {
		t.Error("취소 요청이 실행에 닿지 않음")
	}
}
