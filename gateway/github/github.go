// Package github는 GitHub 웹훅을 event.v1의 재료로 바꾼다.
package github

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/bot-loop/bot-runtime/event"
	"github.com/bot-loop/bot-runtime/gateway"
	"github.com/bot-loop/bot-runtime/inbox"
)

// 저장하지 않은 delivery의 응답. GitHub의 전송 기록에 남는다.
const (
	replyPong    = "pong"
	replyIgnored = "ignored: 저장소가 허용 목록에 없음"
)

var fullName = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`)

// Webhook은 repos("소유자/저장소")에서 온 delivery만 저장하는 수신 규칙이다.
func Webhook(secret []byte, repos []string) (gateway.Webhook, error) {
	if len(repos) == 0 {
		return gateway.Webhook{}, errors.New("github: 저장소 허용 목록이 비어 있음")
	}
	allowed := allowlist{}
	for _, repo := range repos {
		if !fullName.MatchString(repo) {
			return gateway.Webhook{}, fmt.Errorf("github: 허용 목록의 %q가 소유자/저장소 형식이 아님", repo)
		}
		allowed[strings.ToLower(repo)] = true
	}
	return gateway.Webhook{
		Source:          event.SourceGitHub,
		SignatureHeader: "X-Hub-Signature-256",
		Secret:          secret,
		Receive:         allowed.receive,
	}, nil
}

// allowlist의 키는 소문자다. GitHub은 저장소 이름의 대소문자를 가리지 않는다.
type allowlist map[string]bool

type account struct {
	Login string `json:"login"`
}

func (a allowlist) receive(h http.Header, body []byte) (event.Received, string, error) {
	name := h.Get("X-GitHub-Event")
	switch name {
	case "":
		return event.Received{}, "", errors.New("X-GitHub-Event 헤더가 없음")
	case "ping":
		return event.Received{}, replyPong, nil
	}
	var payload struct {
		Action     string `json:"action"`
		Repository struct {
			FullName string  `json:"full_name"`
			Owner    account `json:"owner"`
		} `json:"repository"`
		Organization account `json:"organization"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return event.Received{}, "", errors.New("본문을 JSON으로 읽지 못함. 웹훅의 Content type은 application/json이어야 함")
	}
	if !a[strings.ToLower(payload.Repository.FullName)] {
		return event.Received{}, replyIgnored, nil
	}
	tenant := payload.Organization.Login
	if tenant == "" {
		tenant = payload.Repository.Owner.Login
	}
	return event.Received{
		Source:    event.SourceGitHub,
		DedupeKey: inbox.GitHubKey(h, body),
		Tenant:    tenant,
		Type:      event.GitHubType(name, payload.Action),
		Body:      body,
	}, "", nil
}
