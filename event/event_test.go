package event

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bot-loop/bot-runtime/botdef"
	"github.com/bot-loop/bot-runtime/schema"
)

var receivedAt = time.Date(2026, 12, 23, 10, 2, 3, 123456789, time.FixedZone("KST", 9*60*60))

func received(source string) Received {
	switch source {
	case SourceSlack:
		return Received{Source: source, App: "A0EXAMPLE", DedupeKey: "A0EXAMPLE:Ev0EXAMPLE", Tenant: "T0EXAMPLE",
			Type: SlackType("app_mention", ""), TraceParent: "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"}
	case SourceGitHub:
		return Received{Source: source, DedupeKey: "72d3162e-cc78-11e3-81ab-4c9367dc0958", Tenant: "example-org",
			Type: GitHubType("issue_comment", "created")}
	default:
		return Received{Source: SourceJira, DedupeKey: "jira-delivery-1", Tenant: "example.atlassian.net",
			Type: "jira:issue_created"}
	}
}

var golden = map[string]string{
	SourceSlack:  "slack-mention",
	SourceGitHub: "github-comment",
	SourceJira:   "jira-created",
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func document(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func check(t *testing.T, doc map[string]any) error {
	t.Helper()
	s, err := compiled()
	if err != nil {
		t.Fatal(err)
	}
	return s.Validate(doc)
}

func TestNew_Golden(t *testing.T) {
	for source, name := range golden {
		t.Run(name, func(t *testing.T) {
			r := received(source)
			r.Body = readFile(t, "testdata/"+name+".body.json")
			e, err := New(r, receivedAt)
			if err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(e)
			if err != nil {
				t.Fatal(err)
			}
			got, want := document(t, encoded), document(t, readFile(t, "testdata/"+name+".event.json"))
			if !reflect.DeepEqual(got, want) {
				t.Errorf("event.v1이 골든 파일과 다름\n%s", encoded)
			}
			if err := check(t, got); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestNew_Rejects(t *testing.T) {
	for name, change := range map[string]func(*Received){
		"모르는 출처":        func(r *Received) { r.Source = "gitlab" },
		"빈 출처":          func(r *Received) { r.Source = "" },
		"GitHub에 app":   func(r *Received) { r.App = "A0EXAMPLE" },
		"빈 dedupe_key":  func(r *Received) { r.DedupeKey = "" },
		"빈 tenant":      func(r *Received) { r.Tenant = "" },
		"빈 type":        func(r *Received) { r.Type = "" },
		"256자":          func(r *Received) { r.DedupeKey = strings.Repeat("a", 256) },
		"NUL":           func(r *Received) { r.Tenant = "a\x00" },
		"줄바꿈":           func(r *Received) { r.Type = "push\n" },
		"UTF-8 아님":      func(r *Received) { r.DedupeKey = "\xff" },
		"0뿐인 trace id":  func(r *Received) { r.TraceParent = "00-" + strings.Repeat("0", 32) + "-b7ad6b7169203331-01" },
		"0뿐인 parent id": func(r *Received) { r.TraceParent = "00-0af7651916cd43dd8448eb211c80319c-0000000000000000-01" },
	} {
		t.Run(name, func(t *testing.T) {
			r := received(SourceGitHub)
			r.Body = []byte(`{}`)
			change(&r)
			var invalid *InvalidError
			if _, err := New(r, receivedAt); !errors.As(err, &invalid) {
				t.Errorf("오류 %v, 기대값은 *InvalidError", err)
			}
		})
	}
	t.Run("Slack에 app 없음", func(t *testing.T) {
		r := received(SourceSlack)
		r.App, r.Body = "", []byte(`{}`)
		var invalid *InvalidError
		if _, err := New(r, receivedAt); !errors.As(err, &invalid) {
			t.Errorf("오류 %v, 기대값은 *InvalidError", err)
		}
	})
	for name, body := range map[string]string{
		"배열": `[{}]`, "빈 본문": "", "공백": " \n", "깨진 JSON": `{"a":`, "null": "null", "뒤에 붙은 값": `{} {}`,
	} {
		t.Run(name, func(t *testing.T) {
			r := received(SourceGitHub)
			r.Body = []byte(body)
			if _, err := New(r, receivedAt); !errors.Is(err, ErrBody) {
				t.Errorf("오류 %v, 기대값은 ErrBody", err)
			}
		})
	}
	r := received(SourceGitHub)
	r.DedupeKey, r.Body = strings.Repeat("a", 255), []byte(" \n{}")
	if _, err := New(r, receivedAt); err != nil {
		t.Errorf("255자와 앞 공백을 거부함: %v", err)
	}
}

func TestSchema_RequiredFields(t *testing.T) {
	for source, name := range golden {
		fields := []string{"source", "dedupe_key", "received_at", "tenant", "type", "body_role", "body_origin", "body"}
		if source == SourceSlack {
			fields = append(fields, "app")
		}
		for _, field := range fields {
			t.Run(name+"/"+field, func(t *testing.T) {
				doc := document(t, readFile(t, "testdata/"+name+".event.json"))
				delete(doc, field)
				if check(t, doc) == nil {
					t.Error("필드가 빠진 문서를 받아들임")
				}
			})
		}
	}
}

func TestSchema_ExternalBodyIsData(t *testing.T) {
	for source, name := range golden {
		changes := map[string]string{"instruction": "body_role"}
		for other, origin := range origins {
			if other != source {
				changes[origin] = "body_origin"
			}
		}
		for value, field := range changes {
			t.Run(name+"/"+value, func(t *testing.T) {
				doc := document(t, readFile(t, "testdata/"+name+".event.json"))
				doc[field] = value
				if check(t, doc) == nil {
					t.Errorf("%s에 %s를 받아들임", field, value)
				}
			})
		}
	}
}

func TestSchema_UnknownFieldAccepted(t *testing.T) {
	for _, name := range golden {
		doc := document(t, readFile(t, "testdata/"+name+".event.json"))
		doc["added_later"] = "값"
		if err := check(t, doc); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestType_MatchesBotDefinition(t *testing.T) {
	const definition = `
id: type-check
owner: docs-team
tier: domain
enabled: true
kind: declarative
triggers:
  - {source: %s, events: [%q], %s}
prompt: {file: prompt.md}
models: [{provider: example-provider, name: example-model}]
tools: []
actions: []
output: {publish: origin, max_chars: 4000, link_hosts: []}
data_scope: internal
budget: {max_concurrency: 1, max_runs_per_day: 1, max_tokens_per_run: 1, timeout: 1m, max_cost_per_day: 1}
`
	parse := func(source, typ string) error {
		rest := map[string]string{
			SourceSlack:  "app: chat, filter: {channels: [config.rooms]}",
			SourceGitHub: "filter: {repositories: [example-org/example-repo]}",
			SourceJira:   "filter: {projects: [config.projects]}",
		}[source]
		if typ == "message.im" {
			rest = "app: chat"
		}
		_, err := botdef.Parse("bot.yaml", fmt.Appendf(nil, definition, source, typ, rest))
		return err
	}
	slack := map[string]string{
		SlackType("app_mention", ""):    "app_mention",
		SlackType("message", "channel"): "message.channels",
		SlackType("message", "group"):   "message.groups",
		SlackType("message", "im"):      "message.im",
	}
	for _, c := range []struct{ source, typ, want string }{
		{SourceGitHub, GitHubType("push", ""), "push"},
		{SourceGitHub, GitHubType("pull_request", "opened"), "pull_request.opened"},
		{SourceGitHub, GitHubType("issue_comment", "created"), "issue_comment.created"},
		{SourceGitHub, GitHubType("repository_dispatch", "Deploy now!"), "repository_dispatch"},
		{SourceGitHub, GitHubType("repository_dispatch", "a\nb"), "repository_dispatch"},
		{SourceJira, "jira:issue_created", "jira:issue_created"},
		{SourceJira, "comment_created", "comment_created"},
	} {
		if c.typ != c.want {
			t.Errorf("%s type %q, 기대값 %q", c.source, c.typ, c.want)
		}
		if err := parse(c.source, c.typ); err != nil {
			t.Errorf("정의가 %q를 거부함: %v", c.typ, err)
		}
	}
	for got, want := range slack {
		if got != want {
			t.Errorf("slack type %q, 기대값 %q", got, want)
		}
		if err := parse(SourceSlack, got); err != nil {
			t.Errorf("정의가 %q를 거부함: %v", got, err)
		}
	}

	var bot struct {
		Defs struct {
			Slack struct {
				Properties struct {
					Events struct {
						Items struct{ Enum []string }
					}
				}
			} `json:"slack_trigger"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(readFile(t, "../schema/bot.v1.json"), &bot); err != nil {
		t.Fatal(err)
	}
	enum := bot.Defs.Slack.Properties.Events.Items.Enum
	if got := slices.Sorted(maps.Keys(slack)); !slices.Equal(got, slices.Sorted(slices.Values(enum))) {
		t.Errorf("SlackType이 만드는 값 %q, bot.v1의 events %q", got, enum)
	}

	// 정의에 없는 대화 종류는 맞는 봇이 없는 이벤트로 남는다.
	if got := SlackType("message", "mpim"); got != "message.mpim" || parse(SourceSlack, got) == nil {
		t.Errorf("mpim의 type %q. 기대값은 정의가 거부하는 message.mpim", got)
	}
}

func TestCompile_BrokenSchema(t *testing.T) {
	for name, text := range map[string]string{
		"깨진 JSON": schema.EventV1[:100], "잘못된 스키마": `{"type": 1}`,
	} {
		var invalid *InvalidError
		if _, err := compile(text); err == nil || errors.As(err, &invalid) {
			t.Errorf("%s: 오류 %v, 기대값은 *InvalidError가 아닌 오류", name, err)
		}
	}
}
