package inbox

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
)

// SlackKey는 Slack 이벤트의 중복 키다. app은 api_app_id다. 같은 이벤트를 앱 둘이 받으면 서로 다른 이벤트로 본다.
func SlackKey(app, eventID string, body []byte) string {
	if eventID == "" {
		return bodyKey(body)
	}
	return app + ":" + eventID
}

// GitHubKey는 GitHub 웹훅의 중복 키다. 재전송은 같은 X-GitHub-Delivery로 온다.
func GitHubKey(h http.Header, body []byte) string { return headerKey(h, "X-GitHub-Delivery", body) }

// JiraKey는 Jira 웹훅의 중복 키다. 재시도는 같은 X-Atlassian-Webhook-Identifier로 온다.
func JiraKey(h http.Header, body []byte) string {
	return headerKey(h, "X-Atlassian-Webhook-Identifier", body)
}

func headerKey(h http.Header, name string, body []byte) string {
	if id := h.Get(name); id != "" {
		return id
	}
	return bodyKey(body)
}

func bodyKey(body []byte) string {
	sum := sha256.Sum256(body)
	return "sha256:" + hex.EncodeToString(sum[:])
}
