package agent

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	// sampleInterval은 메모리 확인과 heartbeat의 간격이다.
	sampleInterval = 500 * time.Millisecond
	maxStdout      = 64 << 20 // Codex는 도구 출력까지 모두 이벤트로 쓴다
	maxStderr      = 64 << 10
)

var (
	errStart  = errors.New("프로세스를 띄우지 못함")
	errMemory = errors.New("메모리 상한을 넘김")
)

// launch는 런처 실행 하나다.
type launch struct {
	path  string
	args  []string
	env   []string // 비우면 워커의 환경이 모두 넘어가므로 비우지 않는다
	dir   string
	stdin string
	limit int64         // 프로세스 전체의 RSS 합 상한
	grace time.Duration // SIGTERM 뒤 SIGKILL까지
}

type result struct {
	stdout, stderr []byte
	exit           int   // 신호로 끝나면 128+n
	maxRSS         int64 // sampleInterval마다 잰 RSS 합의 최댓값
	elapsed        time.Duration
}

// capped는 앞에서부터 max바이트만 남긴다. 넘은 뒤에도 받아서 버려야 쓰는 쪽이 멈추지 않는다.
type capped struct {
	max  int
	data []byte
	over bool
}

func (c *capped) Write(p []byte) (int, error) {
	keep := min(len(p), c.max-len(c.data))
	c.data = append(c.data, p[:keep]...)
	c.over = c.over || keep < len(p)
	return len(p), nil
}

// run은 런처를 새 프로세스 그룹으로 띄우고 끝날 때까지 지켜본다. ctx가 끝나면 그 이유를,
// 메모리 상한을 넘으면 errMemory를 돌려준다. 돌아올 때는 런처가 띄운 프로세스도 끝나 있다.
func (l launch) run(ctx context.Context, beat func()) (result, error) {
	stdout, stderr := capped{max: maxStdout}, capped{max: maxStderr}
	cmd := exec.Command(l.path, l.args...)
	cmd.Env, cmd.Dir, cmd.Stdin = l.env, l.dir, strings.NewReader(l.stdin)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = l.grace // 런처보다 오래 남은 프로세스가 파이프를 쥐고 있어도 돌아온다
	started := time.Now()
	if err := cmd.Start(); err != nil {
		return result{}, fmt.Errorf("%w: %w", errStart, err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	pid := cmd.Process.Pid
	alive := []int{-pid} // 마지막으로 본 프로세스들의 kill 대상
	var res result
	var cause error
	var kill <-chan time.Time
	stopped := ctx.Done()
	stop := func(why error) {
		cause, stopped = why, nil
		sendSignal([]int{-pid}, syscall.SIGTERM)
		kill = time.After(l.grace)
	}
	sample := func() {
		procs, err := processes()
		if err != nil { // 잴 수 없으면 상한도 지킬 수 없다
			if cause == nil {
				stop(fmt.Errorf("프로세스 목록: %w", err))
			}
			return
		}
		tree := descendants(procs, pid)
		if len(tree) == 0 {
			return
		}
		alive = targets(tree)
		var rss int64
		for _, p := range tree {
			rss += p.rss
		}
		res.maxRSS = max(res.maxRSS, rss)
		if rss > l.limit && cause == nil {
			// 정리하는 동안 더 늘지 않게 명령부터 끝낸다. 런처는 남아 실행 디렉터리를 지운다
			sendSignal(slices.DeleteFunc(slices.Clone(alive), func(t int) bool { return t == -pid }), syscall.SIGKILL)
			stop(errMemory)
		}
	}

	ticker := time.NewTicker(sampleInterval)
	defer ticker.Stop()
	sample()
	var err error
	for running := true; running; {
		select {
		case err = <-done:
			running = false
		case <-stopped:
			stop(context.Cause(ctx))
		case <-kill:
			sample()
			sendSignal(alive, syscall.SIGKILL)
		case <-ticker.C:
			sample()
			beat()
		}
	}
	// 런처가 먼저 죽으면 명령이 남는다. 마지막으로 본 것까지 끝낸다
	sendSignal(alive, syscall.SIGKILL)

	res.stdout, res.stderr, res.elapsed = stdout.data, stderr.data, time.Since(started)
	status := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if res.exit = status.ExitStatus(); status.Signaled() {
		res.exit = 128 + int(status.Signal())
	}
	var exited *exec.ExitError
	switch {
	case cause != nil:
		return res, cause
	case err != nil && !errors.As(err, &exited):
		return res, fmt.Errorf("런처 입출력: %w", err)
	case stdout.over:
		return res, fmt.Errorf("표준 출력이 %d바이트를 넘음", maxStdout)
	}
	return res, nil
}

// sendSignal의 실패는 이미 끝난 대상뿐이다. 모두 이 워커가 띄운 같은 사용자의 프로세스다.
func sendSignal(targets []int, sig syscall.Signal) {
	for _, t := range targets {
		_ = syscall.Kill(t, sig)
	}
}

// targets는 tree를 모두 끝낼 kill 인자다. 그룹을 만든 프로세스가 tree에 있을 때만 그룹 전체로 보낸다.
// 명령이 워커의 그룹으로 옮겨 갔으면 그 그룹으로 보내는 신호가 워커까지 끝낸다.
func targets(tree []process) []int {
	var out []int
	for _, p := range tree {
		t := p.pid
		if slices.ContainsFunc(tree, func(leader process) bool { return leader.pid == p.pgid }) {
			t = -p.pgid
		}
		if !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	return out
}

// process는 프로세스 하나의 부모, 프로세스 그룹, RSS(바이트)다.
type process struct {
	pid, ppid, pgid int
	rss             int64
}

// descendants는 root와 그 아래 프로세스다. root가 없으면 비어 있다.
func descendants(all []process, root int) []process {
	children := map[int][]process{}
	var tree []process
	for _, p := range all {
		if p.pid == root {
			tree = append(tree, p)
		} else {
			children[p.ppid] = append(children[p.ppid], p)
		}
	}
	for i := 0; i < len(tree); i++ {
		tree = append(tree, children[tree[i].pid]...)
	}
	return tree
}
