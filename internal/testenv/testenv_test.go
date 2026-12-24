package testenv

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

// recorder는 테스트를 끝내는 호출을 실제 테스트에 넘기지 않고 적어 둔다.
type recorder struct {
	testing.TB
	outcome, text string
}

func (r *recorder) stop(outcome, text string) {
	r.outcome, r.text = outcome, text
	runtime.Goexit()
}
func (r *recorder) Fatal(args ...any)            { r.stop("실패", fmt.Sprint(args...)) }
func (r *recorder) Fatalf(f string, args ...any) { r.stop("실패", fmt.Sprintf(f, args...)) }
func (r *recorder) Skip(args ...any)             { r.stop("건너뜀", fmt.Sprint(args...)) }
func (r *recorder) Skipf(f string, args ...any)  { r.stop("건너뜀", fmt.Sprintf(f, args...)) }
func (r *recorder) SkipNow()                     { r.stop("건너뜀", "") }

// attempt는 open이 테스트를 어떻게 끝내는지 돌려준다.
func attempt(t *testing.T, open func(testing.TB)) (outcome, text string) {
	r := &recorder{TB: t, outcome: "통과"}
	done := make(chan struct{})
	go func() {
		defer close(done)
		open(r)
	}()
	<-done
	return r.outcome, r.text
}

func TestMissingServerFails(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	postgres := func(t testing.TB) { Postgres(t, "testdata/migrations") }
	temporal := func(t testing.TB) { Temporal(t) }
	bucket := func(t testing.TB) { S3(t) }
	for name, c := range map[string]struct {
		open               func(testing.TB)
		url, address, want string
	}{
		"Postgres 주소 없음":  {postgres, "", closed, "ITEST_POSTGRES_URL"},
		"Postgres 연결 안 됨": {postgres, "postgres://runtime@" + closed + "/postgres?sslmode=disable", closed, closed},
		"Temporal 주소 없음":  {temporal, "postgres://runtime@" + closed, "", "ITEST_TEMPORAL_ADDRESS"},
		"Temporal 연결 안 됨": {temporal, "postgres://runtime@" + closed, closed, closed},
		"S3 연결 안 됨":       {bucket, "postgres://runtime@" + closed, closed, closed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("ITEST_POSTGRES_URL", c.url)
			t.Setenv("ITEST_TEMPORAL_ADDRESS", c.address)
			t.Setenv("ITEST_MIGRATE", "migrate")
			t.Setenv("ITEST_S3_ENDPOINT", "http://"+closed)
			t.Setenv("ITEST_S3_ACCESS_KEY", "itest")
			t.Setenv("ITEST_S3_SECRET_KEY", "itest")
			if outcome, text := attempt(t, c.open); outcome != "실패" || !strings.Contains(text, c.want) {
				t.Errorf("%s: %q, 기대값은 실패와 %q", outcome, text, c.want)
			}
		})
	}
}

// 가짜 docker와 go로 run.sh의 종료 코드를 확인한다.
func TestRunScript(t *testing.T) {
	const docker = `echo "$*" >>"$CALLS"; case $1 in port) echo 127.0.0.1:1 ;; esac`
	for name, c := range map[string]struct {
		docker, test string
		ok, tested   bool
	}{
		"통과":              {docker, `echo "--- PASS: TestA (0.00s)"`, true, true},
		"실패":              {docker, `echo "--- FAIL: TestA (0.00s)"; exit 1`, false, true},
		"건너뜀":             {docker, `echo "--- SKIP: TestA (0.00s)"`, false, true},
		"하위 테스트 건너뜀":      {docker, `echo "    --- SKIP: TestA/b (0.00s)"`, false, true},
		"컨테이너 시작 실패":      {docker + `; [ "$1" != run ]`, "true", false, false},
		"Temporal 시작 실패":  {docker + `; case "$*" in *start-dev*) exit 1 ;; esac`, "true", false, false},
		"SeaweedFS 시작 실패": {docker + `; case "$*" in *s3.port*) exit 1 ;; esac`, "true", false, false},
	} {
		t.Run(name, func(t *testing.T) {
			bin := t.TempDir()
			calls := filepath.Join(bin, "calls")
			for file, body := range map[string]string{
				"docker": c.docker,
				"go":     `echo "go $1" >>"$CALLS"; [ "$1" != test ] || { ` + c.test + `; }`,
			} {
				if err := os.WriteFile(filepath.Join(bin, file), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.CommandContext(t.Context(), "./run.sh")
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "CALLS="+calls)
			out, err := cmd.CombinedOutput()
			if (err == nil) != c.ok {
				t.Errorf("종료 %v, 성공이어야 함 %v\n%s", err, c.ok, out)
			}
			log, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(string(log), "go test\n"); got != c.tested {
				t.Errorf("테스트 실행 %v, 기대값 %v", got, c.tested)
			}
			if !strings.Contains(string(log), "rm -f -v bot-runtime-itest-postgres-") {
				t.Errorf("컨테이너를 지우지 않음\n%s", log)
			}
		})
	}
}

// remind는 d만큼 기다린 뒤 활동을 실행한다.
func remind(ctx workflow.Context, d time.Duration) (string, error) {
	if err := workflow.Sleep(ctx, d); err != nil {
		return "", err
	}
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute})
	var text string
	err := workflow.ExecuteActivity(ctx, remindText).Get(ctx, &text)
	return text, err
}

func remindText() (string, error) { return "알림", nil }

func TestWorkflowSkipsTime(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterActivity(remindText)
	start := env.Now()
	env.ExecuteWorkflow(remind, 24*time.Hour)
	var text string
	if err := env.GetWorkflowResult(&text); err != nil {
		t.Fatal(err)
	}
	if passed := env.Now().Sub(start); text != "알림" || passed < 24*time.Hour {
		t.Errorf("결과 %q, 지난 시간 %s", text, passed)
	}
}
