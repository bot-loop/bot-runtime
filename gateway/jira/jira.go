// Package jira는 Jira 웹훅을 event.v1의 재료로 바꾼다.
package jira

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"

	"github.com/bot-loop/bot-runtime/event"
	"github.com/bot-loop/bot-runtime/gateway"
	"github.com/bot-loop/bot-runtime/inbox"
)

const replyIgnored = "ignored: 프로젝트가 허용 목록에 없음"

var (
	siteHost   = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,251}[a-z0-9]$`)
	projectKey = regexp.MustCompile(`^[A-Z][A-Z0-9_]+$`)
)

// Webhook은 site(예: example.atlassian.net)의 projects에서 온 웹훅만 저장하는 수신 규칙이다.
func Webhook(secret []byte, site string, projects []string) (gateway.Webhook, error) {
	if !siteHost.MatchString(site) {
		return gateway.Webhook{}, fmt.Errorf("jira: 사이트 %q가 소문자 호스트 이름이 아님", site)
	}
	if len(projects) == 0 {
		return gateway.Webhook{}, errors.New("jira: 프로젝트 허용 목록이 비어 있음")
	}
	allowed := map[string]bool{}
	for _, key := range projects {
		if !projectKey.MatchString(key) {
			return gateway.Webhook{}, fmt.Errorf("jira: 허용 목록의 %q가 프로젝트 키 형식이 아님", key)
		}
		allowed[key] = true
	}
	return gateway.Webhook{
		Source:          event.SourceJira,
		SignatureHeader: "X-Hub-Signature",
		Secret:          secret,
		// Jira는 200만 성공으로 보고, 4xx 중에서는 408, 409, 425, 429만 다시 보낸다.
		AcceptedStatus:   http.StatusOK,
		IncompleteStatus: http.StatusRequestTimeout,
		RetryHeader:      "X-Atlassian-Webhook-Retry",
		Receive:          source{site, allowed}.receive,
	}, nil
}

type source struct {
	site     string
	projects map[string]bool
}

func (s source) receive(h http.Header, body []byte) (event.Received, string, error) {
	var payload struct {
		WebhookEvent string `json:"webhookEvent"`
		Issue        struct {
			Fields struct {
				Project struct {
					Key string `json:"key"`
				} `json:"project"`
			} `json:"fields"`
		} `json:"issue"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return event.Received{}, "", errors.New("본문을 JSON으로 읽지 못함. 웹훅의 Exclude body를 꺼야 함")
	}
	if payload.WebhookEvent == "" {
		return event.Received{}, "", errors.New("본문에 webhookEvent가 없음")
	}
	if !s.projects[payload.Issue.Fields.Project.Key] {
		return event.Received{}, replyIgnored, nil
	}
	return event.Received{
		Source:    event.SourceJira,
		DedupeKey: inbox.JiraKey(h, body),
		Tenant:    s.site,
		Type:      payload.WebhookEvent,
		Body:      body,
	}, "", nil
}
