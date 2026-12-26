package dispatch

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bot-loop/bot-runtime/event"
	"github.com/bot-loop/bot-runtime/inbox"
	"github.com/bot-loop/bot-runtime/task"
)

var receivedAt = time.Date(2026, 12, 23, 1, 2, 3, 0, time.UTC)

func slackEvent(app, typ, channel, extra string) event.Received {
	body := fmt.Sprintf(`{"event":{"channel":%q,"ts":"1798000000.000100","text":"질문"%s}}`, channel, extra)
	return event.Received{Source: event.SourceSlack, App: app, Tenant: "T0", Type: typ, Body: []byte(body)}
}

// mention은 사람이 chat 앱을 부른 이벤트다. extra는 본문의 event에 덧붙이는 필드다.
func mention(channel, extra string) event.Received {
	return slackEvent("A0CHAT", "app_mention", channel, `,"user":"U0HUMAN"`+extra)
}

func github(typ, repository, extra string) event.Received {
	body := fmt.Sprintf(`{"repository":{"full_name":%q}%s}`, repository, extra)
	return event.Received{Source: event.SourceGitHub, Tenant: "example-org", Type: typ, Body: []byte(body)}
}

func jira(typ, project, extra string) event.Received {
	body := fmt.Sprintf(`{"issue":{"fields":{"project":{"key":%q}}}%s}`, project, extra)
	return event.Received{Source: event.SourceJira, Tenant: "example.atlassian.net", Type: typ, Body: []byte(body)}
}

// page는 이벤트를 event.v1로 만들어 id 1부터 번호를 붙인다.
func page(t *testing.T, received ...event.Received) inbox.Page {
	t.Helper()
	p := inbox.Page{Next: 1000}
	for i, r := range received {
		r.DedupeKey = fmt.Sprint("key-", i+1)
		e, err := event.New(r, receivedAt)
		if err != nil {
			t.Fatal(err)
		}
		p.Rows = append(p.Rows, inbox.Row{ID: int64(i + 1), Event: e})
	}
	return p
}

