//go:build integration

package main

import (
	"os"
	"strings"
	"testing"

	"github.com/bot-loop/bot-runtime/gateway"
)

func TestRun_JiraDelivery(t *testing.T) {
	address, conn := start(t, run)
	data, err := os.ReadFile("../../event/testdata/jira-created.body.json")
	if err != nil {
		t.Fatal(err)
	}
	body := string(data)
	later := strings.Replace(body, "1798000000000", "1798000000001", 1)
	for _, c := range []struct {
		name, id, retry, body, secret string
		status                        int
		reply                         string
		rows                          int
	}{
		{"서명 틀림", "id-1", "", body, "hook-secret", 401, "서명이 맞지 않음", 0},
		{"허용 밖 프로젝트", "id-1", "", strings.ReplaceAll(body, "DEMO", "OTHER"), "jira-secret", 200, "ignored: 프로젝트가 허용 목록에 없음", 0},
		{"처음 받음", "id-1", "", body, "jira-secret", 200, "stored", 1},
		{"재시도", "id-1", "1", body, "jira-secret", 200, "duplicate", 1},
		{"식별 헤더 없음", "", "", later, "jira-secret", 200, "stored", 2},
		{"식별 헤더 없이 다시 받음", "", "", later, "jira-secret", 200, "duplicate", 2},
	} {
		header := map[string]string{"X-Hub-Signature": gateway.Sign([]byte(c.secret), []byte(c.body))}
		if c.id != "" {
			header["X-Atlassian-Webhook-Identifier"] = c.id
		}
		if c.retry != "" {
			header["X-Atlassian-Webhook-Retry"] = c.retry
		}
		status, reply := post(t, address+"/webhooks/jira", c.body, header)
		if status != c.status || reply != c.reply {
			t.Errorf("%s: 응답 %d %q, 기대값 %d %q", c.name, status, reply, c.status, c.reply)
		}
		rows(t, conn, c.rows)
	}
	var tenant, typ string
	err = conn.QueryRow(t.Context(), "SELECT tenant, type FROM inbox WHERE source = 'jira' AND dedupe_key = 'id-1'").Scan(&tenant, &typ)
	if err != nil || tenant != "example.atlassian.net" || typ != "jira:issue_created" {
		t.Errorf("tenant %q, type %q, 오류 %v", tenant, typ, err)
	}
}
