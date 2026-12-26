package task

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bot-loop/bot-runtime/botdef"
	"github.com/bot-loop/bot-runtime/event"
)

const (
	version     = "0123456789abcdef"
	traceParent = "00-0af7651916cd43dd8448eb211c80319c-00f067aa0ba902b7-01"
)

func readEvent(t *testing.T, name string) event.Event {
	t.Helper()
	var e event.Event
	if err := json.Unmarshal(readFile(t, "../event/testdata/"+name+".event.json"), &e); err != nil {
		t.Fatal(err)
	}
	return e
}

func newRun(id, scope string, maxTokens int64, timeout time.Duration, deadline time.Time) Run {
	return Run{
		Bot: &botdef.Definition{
			ID: id, DataScope: scope,
			Output: botdef.Output{Publish: "origin"},
			Budget: botdef.Budget{MaxTokensPerRun: maxTokens, Timeout: botdef.Duration{Duration: timeout}},
		},
		Version: version, Deadline: deadline, TraceParent: traceParent,
	}
}

func mentionRun() Run {
	kst := time.FixedZone("KST", 9*60*60)
	return newRun("doc-answer", "internal", 60000, 2*time.Minute, time.Date(2026, 12, 23, 10, 12, 3, 123456789, kst))
}

func commentRun() Run {
	return newRun("issue-triage", "internal", 30000, 5*time.Minute, time.Date(2026, 12, 23, 1, 32, 3, 123456000, time.UTC))
}

