package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func bots(t *testing.T, runtime string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS("../../examples/bots")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "runtime.yaml"), []byte(runtime), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestRun(t *testing.T) {
	ok := bots(t, "max_total_concurrency: 7\n")
	over := bots(t, "max_total_concurrency: 6\n")
	cases := []struct {
		name           string
		args           []string
		code           int
		stdout, stderr string // 정규식
	}{
		{"lint 통과", []string{"lint", ok}, 0, `^정의 3개 통과\n$`, `^$`},
		{"lint 실패", []string{"lint", over}, 1, `^$`, `runtime\.yaml: /max_total_concurrency: .*합 7이 상한 6`},
		{"lint 읽기 실패", []string{"lint", filepath.Join(ok, "none")}, 1, `^$`, `none`},
		{"version", []string{"version", filepath.Join(ok, "doc-answer")}, 0, `^[0-9a-f]{16}\n$`, `^$`},
		{"version 실패", []string{"version", ok}, 1, `^$`, `bot\.yaml 없음`},
		{"locate 실패", []string{"locate", filepath.Join(ok, "doc-answer"), "0000000000000000"}, 1, `^$`, `git log`},
		{"locate에 버전 없음", []string{"locate", ok}, 2, `^$`, `사용법`},
		{"인자 없음", nil, 2, `^$`, `사용법`},
		{"모르는 명령", []string{"check", ok}, 2, `^$`, `사용법`},
		{"디렉터리 없음", []string{"lint"}, 2, `^$`, `사용법`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var stdout, stderr strings.Builder
			if code := run(c.args, &stdout, &stderr); code != c.code {
				t.Errorf("code %d, want %d", code, c.code)
			}
			if !regexp.MustCompile(c.stdout).MatchString(stdout.String()) {
				t.Errorf("stdout %q", stdout.String())
			}
			if !regexp.MustCompile(c.stderr).MatchString(stderr.String()) {
				t.Errorf("stderr %q", stderr.String())
			}
		})
	}
}
