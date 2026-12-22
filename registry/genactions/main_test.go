package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

const (
	commit = "0123456789abcdef0123456789abcdef01234567"
	askDef = "api_version: action_type.v1\nid: ask\nproposers: {bots: [b-bot, a-bot], roles: [member]}\n"
	// 봇이 제안할 수 없는 정의
	closeDef = "api_version: action_type.v1\nid: close\nproposers: {roles: [member]}\n"
)

// 버전은 shasum -a 256으로 구한 값의 앞 16자다.
const want = `{
  "ontology_commit": "0123456789abcdef0123456789abcdef01234567",
  "actions": [
    {
      "id": "ask",
      "version": "08a73d2e20364362",
      "proposer_bots": [
        "b-bot",
        "a-bot"
      ]
    },
    {
      "id": "close",
      "version": "7965fdbc607d13d0",
      "proposer_bots": []
    }
  ]
}
`

func TestRun(t *testing.T) {
	dir := t.TempDir()
	for name, data := range map[string]string{"close.yaml": closeDef, "ask.yaml": askDef} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name           string
		args           []string
		code           int
		stdout, stderr string
	}{
		{"생성", []string{commit, dir}, 0, want, ""},
		{"브랜치 이름", []string{"main", dir}, 1, "", "40자 SHA가 아님"},
		{"없는 디렉터리", []string{commit, filepath.Join(dir, "none")}, 1, "", "none"},
		{"인자 부족", []string{commit}, 2, "", "사용법"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var stdout, stderr strings.Builder
			if code := run(c.args, &stdout, &stderr); code != c.code {
				t.Errorf("code %d, want %d", code, c.code)
			}
			if stdout.String() != c.stdout {
				t.Errorf("stdout %s", stdout.String())
			}
			if !strings.Contains(stderr.String(), c.stderr) || (c.stderr == "") != (stderr.String() == "") {
				t.Errorf("stderr %q, want %q", stderr.String(), c.stderr)
			}
		})
	}
}

func TestGenerateRejects(t *testing.T) {
	for _, c := range []struct {
		name string
		dir  fstest.MapFS
		want string
	}{
		{"정의 없음", fstest.MapFS{}, "정의가 없음"},
		{"다른 형식 버전", fstest.MapFS{"ask.yaml": {Data: []byte(strings.Replace(askDef, "v1", "v2", 1))}}, "action_type.v2"},
		{"파일 이름과 다른 id", fstest.MapFS{"other.yaml": {Data: []byte(askDef)}}, "파일 이름과 다름"},
		{"깨진 YAML", fstest.MapFS{"ask.yaml": {Data: []byte("id: [")}}, "ask.yaml"},
		{"하위 폴더", fstest.MapFS{"sub/ask.yaml": {Data: []byte(askDef)}}, "sub"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := generate(commit, c.dir); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("got %v, want %q", err, c.want)
			}
		})
	}
}
