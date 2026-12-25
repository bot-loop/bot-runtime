package main

import (
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bot-loop/bot-runtime/codec"
	"github.com/bot-loop/bot-runtime/netout"
)

func getenv(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

func file(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "value")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// settings는 외부 접속 없이 확인할 수 있는 설정이다.
func settings(t *testing.T) map[string]string {
	t.Helper()
	t.Setenv(netout.AllowEnv, "slack.com,api.github.com")
	return map[string]string{
		botsDir:      "../../bots",
		settingsFile: file(t, `{}`),
		approvalKeys: file(t, `{"test-key":"11qYAYKxCrfVS_7TyWQHOg7hcvPapiMlrwIaaPcHURo"}`),
		slackTokens:  "chat=" + file(t, "xoxb-chat\n") + ", notify=" + file(t, "xoxb-notify"),
		githubToken:  file(t, "github-token\n"),
	}
}

func TestRun_MissingSettings(t *testing.T) {
	err := run(t.Context(), getenv(nil), slog.New(slog.DiscardHandler), nil)
	for _, name := range []string{temporalAddress, temporalNamespace, codec.KeyringFileEnv, botsDir, settingsFile,
		databasePassword, slackTokens, githubToken, approvalKeys} {
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: 오류 %v", name, err)
		}
	}
}

func TestOffline(t *testing.T) {
	good := settings(t)
	p, err := offline(good)
	if err != nil {
		t.Fatal(err)
	}
	if p.Slack["chat"] == nil || p.Slack["notify"] == nil || len(p.Slack) != 2 || p.GitHub == nil || p.Verifier == nil {
		t.Errorf("%+v", p)
	}
	for name, change := range map[string]map[string]string{
		"앱 수준 토큰":   {slackTokens: "chat=" + file(t, "xapp-1")},
		"모르는 앱":     {slackTokens: "other=" + file(t, "xoxb-1")},
		"앱 이름 없음":   {slackTokens: file(t, "xoxb-1")},
		"같은 앱 두 번":  {slackTokens: good[slackTokens] + ",chat=" + file(t, "xoxb-1")},
		"빈 토큰":      {githubToken: file(t, " \n")},
		"없는 토큰 파일":  {githubToken: "/nonexistent"},
		"승인 키 없음":   {approvalKeys: file(t, `{}`)},
		"승인 키 형식":   {approvalKeys: file(t, `{"test-key":"짧음"}`)},
		"없는 정의":     {botsDir: "/nonexistent"},
		"설정의 모르는 키": {settingsFile: file(t, `{"unknown":1}`)},
	} {
		env := maps.Clone(good)
		maps.Copy(env, change)
		if _, err := offline(env); err == nil {
			t.Errorf("%s: 통과함", name)
		}
	}
	t.Setenv(netout.AllowEnv, "slack.com")
	if _, err := offline(good); err == nil {
		t.Error("허용 목록에 GitHub이 없는데 통과함")
	}
}

func TestTokenFile_ReadsAgain(t *testing.T) {
	path := file(t, "xoxb-1")
	token, err := tokenFile(path, "xoxb-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("xoxb-2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := token(); got != "xoxb-2" || err != nil {
		t.Errorf("%q %v", got, err)
	}
}
