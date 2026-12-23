package agent

import (
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func TestProcesses(t *testing.T) {
	all, err := processes()
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(all, func(p process) bool { return p.pid == os.Getpid() })
	if i < 0 {
		t.Fatal("자기 프로세스가 없음")
	}
	got := all[i]
	if got.ppid != os.Getppid() || got.pgid != syscall.Getpgrp() || got.rss < 1<<20 || got.rss > 4<<30 {
		t.Errorf("%+v", got)
	}
}

func TestTargets(t *testing.T) {
	all := []process{
		{pid: 1, ppid: 0, pgid: 1}, {pid: 50, ppid: 1, pgid: 50}, // init과 워커
		{pid: 100, ppid: 50, pgid: 100},  // 런처
		{pid: 104, ppid: 103, pgid: 50},  // 워커의 그룹으로 옮겨 간 명령
		{pid: 103, ppid: 102, pgid: 101}, // 명령의 그룹
		{pid: 102, ppid: 101, pgid: 101}, {pid: 101, ppid: 100, pgid: 101},
		{pid: 60, ppid: 50, pgid: 60}, // 다른 실행
	}
	got := targets(descendants(all, 100))
	slices.Sort(got)
	if want := []int{-101, -100, 104}; !slices.Equal(got, want) {
		t.Errorf("%v, 기대값 %v", got, want)
	}
	if got := descendants(all, 999); len(got) != 0 {
		t.Errorf("없는 프로세스의 자손 %v", got)
	}
}

func TestCapped(t *testing.T) {
	c := capped{max: 5}
	for _, s := range []string{"abc", "de"} {
		if n, err := c.Write([]byte(s)); n != len(s) || err != nil {
			t.Fatal(n, err)
		}
	}
	if string(c.data) != "abcde" || c.over {
		t.Errorf("상한과 같은 길이: %q, 넘음 %v", c.data, c.over)
	}
	if n, err := c.Write([]byte("fgh")); n != 3 || err != nil || string(c.data) != "abcde" || !c.over {
		t.Errorf("상한 초과: %d, %v, %q, 넘음 %v", n, err, c.data, c.over)
	}
}

func TestRefusal(t *testing.T) {
	const run = "bot-guard: run: {\"v\":1}\n"
	for name, c := range map[string]struct {
		exit         int
		stderr, want string
	}{
		"거부":            {125, "bot-guard: warning: x\nbot-guard: refused: root_user: 루트\n", "root_user"},
		"명령이 125로 끝남":   {125, run + "bot-guard: refused: fake: x\n", ""},
		"다른 종료 코드":      {1, "bot-guard: refused: root_user: 루트\n", ""},
		"마지막 줄이 거부가 아님": {125, "bot-guard: refused: a: b\n다른 줄\n", ""},
	} {
		if got := refusal(result{exit: c.exit, stderr: []byte(c.stderr)}); got != c.want {
			t.Errorf("%s: %q, 기대값 %q", name, got, c.want)
		}
	}
	if got := launcherRecord([]byte(run + strings.Replace(run, "1", "2", 1))); got != `{"v":1}` {
		t.Errorf("첫 기록이 아님: %q", got)
	}
}
