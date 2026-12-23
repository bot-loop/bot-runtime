package agent

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// 테스트 바이너리가 가짜 bot-guard와 가짜 CLI도 된다. 활동은 이 바이너리를 런처로 실행한다.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "run":
			os.Exit(fakeLauncher(os.Args[2:]))
		case "fake-cli":
			os.Exit(fakeCLI(os.Args[2], os.Args[3], os.Args[4:]))
		case "fake-sleep":
			ignoreTERM()
			time.Sleep(time.Minute)
			os.Exit(0)
		}
	}
	os.Exit(m.Run())
}

// scenario는 정책 파일에 적는 가짜의 동작이다. 런처가 정책 경로를 받으므로 환경 변수를 쓰지 않고 넘길 수 있다.
type scenario struct {
	Launcher string // 빈 문자열이면 bot-guard처럼, refuse면 거부, stuck이면 SIGTERM 무시, die면 명령을 두고 죽음
	CLI      string // fakeCLI의 mode
	Out      string // 결과를 적을 디렉터리
}

// seen은 가짜 CLI가 받은 것이다.
type seen struct {
	Args  []string
	Env   []string
	Stdin string
	Dir   string
}

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func ignoreTERM() { signal.Ignore(syscall.SIGTERM) }

func writePID(dir, name string, pid int) {
	check(os.WriteFile(filepath.Join(dir, name+".tmp"), []byte(strconv.Itoa(pid)), 0o600))
	check(os.Rename(filepath.Join(dir, name+".tmp"), filepath.Join(dir, name+".pid")))
}

// sleeper는 SIGTERM을 무시하고 잠드는 자식을 띄운다. 부른 쪽의 프로세스 그룹에 남는다.
func sleeper(dir, name string) {
	cmd := exec.Command(os.Args[0], "fake-sleep")
	check(cmd.Start())
	writePID(dir, name, cmd.Process.Pid)
}

// fakeLauncher는 bot-guard run의 계약 가운데 활동이 기대는 것만 흉내 낸다. 인자 순서, 실행 기록,
// 거부의 종료 코드, 명령의 새 프로세스 그룹, SIGTERM 전달과 정리.
func fakeLauncher(args []string) int {
	if len(args) < 4 || args[0] != "--policy" || args[2] != "--" {
		panic(fmt.Sprint("런처 인자: ", args))
	}
	data, err := os.ReadFile(args[1])
	check(err)
	var s scenario
	check(json.Unmarshal(data, &s))
	if s.Launcher == "refuse" {
		_, _ = fmt.Fprintln(os.Stderr, "bot-guard: warning: 경고\nbot-guard: refused: backend_probe: 샌드박스가 뜨지 않음")
		return 125
	}
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	if s.Launcher == "stuck" {
		ignoreTERM()
		sleeper(s.Out, "helper")
	}
	_, _ = fmt.Fprintln(os.Stderr, `bot-guard: run: {"v":1,"env":["PATH"],"domains":[]}`)
	cmd := exec.Command(os.Args[0], append([]string{"fake-cli", s.CLI, s.Out}, args[3:]...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	check(cmd.Start())
	if s.Launcher == "die" {
		time.Sleep(3 * sampleInterval) // 활동이 명령의 그룹을 한 번은 보게 한다
		check(syscall.Kill(os.Getpid(), syscall.SIGKILL))
	}
	go func() {
		<-term
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		check(os.WriteFile(filepath.Join(s.Out, "cleaned"), nil, 0o600))
	}()
	_ = cmd.Wait()
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	if status := cmd.ProcessState.Sys().(syscall.WaitStatus); status.Signaled() {
		time.Sleep(50 * time.Millisecond) // cleaned를 쓸 시간
		return 128 + int(status.Signal())
	}
	return cmd.ProcessState.ExitCode()
}

func fakeCLI(mode, out string, args []string) int {
	stdin, err := io.ReadAll(os.Stdin)
	check(err)
	dir, err := os.Getwd()
	check(err)
	data, err := json.Marshal(seen{args, os.Environ(), string(stdin), dir})
	check(err)
	check(os.WriteFile(filepath.Join(out, "seen.json"), data, 0o600))
	switch mode {
	case "ok", "slow":
		if mode == "slow" {
			time.Sleep(3 * sampleInterval)
		}
		if args[0] == "codex" {
			fmt.Println(`{"type":"item.completed","item":{"type":"agent_message","text":"답"}}` + "\n" + `{"type":"turn.completed"}`)
		} else {
			fmt.Println(`{"type":"result","subtype":"success","is_error":false,"result":"답"}`)
		}
		return 0
	case "hang":
		ignoreTERM()
		sleeper(out, "child")
		writePID(out, "cli", os.Getpid())
		time.Sleep(time.Minute)
	case "exit3":
		_, _ = fmt.Fprintln(os.Stderr, "비밀 자료")
		return 3
	case "exit125":
		_, _ = fmt.Fprintln(os.Stderr, "bot-guard: refused: fake: CLI가 쓴 줄")
		return 125
	case "not-logged-in": // Claude Code 2.1.357에서 확인한 모양
		fmt.Println(`{"type":"result","subtype":"success","is_error":true,"result":"Not logged in"}`)
		return 0
	case "long":
		data, err := json.Marshal(map[string]any{"type": "result", "is_error": false, "result": string(make([]rune, 40001))})
		check(err)
		fmt.Println(string(data))
		return 0
	case "memory":
		ignoreTERM()
		sleeper(out, "child")
		block := make([]byte, 512<<20)
		// 계속 고쳐 쓴다. 놀고 있는 페이지는 macOS가 압축해 RSS에서 빠진다
		for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); {
			for i := 0; i < len(block); i += 4096 {
				block[i]++
			}
		}
	}
	return 99
}
