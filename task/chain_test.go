package task

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"
)

func called(t *testing.T, v, parent Task) Task {
	t.Helper()
	got, err := v.CallFrom(parent)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestCallFrom(t *testing.T) {
	const user = "slack:T0EXAMPLE/U0EXAMPLE"
	parent := readTask(t, "slack-mention.task.json")
	r := mentionRun()
	r.Bot.ID = "doc-search"
	child := fromEvent(t, r, readEvent(t, "slack-mention"), 42, "chat")

	got := called(t, child, parent)
	sameDocument(t, marshal(t, got), readFile(t, "testdata/bot-call.task.json"))
	if want := []string{user, "bot:doc-answer", "bot:doc-search"}; !slices.Equal(got.ActChain(), want) {
		t.Errorf("사슬 %q, 기대값 %q", got.ActChain(), want)
	}
	if want := user + ",bot:doc-answer,bot:doc-search"; got.ActorChain() != want {
		t.Errorf("ActorChain %q, 기대값 %q", got.ActorChain(), want)
	}
	if want := user + ",bot:doc-answer"; parent.ActorChain() != want {
		t.Errorf("사람이 부른 실행의 ActorChain %q, 기대값 %q", parent.ActorChain(), want)
	}

	var invalid *InvalidError
	if v, err := got.CallFrom(parent); !errors.As(err, &invalid) || !reflect.DeepEqual(v, Task{}) {
		t.Errorf("두 번 부른 작업 %+v, 오류 %v", v, err)
	}
}

func TestCallFrom_WithoutRequester(t *testing.T) {
	weekly := weeklyTask(t)
	if want := []string{"bot:weekly-report"}; !slices.Equal(weekly.ActChain(), want) {
		t.Errorf("예약 실행의 사슬 %q, 기대값 %q", weekly.ActChain(), want)
	}
	// 부른 봇에 요청자가 없으면 이벤트에 있던 사용자를 쓰지 않는다.
	got := called(t, readTask(t, "slack-mention.task.json"), weekly)
	if got.OnBehalfOf != "" || got.ActorChain() != "bot:weekly-report,bot:doc-answer" {
		t.Errorf("요청자 %q, 사슬 %q", got.OnBehalfOf, got.ActorChain())
	}
	at := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	scheduled, err := FromSchedule(mentionRun(), "weekly_report", at, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := called(t, scheduled, weekly); got.Trigger != TriggerBot || got.EventRef.Source != "schedule" {
		t.Errorf("예약 실행이 부른 봇의 trigger %q, source %q", got.Trigger, got.EventRef.Source)
	}
}

func TestCallFrom_ChainLimit(t *testing.T) {
	parent := readTask(t, "slack-mention.task.json")
	for i := range 7 {
		child := readTask(t, "slack-mention.task.json")
		child.BotID = fmt.Sprintf("bot-%d", i)
		parent = called(t, child, parent)
	}
	if n := len(parent.ActChain()); n != 9 {
		t.Fatalf("사슬 %d개, 기대값 9", n)
	}
	var invalid *InvalidError
	if v, err := readTask(t, "slack-mention.task.json").CallFrom(parent); !errors.As(err, &invalid) || !reflect.DeepEqual(v, Task{}) {
		t.Errorf("사슬이 10개인 작업 %+v, 오류 %v", v, err)
	}
}