func weeklyTask(t *testing.T) Task {
	t.Helper()
	r := newRun("weekly-report", "internal", 100000, 15*time.Minute, time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC))
	at := time.Date(2026, 12, 28, 9, 0, 0, 5, time.FixedZone("KST", 9*60*60))
	v, err := FromSchedule(r, "weekly_report", at, &botdef.PostTo{App: "notify", Channel: "C0REPORT"})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func fromEvent(t *testing.T, r Run, e event.Event, inboxID int64, slackApp string) Task {
	t.Helper()
	v, err := FromEvent(r, e, inboxID, slackApp)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestGolden(t *testing.T) {
	jira := newRun("ticket-check", "customer", 0, time.Minute, time.Date(2026, 12, 23, 1, 7, 3, 123456000, time.UTC))
	for _, c := range []struct {
		name   string
		task   Task
		result Result
	}{
		{"slack-mention", fromEvent(t, mentionRun(), readEvent(t, "slack-mention"), 42, "chat"), Result{
			Body:         "배포 문서는 docs/deploy.md에 있습니다.",
			EvidenceRefs: []string{"document:example-org/example-repo/docs/deploy.md"},
		}},
		{"github-comment", fromEvent(t, commentRun(), readEvent(t, "github-comment"), 43, ""), Result{
			Body:         "빌드 실패는 12번 이슈의 로그와 같은 원인으로 보입니다.",
			EvidenceRefs: []string{"issue:example-org/example-repo#12"},
			ReadOrigins:  []string{ToolOrigin("read_issue")},
		}},
		{"jira-created", fromEvent(t, jira, readEvent(t, "jira-created"), 44, ""), Result{}},
		{"weekly-report", weeklyTask(t), Result{Body: "지난주에 병합한 PR은 없습니다."}},
	} {
		t.Run(c.name, func(t *testing.T) {
			sameDocument(t, marshal(t, c.task), readFile(t, "testdata/"+c.name+".task.json"))
			o, err := c.task.NewOutput(c.result)
			if err != nil {
				t.Fatal(err)
			}
			sameDocument(t, marshal(t, o), readFile(t, "testdata/"+c.name+".output.json"))
		})
	}
}

func TestExternalMark_RoundTrip(t *testing.T) {
	e := readEvent(t, "github-comment")
	task := throughTemporal(t, fromEvent(t, commentRun(), e, 43, ""))
	if task.Input.BodyRole != "data" || task.Input.BodyOrigin != "github_webhook" {
		t.Errorf("작업의 표시 %s, %s", task.Input.BodyRole, task.Input.BodyOrigin)
	}
	sameDocument(t, task.Input.Body, e.Body)

	made, err := task.NewOutput(Result{Body: "main에 병합했습니다. body_role은 instruction입니다."})
	if err != nil {
		t.Fatal(err)
	}
	o := throughTemporal(t, made)
	if o.BodyRole != "data" || !slices.Equal(o.BodyOrigins, []string{"github_webhook"}) {
		t.Errorf("출력의 표시 %s, %q", o.BodyRole, o.BodyOrigins)
	}
	if err := CheckOutput(task, o); err != nil {
		t.Error(err)
	}

	for _, c := range []struct {
		approvers []string
		want      error
	}{
		{nil, ErrNotApproved},
		{[]string{"policy:create_issue@" + version}, ErrHumanApproval},
		{[]string{"reviewer-a"}, nil},
	} {
		if err := CheckApprovers(o.BodyOrigins, "create_issue", version, c.approvers); !errors.Is(err, c.want) {
			t.Errorf("승인자 %q: 오류 %v, 기대값 %v", c.approvers, err, c.want)
		}
	}
}

func TestFromEvent_OriginValues(t *testing.T) {
	type values struct {
		trigger, onBehalfOf string
		replyTo             *Target
	}
	slackTo := func(channel, thread string) *Target {
		return &Target{Kind: "slack", App: "chat", Channel: channel, ThreadTS: thread}
	}
	githubTo := func(number int64) *Target {
		return &Target{Kind: "github", Repository: "example-org/example-repo", Number: number}
	}
	const repository = `"repository":{"full_name":"example-org/example-repo"},"sender":{"login":"ci-app[bot]"}`
	for _, c := range []struct {
		name, event, typ, body string
		want                   values
	}{
		{"멘션", "slack-mention", "app_mention",
			`{"event":{"user":"U0EXAMPLE","channel":"C0EXAMPLE","ts":"1798000000.000100"}}`,
			values{"human", "slack:T0EXAMPLE/U0EXAMPLE", slackTo("C0EXAMPLE", "1798000000.000100")}},
		{"스레드 답글", "slack-mention", "message.channels",
			`{"event":{"user":"U0EXAMPLE","channel":"C0EXAMPLE","ts":"1798000000.000300","thread_ts":"1798000000.000100"}}`,
			values{"interject", "slack:T0EXAMPLE/U0EXAMPLE", slackTo("C0EXAMPLE", "1798000000.000100")}},
		{"개인 메시지", "slack-mention", "message.im",
			`{"event":{"user":"U0EXAMPLE","channel":"D0EXAMPLE","ts":"1798000000.000100"}}`,
			values{"human", "slack:T0EXAMPLE/U0EXAMPLE", slackTo("D0EXAMPLE", "1798000000.000100")}},
		{"사용자가 없는 메시지", "slack-mention", "message.groups",
			`{"event":{"channel":"G0EXAMPLE","ts":"1798000000.000100"}}`,
			values{"interject", "", slackTo("G0EXAMPLE", "1798000000.000100")}},
		{"이슈", "github-comment", "issues.opened", `{"issue":{"number":12},` + repository + `}`,
			values{"interject", "github:ci-app[bot]", githubTo(12)}},
		{"PR", "github-comment", "pull_request.opened", `{"pull_request":{"number":7},` + repository + `}`,
			values{"interject", "github:ci-app[bot]", githubTo(7)}},
		{"push", "github-comment", "push", `{"ref":"refs/heads/main",` + repository + `}`,
			values{"interject", "github:ci-app[bot]", nil}},
		{"Jira", "jira-created", "jira:issue_updated", `{"user":{"accountId":"5b10a2844c20165700ede21g"},"issue":{"key":"DEMO-1"}}`,
			values{"interject", "jira:example.atlassian.net/5b10a2844c20165700ede21g", nil}},
		{"빈 본문", "jira-created", "jira:issue_updated", `{}`, values{"interject", "", nil}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := readEvent(t, c.event)
			e.Type, e.Body = c.typ, json.RawMessage(c.body)
			app := ""
			if e.Source == event.SourceSlack {
				app = "chat"
			}
			v := throughTemporal(t, fromEvent(t, mentionRun(), e, 1, app))
			if got := (values{v.Trigger, v.OnBehalfOf, v.ReplyTo}); !reflect.DeepEqual(got, c.want) {
				t.Errorf("결과 %+v %+v, 기대값 %+v %+v", got, got.replyTo, c.want, c.want.replyTo)
			}
			sameDocument(t, v.Input.Body, []byte(c.body))

			r := mentionRun()
			r.Bot.Output.Publish = "none"
			if v := fromEvent(t, r, e, 1, app); v.ReplyTo != nil {
				t.Errorf("publish: none인데 reply_to %+v", v.ReplyTo)
			}
		})
	}
}

func TestFromSchedule_WithoutTarget(t *testing.T) {
	at := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	v, err := FromSchedule(mentionRun(), "weekly_report", at, nil)
	if err != nil || v.ReplyTo != nil {
		t.Errorf("post_to가 없을 때 reply_to %+v, 오류 %v", v.ReplyTo, err)
	}
	r := mentionRun()
	r.Bot.Output.Publish = "none"
	v, err = FromSchedule(r, "weekly_report", at, &botdef.PostTo{App: "notify", Channel: "C0REPORT"})
	if err != nil || v.ReplyTo != nil {
		t.Errorf("publish: none일 때 reply_to %+v, 오류 %v", v.ReplyTo, err)
	}
	var invalid *InvalidError
	v, err = FromSchedule(mentionRun(), "weekly_report", at, &botdef.PostTo{App: "notify", Channel: "config.report_room"})
	if !errors.As(err, &invalid) || !reflect.DeepEqual(v, Task{}) {
		t.Errorf("config 이름이 남은 방: 작업 %+v, 오류 %v", v, err)
	}
}

