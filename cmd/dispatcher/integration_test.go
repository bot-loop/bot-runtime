//go:build integration

package main

import (
	"context"
	"strings"
	"testing"
	"time"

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
