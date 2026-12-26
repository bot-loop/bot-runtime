package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func secretPath(t *testing.T, value string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// setConfig는 필요한 설정을 모두 채운다.
func setConfig(t *testing.T) {
	t.Helper()
	t.Setenv("GATEWAY_LISTEN", "")
	t.Setenv("GATEWAY_DATABASE_PASSWORD_FILE", secretPath(t, "p&w' %\n"))
	t.Setenv("GATEWAY_GITHUB_SECRET_FILE", secretPath(t, "hook-secret\n"))
	t.Setenv("GATEWAY_GITHUB_REPOS", " example-org/a, example-org/b ")
	t.Setenv("GATEWAY_JIRA_SECRET_FILE", secretPath(t, "jira-secret\n"))
	t.Setenv("GATEWAY_JIRA_SITE", "example.atlassian.net")
	t.Setenv("GATEWAY_JIRA_PROJECTS", " DEMO, OPS ")
	t.Setenv("GATEWAY_SLACK_APP_TOKEN_FILES", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://127.0.0.1:4318/v1/traces")
	t.Setenv("GATEWAY_SLACK_RECORD_ACTIONS", "")
	t.Setenv("GATEWAY_APPROVAL_URL", "")
	t.Setenv("GATEWAY_APPROVAL_KEY_FILE", "")
	t.Setenv("GATEWAY_APPROVAL_CA_FILE", "")
	t.Setenv("EGRESS_ALLOW", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
}

func TestLoadConfig(t *testing.T) {
	setConfig(t)
	c, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if c.listen != "127.0.0.1:8080" {
		t.Errorf("기본 주소 %q, 기대값은 루프백", c.listen)
	}
	if c.cleanEvery != 6*time.Hour {
		t.Errorf("정리 주기 %s, 기대값 6시간", c.cleanEvery)
	}
	if len(c.hooks) != 2 || string(c.hooks[0].Secret) != "hook-secret" || string(c.hooks[1].Secret) != "jira-secret" {
		t.Errorf("웹훅 설정 %+v", c.hooks)
	}
	t.Setenv("GATEWAY_LISTEN", "0.0.0.0:9000")
	if c, err := loadConfig(); err != nil || c.listen != "0.0.0.0:9000" {
		t.Errorf("주소 %q, 오류 %v", c.listen, err)
	}
}

func TestLoadConfig_Rejects(t *testing.T) {
	for _, c := range []struct{ key, value string }{
		{"GATEWAY_DATABASE_PASSWORD_FILE", ""},
		{"GATEWAY_DATABASE_PASSWORD_FILE", "testdata/none"},
		{"GATEWAY_GITHUB_SECRET_FILE", ""},
		{"GATEWAY_GITHUB_SECRET_FILE", secretPath(t, " \n")},
		{"GATEWAY_GITHUB_REPOS", " , "},
		{"GATEWAY_GITHUB_REPOS", "example-org/*"},
		{"GATEWAY_JIRA_SECRET_FILE", ""},
		{"GATEWAY_JIRA_SECRET_FILE", secretPath(t, " \n")},
		{"GATEWAY_JIRA_SITE", ""},
		{"GATEWAY_JIRA_SITE", "https://example.atlassian.net"},
		{"GATEWAY_JIRA_PROJECTS", " , "},
		{"GATEWAY_JIRA_PROJECTS", "demo"},
		{"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", ""},
	} {
		t.Run(c.key+"="+c.value, func(t *testing.T) {
			setConfig(t)
			t.Setenv(c.key, c.value)
			if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), c.key) {
				t.Errorf("오류 %v, 기대값은 %s가 든 오류", err, c.key)
			}
		})
	}
}