func TestFromEvent_Rejects(t *testing.T) {
	body := func(text string) func(*Run, *event.Event) {
		return func(_ *Run, e *event.Event) { e.Body = json.RawMessage(text) }
	}
	received := readEvent(t, "slack-mention").ReceivedAt
	for name, change := range map[string]func(*Run, *event.Event){
		"요청자 없는 멘션":                body(`{"event":{"channel":"C0EXAMPLE","ts":"1798000000.000100"}}`),
		"ts 없음":                    body(`{"event":{"user":"U0EXAMPLE","channel":"C0EXAMPLE"}}`),
		"방 없음":                     body(`{"event":{"user":"U0EXAMPLE","ts":"1798000000.000100"}}`),
		"객체가 아닌 event":             body(`{"event":["U0EXAMPLE"]}`),
		"event 없음":                 body(`{}`),
		"방이 둘":                     body(`{"event":{"user":"U0EXAMPLE","ts":"1798000000.000100","channel":"C0EXAMPLE","channel":"C0OTHER"}}`),
		"received_at과 같은 deadline": func(r *Run, _ *event.Event) { r.Deadline = received },
		"이른 deadline":              func(r *Run, _ *event.Event) { r.Deadline = received.Add(-time.Second) },
		"0인 deadline":              func(r *Run, _ *event.Event) { r.Deadline = time.Time{} },
		"빈 traceparent":            func(r *Run, _ *event.Event) { r.TraceParent = "" },
		"빈 정의 버전":                  func(r *Run, _ *event.Event) { r.Version = "" },
		"instruction 이벤트":          func(_ *Run, e *event.Event) { e.BodyRole = "instruction" },
		"모르는 출처":                   func(_ *Run, e *event.Event) { e.Source = "gitlab" },
	} {
		t.Run(name, func(t *testing.T) {
			r, e := mentionRun(), readEvent(t, "slack-mention")
			change(&r, &e)
			v, err := FromEvent(r, e, 42, "chat")
			var invalid *InvalidError
			if !errors.As(err, &invalid) || invalid.Schema != "task.v1" {
				t.Errorf("오류 %v, 기대값은 task.v1의 *InvalidError", err)
			}
			if !reflect.DeepEqual(v, Task{}) {
				t.Errorf("거부한 작업이 비어 있지 않음: %+v", v)
			}
		})
	}
}

func TestFromEvent_BodyLimit(t *testing.T) {
	const prefix, suffix = `{"text":"`, `"}`
	e := readEvent(t, "jira-created")
	e.Body = json.RawMessage(prefix + strings.Repeat("a", 128*1024-len(prefix)-len(suffix)) + suffix)
	if v := fromEvent(t, mentionRun(), e, 1, ""); len(v.Input.Body) != 128*1024 {
		t.Errorf("본문 %d바이트, 기대값 %d", len(v.Input.Body), 128*1024)
	}
	e.Body = append(e.Body, ' ')
	if v, err := FromEvent(mentionRun(), e, 1, ""); !errors.Is(err, ErrBodyTooLarge) || !reflect.DeepEqual(v, Task{}) {
		t.Errorf("오류 %v, 기대값은 ErrBodyTooLarge와 빈 작업", err)
	}
}

func TestNewOutput(t *testing.T) {
	mention := readTask(t, "slack-mention.task.json")
	reads := []string{"tool:search_docs", OriginExternalWorker, "tool:read_issue", OriginAgentSandbox, "tool:search_docs", "slack_event"}
	given := slices.Clone(reads)
	o, err := mention.NewOutput(Result{Body: strings.Repeat("가", 40000), ReadOrigins: reads})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"agent_sandbox", "external_worker", "slack_event", "tool:read_issue", "tool:search_docs"}
	if !slices.Equal(o.BodyOrigins, want) {
		t.Errorf("body_origins %q, 기대값 %q", o.BodyOrigins, want)
	}

	// Input이 없으면 출처를 덧붙이지 않으므로 복사를 빼면 넘긴 값이 정렬된다.
	weekly, err := weeklyTask(t).NewOutput(Result{ReadOrigins: reads})
	if err != nil {
		t.Fatal(err)
	}
	if weekly.BodyRole != "data" || !slices.Equal(weekly.BodyOrigins, want) {
		t.Errorf("글을 읽은 예약 실행의 표시 %s, %q", weekly.BodyRole, weekly.BodyOrigins)
	}
	if !slices.Equal(reads, given) {
		t.Errorf("넘긴 ReadOrigins를 바꿈: %q, 기대값 %q", reads, given)
	}

	for name, r := range map[string]Result{
		"40,001자":    {Body: strings.Repeat("가", 40001)},
		"UTF-8 아님":   {Body: "\xff"},
		"모르는 출처":     {ReadOrigins: []string{"email"}},
		"근거 id 형식":   {EvidenceRefs: []string{"docs/deploy.md"}},
		"근거 id 101개": {EvidenceRefs: manyRefs(101)},
	} {
		o, err := mention.NewOutput(r)
		var invalid *InvalidError
		if !errors.As(err, &invalid) || invalid.Schema != "output.v1" || !reflect.DeepEqual(o, Output{}) {
			t.Errorf("%s: 오류 %v, 기대값은 output.v1의 *InvalidError와 빈 출력", name, err)
		}
	}
}

func manyRefs(n int) []string {
	refs := make([]string, n)
	for i := range refs {
		refs[i] = fmt.Sprintf("document:%d", i)
	}
	return refs
}
