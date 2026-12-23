package inbox

import (
	"net/http"
	"testing"
)

func TestKey(t *testing.T) {
	body := []byte(`{"n":1}`)
	const sum = "sha256:2bfd14f43d17fc7cea24e0917a8879b4b2f880b8baeec1b9d90fbaad655e71bd"
	header := func(name string) http.Header {
		h := http.Header{}
		h.Set(name, "id-1")
		return h
	}
	for name, c := range map[string]struct{ got, want string }{
		"Slack":             {SlackKey("A0EXAMPLE", "Ev1", body), "A0EXAMPLE:Ev1"},
		"Slack 다른 앱":        {SlackKey("A0OTHER", "Ev1", body), "A0OTHER:Ev1"},
		"Slack event_id 없음": {SlackKey("A0EXAMPLE", "", body), sum},
		"GitHub":            {GitHubKey(header("X-GitHub-Delivery"), body), "id-1"},
		"GitHub 헤더 없음":      {GitHubKey(header("X-Atlassian-Webhook-Identifier"), body), sum},
		"Jira":              {JiraKey(header("X-Atlassian-Webhook-Identifier"), body), "id-1"},
		"Jira 헤더 없음":        {JiraKey(header("X-GitHub-Delivery"), body), sum},
	} {
		if c.got != c.want {
			t.Errorf("%s: 키 %q, 기대값 %q", name, c.got, c.want)
		}
	}
}