func route(t *testing.T, x *Index, received ...event.Received) Result {
	t.Helper()
	r, err := x.Route(page(t, received...))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func bots(r Result) []string {
	var ids []string
	for _, t := range r.Tasks {
		ids = append(ids, t.BotID)
	}
	slices.Sort(ids)
	return ids
}

// open300은 정의 300개를 디렉터리에 쓰고 운영과 같은 길로 읽는다. 번호가 10의 배수인 봇은 꺼져 있다.
//
//	000~099 Slack: 방 C<번호>의 app_mention. 000~004는 C0SHARED도 받는다. 050~099는 같은 방의 message.channels도 받는다
//	100~199 GitHub: 저장소 org/repo-<번호>. 짝수는 pull_request 전체, 홀수는 pull_request.opened만
//	200~299 Jira: 프로젝트 P<번호>의 jira:issue_created
func open300(t testing.TB) *Definitions {
	t.Helper()
	dir := t.TempDir()
	put := func(file, text string) {
		t.Helper()
		write(t, filepath.Join(dir, "bots", file), text)
	}
	values := map[string][]string{}
	put("runtime.yaml", "max_total_concurrency: 300\n")
	for i := range 300 {
		var trigger string
		switch {
		case i < 100:
			values[fmt.Sprintf("rooms_%03d", i)] = []string{fmt.Sprintf("C%03d", i)}
			if i < 5 {
				values[fmt.Sprintf("rooms_%03d", i)] = []string{fmt.Sprintf("C%03d", i), "C0SHARED"}
			}
			events := "app_mention"
			if i >= 50 {
				events += ", message.channels"
			}
			trigger = fmt.Sprintf("{source: slack, app: chat, events: [%s], filter: {channels: [config.rooms_%03d]}}", events, i)
		case i < 200:
			events := "pull_request"
			if i%2 == 1 {
				events += ".opened"
			}
			trigger = fmt.Sprintf("{source: github, events: [%s], filter: {repositories: [org/repo-%03d]}}", events, i)
		default:
			values[fmt.Sprintf("project_%03d", i)] = []string{fmt.Sprintf("P%03d", i)}
			trigger = fmt.Sprintf("{source: jira, events: ['jira:issue_created'], filter: {projects: [config.project_%03d]}}", i)
		}
		put(fmt.Sprintf("bot-%03d/bot.yaml", i), fmt.Sprintf(`id: bot-%03d
owner: example-team
tier: domain
enabled: %t
kind: handler
entry: example
triggers:
  - %s
models: []
tools: []
actions: []
output: {publish: none}
data_scope: internal
budget: {max_concurrency: 1, max_runs_per_day: 1, max_tokens_per_run: 0, timeout: 1m, max_cost_per_day: 0}
`, i, i%10 != 0, trigger))
	}
	settings, err := json.Marshal(map[string]any{"slack_apps": map[string]string{"chat": "A0CHAT"}, "values": values})
	if err != nil {
		t.Fatal(err)
	}
	put("../settings.json", string(settings))
	d, err := OpenDefinitions(filepath.Join(dir, "bots"), filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestRoute_300Definitions(t *testing.T) {
	x := open300(t).Index()
	cases := []struct {
		name  string
		event event.Received
		want  []string
	}{
		{"Slack 한 봇", mention("C042", ""), []string{"bot-042"}},
		{"Slack 같은 방의 여러 봇, 꺼진 봇 제외", mention("C0SHARED", ""), []string{"bot-001", "bot-002", "bot-003", "bot-004"}},
		{"Slack 방 메시지", slackEvent("A0CHAT", "message.channels", "C077", ""), []string{"bot-077"}},
		{"Slack 메시지를 받지 않는 봇", slackEvent("A0CHAT", "message.channels", "C042", ""), nil},
		{"Slack 정의에 없는 방", mention("C999", ""), nil},
		{"Slack 꺼진 봇의 방", mention("C040", ""), nil},
		{"Slack 다른 앱", slackEvent("A0OTHER", "app_mention", "C042", `,"user":"U0"`), nil},
		{"Slack 정의에 없는 타입", slackEvent("A0CHAT", "message.mpim", "C077", ""), nil},
		{"GitHub 이벤트 이름만 적은 봇", github("pull_request.closed", "org/repo-102", ""), []string{"bot-102"}},
		{"GitHub 동작까지 적은 봇", github("pull_request.opened", "org/repo-101", ""), []string{"bot-101"}},
		{"GitHub 다른 동작", github("pull_request.closed", "org/repo-101", ""), nil},
		{"GitHub 대소문자가 다른 저장소", github("pull_request.opened", "Org/Repo-101", ""), []string{"bot-101"}},
		{"GitHub 앞부분이 같은 다른 이벤트", github("pull_request_review.submitted", "org/repo-102", ""), nil},
		{"GitHub 정의에 없는 저장소", github("pull_request.opened", "org/other", ""), nil},
		{"Jira 한 봇", jira("jira:issue_created", "P201", ""), []string{"bot-201"}},
		{"Jira 정의에 없는 프로젝트", jira("jira:issue_created", "P999", ""), nil},
		{"Jira 앞부분만 같은 이벤트", jira("jira:issue_created.extra", "P201", ""), nil},
		{"Jira 다른 이벤트", jira("jira:issue_updated", "P201", ""), nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := route(t, x, c.event)
			if got := bots(r); !slices.Equal(got, c.want) {
				t.Errorf("봇 %v, 기대값 %v", got, c.want)
			}
			ignored := map[Ignored]int{}
			if c.want == nil {
				ignored[Ignored{Unrouted, c.event.Source, c.event.Type}] = 1
			}
			if !maps.Equal(r.Ignored, ignored) || len(r.Rejected) > 0 || r.Next != 1000 {
				t.Errorf("셈 %v, 거절 %v, Next %d", r.Ignored, r.Rejected, r.Next)
			}
		})
	}

	// 봇마다 자기 자리의 이벤트를 하나씩 보내면 켜진 봇 270개가 한 번씩 받는다.
	var events []event.Received
	var want []string
	for i := range 300 {
		switch {
		case i < 100:
			events = append(events, mention(fmt.Sprintf("C%03d", i), ""))
		case i < 200:
			events = append(events, github("pull_request.opened", fmt.Sprintf("org/repo-%03d", i), ""))
		default:
			events = append(events, jira("jira:issue_created", fmt.Sprintf("P%03d", i), ""))
		}
		if i%10 != 0 {
			want = append(want, fmt.Sprintf("bot-%03d", i))
		}
	}
	r := route(t, x, events...)
	if got := bots(r); !slices.Equal(got, want) {
		t.Errorf("봇 %d개 %v", len(got), got)
	}
	if n := r.Ignored[Ignored{Unrouted, event.SourceSlack, "app_mention"}]; n != 10 {
		t.Errorf("꺼진 Slack 봇의 unrouted %d", n)
	}
}

func TestRoute_IgnoresBotAuthor(t *testing.T) {
	dir, settings := examples(t)
	edit(t, filepath.Join(dir, "doc-answer/bot.yaml"), "[app_mention]", "[app_mention, message.channels]")
	edit(t, filepath.Join(dir, "deploy-verify/bot.yaml"), "[push]",
		"[push, workflow_run, issues, issue_comment, pull_request, pull_request_review, discussion]")
	edit(t, filepath.Join(dir, "code-research/bot.yaml"), `  - source: slack
    app: chat
    events: [app_mention]
    filter:
      channels: [config.code_research_rooms]`, `  - source: jira
    events: ["jira:issue_created", comment_created]
    filter:
      projects: [config.code_research_rooms]`)
	x := openDefinitions(t, dir, settings).Index()

	const bot, human = `{"type":"Bot"}`, `{"type":"User"}`
	message := func(extra string) event.Received {
		return slackEvent("A0CHAT", "message.channels", "C0DOC", extra)
	}
	repository := func(typ, extra string) event.Received { return github(typ, "example-org/deploy", extra) }
	cases := []struct {
		name  string
		event event.Received
		byBot bool
	}{
		{"Slack 사람 글", message(`,"user":"U0"`), false},
		{"Slack 봇 글", message(`,"user":"U0BOT","bot_id":"B0"`), true},
		{"Slack 봇이 한 멘션", mention("C0DOC", `,"bot_id":"B0"`), true},
		{"Slack 고친 봇 글", message(`,"subtype":"message_changed","message":{"bot_id":"B0"}`), true},
		{"Slack 지운 봇 글", message(`,"subtype":"message_deleted","previous_message":{"bot_id":"B0"}`), true},
		{"Slackbot", message(`,"user":"USLACKBOT"`), true},
		{"Slack 본문 글에만 있는 bot_id", message(`,"user":"U0","blocks":[{"bot_id":"B0"}]`), false},
		{"GitHub 사람 댓글", repository("issue_comment.created", `,"sender":`+human+`,"issue":{"number":1,"user":`+bot+`},"comment":{"user":`+human+`}`), false},
		{"GitHub 봇 댓글", repository("issue_comment.created", `,"sender":`+bot+`,"issue":{"number":1},"comment":{"user":`+bot+`}`), true},
		{"GitHub 사람이 고친 봇 댓글", repository("issue_comment.edited", `,"sender":`+human+`,"issue":{"number":1},"comment":{"user":`+bot+`}`), true},
		{"GitHub 봇 리뷰", repository("pull_request_review.submitted", `,"sender":`+human+`,"pull_request":{"number":1},"review":{"user":`+bot+`}`), true},
		{"GitHub 봇이 만든 이슈", repository("issues.opened", `,"sender":`+bot+`,"issue":{"number":1}`), true},
		{"GitHub 봇이 연 PR", repository("pull_request.opened", `,"sender":`+bot+`,"pull_request":{"number":1}`), true},
		{"GitHub 봇이 만든 토론", repository("discussion.created", `,"sender":`+bot+`,"discussion":{"number":1}`), true},
		{"GitHub 사람 PR", repository("pull_request.opened", `,"sender":`+human+`,"pull_request":{"number":1}`), false},
		{"GitHub 봇의 push", repository("push", `,"sender":`+bot), false},
		{"GitHub 봇의 workflow_run", repository("workflow_run.completed", `,"sender":`+bot), false},
		{"GitHub 지워진 계정의 댓글", repository("issue_comment.created", `,"sender":`+human+`,"issue":{"number":1},"comment":{"user":null}`), false},
		{"Jira 사람", jira("jira:issue_created", "C0CODE", `,"user":{"accountType":"atlassian"}`), false},
		{"Jira 앱이 만든 이슈", jira("jira:issue_created", "C0CODE", `,"user":{"accountType":"app"}`), true},
		{"Jira 앱 댓글", jira("comment_created", "C0CODE", `,"comment":{"author":{"accountType":"app"}}`), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := route(t, x, c.event)
			tasks, ignored := 1, map[Ignored]int{}
			if c.byBot {
				tasks, ignored = 0, map[Ignored]int{{BotAuthor, c.event.Source, c.event.Type}: 1}
			}
			if len(r.Tasks) != tasks || !maps.Equal(r.Ignored, ignored) || len(r.Rejected) > 0 {
				t.Errorf("작업 %d개, 셈 %v, 거절 %v", len(r.Tasks), r.Ignored, r.Rejected)
			}
		})
	}
}

func TestRoute_Places(t *testing.T) {
	dir, settings := examples(t)
	doc := filepath.Join(dir, "doc-answer/bot.yaml")
	edit(t, settings, `"C0DOC"`, `"C0DOC", ""`)
	x := openDefinitions(t, dir, settings).Index()
	im := func(channel string) event.Received {
		return slackEvent("A0CHAT", "message.im", channel, `,"user":"U0"`)
	}
	if got := bots(route(t, x, im("D0ANY"))); !slices.Equal(got, []string{"doc-answer"}) {
		t.Errorf("filter를 쓸 수 없는 개인 메시지: %v", got)
	}
	if got := bots(route(t, x, mention("C0BOTH", ""))); !slices.Equal(got, []string{"code-research", "doc-answer"}) {
		t.Errorf("두 봇이 받는 방: %v", got)
	}
	noChannel := mention("C0DOC", "")
	noChannel.Body = []byte(`{"event":{"user":"U0","ts":"1798000000.000100"}}`)
	if r := route(t, x, noChannel); len(r.Tasks)+len(r.Rejected) != 0 {
		t.Errorf("방이 없는 이벤트가 설정의 빈 값과 맞음: 작업 %d개, 거절 %v", len(r.Tasks), r.Rejected)
	}

	// filter가 있는 트리거에 message.im을 함께 적으면 개인 메시지도 filter를 거친다.
	edit(t, doc, "[app_mention]", "[app_mention, message.im]")
	edit(t, doc, `  - source: slack
    app: chat
    events: [message.im]
`, "")
	edit(t, settings, `"C0DOC", ""`, `"D0ALLOWED"`)
	x = openDefinitions(t, dir, settings).Index()
	if r := route(t, x, im("D0ANY")); len(r.Tasks) != 0 {
		t.Error("filter에 없는 개인 메시지가 통과")
	}
	if r := route(t, x, im("D0ALLOWED")); len(r.Tasks) != 1 {
		t.Error("filter에 있는 개인 메시지가 막힘")
	}

	edit(t, settings, `["D0ALLOWED", "C0BOTH"]`, `[]`)
	x = openDefinitions(t, dir, settings).Index()
	if got := bots(route(t, x, mention("C0BOTH", ""), im("D0ALLOWED"))); !slices.Equal(got, []string{"code-research"}) {
		t.Errorf("방 목록이 빈 봇이 받음: %v", got)
	}
}

func TestRoute_OncePerBot(t *testing.T) {
	dir, settings := examples(t)
	edit(t, filepath.Join(dir, "deploy-verify/bot.yaml"), "[push]", "[pull_request, pull_request.opened]")
	x := openDefinitions(t, dir, settings).Index()
	if r := route(t, x, github("pull_request.opened", "example-org/deploy", `,"pull_request":{"number":1}`)); len(r.Tasks) != 1 {
		t.Errorf("작업 %d개", len(r.Tasks))
	}
}

func TestRoute_Task(t *testing.T) {
	dir, settings := examples(t)
	x := openDefinitions(t, dir, settings).Index()
	const trace = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
	traced := mention("C0DOC", "")
	traced.TraceParent = trace
	r := route(t, x, github("push", "example-org/other", ""), traced, mention("C0BOTH", ""))
	if len(r.Tasks) != 3 {
		t.Fatalf("작업 %d개", len(r.Tasks))
	}
	got := r.Tasks[0]
	if got.TaskID != "doc-answer:slack:key-2" || got.EventRef.InboxID != 2 || got.TraceParent != trace || got.OnBehalfOf != "slack:T0/U0HUMAN" {
		t.Errorf("작업 %+v", got)
	}
	if want := receivedAt.Add(time.Hour + 2*time.Minute); !got.Deadline.Equal(want) {
		t.Errorf("deadline %s, 기대값 %s", got.Deadline, want)
	}
	if got.ReplyTo == nil || got.ReplyTo.App != "chat" || got.ReplyTo.Channel != "C0DOC" {
		t.Errorf("게시 대상 %+v", got.ReplyTo)
	}
	// 관문이 traceparent를 남기지 않은 이벤트는 새 추적을 시작하고 봇들이 함께 쓴다.
	if a, b := r.Tasks[1].TraceParent, r.Tasks[2].TraceParent; a != b || a == trace {
		t.Errorf("traceparent %q, %q", a, b)
	}
}

// 만들 수 없는 작업은 기록하고, 같은 페이지의 다른 이벤트와 다른 봇은 그대로 나눈다.
func TestRoute_Rejected(t *testing.T) {
	dir, settings := examples(t)
	edit(t, filepath.Join(dir, "runtime.yaml"), "internal_providers: []", "internal_providers: [example-provider]")
	edit(t, filepath.Join(dir, "code-research/bot.yaml"), "data_scope: internal", "data_scope: customer")
	x := openDefinitions(t, dir, settings).Index()

	large := mention("C0DOC", `,"pad":"`+strings.Repeat("x", task.MaxBodyBytes)+`"`)
	badThread := mention("C0BOTH", `,"thread_ts":"SECRET-VALUE"`)
	badField := mention("C0BOTH", `,"message":"SECRET-VALUE"`)
	// customer 봇이 받지 않는 방과 타입이다.
	internalThread := mention("C0DOC", `,"thread_ts":"INTERNAL-VALUE"`)
	internalField := slackEvent("A0CHAT", "message.im", "D0ANY", `,"user":"U0","message":"INTERNAL-VALUE"`)
	r := route(t, x, large, badThread, badField, mention("C0DOC", ""), internalThread, internalField)
	if got := bots(r); !slices.Equal(got, []string{"doc-answer"}) || r.Tasks[0].EventRef.InboxID != 4 {
		t.Errorf("작업 %v", got)
	}
	if len(r.Ignored) > 0 || r.Next != 1000 {
		t.Errorf("셈 %v, Next %d", r.Ignored, r.Next)
	}
	const mismatch = "task: 이벤트 본문 위반: 필드 타입이 다름"
	var got []string
	for _, j := range r.Rejected {
		got = append(got, fmt.Sprint(j.InboxID, " ", j.BotID))
		var invalid *task.InvalidError
		switch {
		case j.InboxID == 1:
			if !errors.Is(j.Err, task.ErrBodyTooLarge) || j.BodyBytes != len(large.Body) {
				t.Errorf("큰 본문: %+v", j)
			}
		case j.InboxID == 3 || j.InboxID == 6: // 본문을 읽지 못한 이벤트
			if j.Err.Error() != mismatch {
				t.Errorf("읽지 못한 본문의 오류 %q, 기대값 %q: %+v", j.Err, mismatch, j)
			}
		case j.InboxID == 2: // customer 봇도 받는 이벤트
			if errors.As(j.Err, &invalid) || strings.Contains(j.Err.Error(), "SECRET") || strings.Contains(j.Err.Error(), "thread_ts") {
				t.Errorf("customer 봇도 받는 이벤트의 오류에 이유가 있음: %+v", j)
			}
		case !errors.As(j.Err, &invalid) || invalid.Reason == "":
			t.Errorf("internal 봇만 받는 이벤트의 오류에 이유가 없음: %+v", j)
		}
	}
	slices.Sort(got)
	if want := []string{"1 doc-answer", "2 code-research", "2 doc-answer", "3 code-research", "3 doc-answer", "5 doc-answer", "6 doc-answer"}; !slices.Equal(got, want) {
		t.Errorf("거절 %v, 기대값 %v", got, want)
	}
}

// customer 봇과 internal 봇이 함께 맞으면 색인 순서와 관계없이 두 기록 모두에 본문의 값이 없다.
func TestRoute_RejectedHidesCustomerBody(t *testing.T) {
	for _, customer := range []string{"code-research", "doc-answer"} {
		t.Run(customer, func(t *testing.T) {
			dir, settings := examples(t)
			edit(t, filepath.Join(dir, "runtime.yaml"), "internal_providers: []", "internal_providers: [example-provider]")
			edit(t, filepath.Join(dir, customer, "bot.yaml"), "data_scope: internal", "data_scope: customer")
			x := openDefinitions(t, dir, settings).Index()
			noRoom := mention("C0BOTH", "")
			noRoom.Body = []byte(`{"event":{"channel":["SECRET-VALUE"],"user":"U0HUMAN","ts":"1798000000.000100"}}`)
			const mismatch = "task: 이벤트 본문 위반: 필드 타입이 다름"
			for _, c := range []struct {
				name  string
				event event.Received
				want  string
			}{
				{"방을 읽지 못함", noRoom, mismatch},
				{"타입이 어긋난 필드", mention("C0BOTH", `,"message":"SECRET-VALUE"`), mismatch},
				{"겹친 필드 이름", mention("C0BOTH", `,"message":{"SECRET-VALUE":1,"SECRET-VALUE":2}`), "task: 이벤트 본문 위반: 필드 이름이 겹침"},
				{"작업 형식에 맞지 않는 값", mention("C0BOTH", `,"thread_ts":"SECRET-VALUE"`), "task.v1 위반"},
			} {
				t.Run(c.name, func(t *testing.T) {
					r := route(t, x, c.event)
					var out bytes.Buffer
					r.Log(slog.New(slog.NewJSONHandler(&out, nil)))
					var got []string
					for line := range strings.Lines(out.String()) {
						var record struct {
							BotID string `json:"bot_id"`
							Error string `json:"error"`
						}
						if err := json.Unmarshal([]byte(line), &record); err != nil {
							t.Fatal(err)
						}
						got = append(got, record.BotID)
						if record.Error != c.want {
							t.Errorf("%s의 오류 %q, 기대값 %q", record.BotID, record.Error, c.want)
						}
					}
					slices.Sort(got)
					if !slices.Equal(got, []string{"code-research", "doc-answer"}) || strings.Contains(out.String(), "SECRET") {
						t.Errorf("기록한 봇 %v\n%s", got, out.String())
					}
				})
			}
		})
	}
}

// 본문을 읽지 못한 이벤트의 기록은 대상 봇의 등급과 관계없이 inbox id, 본문 크기, 오류 종류만 가진다.
func TestRoute_RejectedUnreadableBody(t *testing.T) {
	for _, scope := range []string{"internal", "customer"} {
		t.Run(scope, func(t *testing.T) {
			dir, settings := examples(t)
			edit(t, filepath.Join(dir, "runtime.yaml"), "internal_providers: []", "internal_providers: [example-provider]")
			if scope == "customer" {
				edit(t, filepath.Join(dir, "doc-answer/bot.yaml"), "data_scope: internal", "data_scope: customer")
			}
			x := openDefinitions(t, dir, settings).Index()
			for _, c := range []struct{ name, message, kind string }{
				{"타입이 어긋난 필드", `"SECRET-VALUE"`, "필드 타입이 다름"},
				{"겹친 필드 이름", `{"SECRET-VALUE":1,"SECRET-VALUE":2}`, "필드 이름이 겹침"},
				{"잘못된 UTF-8", "{\"SECRET-VALUE\":\"\xff\"}", "JSON 문법 오류"},
			} {
				t.Run(c.name, func(t *testing.T) {
					event := mention("C0DOC", `,"message":`+c.message)
					r := route(t, x, event)
					var out bytes.Buffer
					r.Log(slog.New(slog.NewJSONHandler(&out, nil)))
					var got []string
					for line := range strings.Lines(out.String()) {
						var record map[string]any
						if err := json.Unmarshal([]byte(line), &record); err != nil {
							t.Fatal(err)
						}
						delete(record, "time")
						bot := fmt.Sprint(record["bot_id"])
						delete(record, "bot_id")
						got = append(got, bot)
						want := map[string]any{
							"level": "ERROR", "msg": "rejected", "inbox_id": 1.0,
							"body_bytes": float64(len(event.Body)), "error": "task: 이벤트 본문 위반: " + c.kind,
						}
						if !maps.Equal(record, want) {
							t.Errorf("%s의 기록 %v, 기대값 %v", bot, record, want)
						}
					}
					slices.Sort(got)
					if !slices.Equal(got, []string{"code-research", "doc-answer"}) {
						t.Errorf("기록한 봇 %v", got)
					}
				})
			}
		})
	}
}

func TestResult_Log(t *testing.T) {
	x := open300(t).Index()
	r := route(t, x, mention("C999", ""), mention("C998", ""), mention("C042", `,"bot_id":"B0"`),
		slackEvent("A0CHAT", "app_mention", "C042", ""), mention("C042", ""))
	var out bytes.Buffer
	r.Log(slog.New(slog.NewTextHandler(&out, nil)))
	for _, want := range []string{
		"msg=unrouted source=slack type=app_mention count=2\n",
		"msg=bot_author source=slack type=app_mention count=1\n",
		"level=ERROR msg=rejected inbox_id=4 bot_id=bot-042 body_bytes=",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("로그에 %q가 없음\n%s", want, out.String())
		}
	}
	if n := strings.Count(out.String(), "\n"); n != 3 {
		t.Errorf("로그 %d줄\n%s", n, out.String())
	}
}

func BenchmarkReload300(b *testing.B) {
	d := open300(b)
	for _, changed := range []bool{false, true} {
		b.Run(fmt.Sprint("changed=", changed), func(b *testing.B) {
			for b.Loop() {
				if changed {
					d.files.settings = ""
				}
				if got, err := d.Reload(); err != nil || got != changed {
					b.Fatal(got, err)
				}
			}
		})
	}
}
