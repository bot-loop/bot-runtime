package publish

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	"github.com/bot-loop/bot-runtime/dispatch"
	"github.com/bot-loop/bot-runtime/event"
	"github.com/bot-loop/bot-runtime/inbox"
	"github.com/bot-loop/bot-runtime/task"
)

const (
	room      = "C0ROOM"
	otherRoom = "C0OTHER"
	repo      = "bot-loop/bot-guard"
)

// 소스에 토큰 모양의 글자를 그대로 두면 GitHub의 비밀값 검사에 걸린다.
var fakeToken = "ghp" + "_" + strings.Repeat("Ab3", 12)

const definitionTail = `
owner: platform-team
tier: domain
enabled: true
models: []
tools: []
data_scope: internal
budget: {max_concurrency: 1, max_runs_per_day: 10, max_tokens_per_run: 0, timeout: 1m, max_cost_per_day: 0}
`

const (
	answerBot = `id: answer-bot
kind: handler
entry: answer
actions: []
triggers:
  - {source: slack, app: chat, events: [app_mention], filter: {channels: [config.rooms]}}
  - {source: github, events: [pull_request], filter: {repositories: [` + repo + `]}}
  - {source: schedule, name: daily, cron: "0 9 * * *", timezone: UTC, missed_run: skip, post_to: {app: notify, channel: config.report}}
output: {publish: origin, max_chars: 200, link_hosts: [github.com, config.docs]}
`
	actionsReviewBot = `id: review-bot
kind: external
external: {runs_on: github_actions, workflow: bot-loop/review-bot/.github/workflows/review.yml}
actions: [post_review_comment]
triggers: []
output: {publish: none}
`
	runtimeReviewBot = `id: review-bot
kind: handler
entry: review
actions: [post_review_comment]
triggers: [{source: github, events: [pull_request], filter: {repositories: [` + repo + `]}}]
output: {publish: origin, max_chars: 200, link_hosts: []}
`
)

func index(t *testing.T, bots map[string]string) *dispatch.Index {
	t.Helper()
	dir, settings := t.TempDir(), filepath.Join(t.TempDir(), "settings.json")
	files := map[string]string{
		settings: `{"slack_apps": {"chat": "A0CHAT", "notify": "A0NOTIFY"},
"values": {"rooms": ["` + room + `", "` + otherRoom + `"], "report": ["C0REPORT"], "docs": ["docs.example.com"]}}`,
		filepath.Join(dir, "runtime.yaml"): "max_total_concurrency: 8\n",
	}
	for id, head := range bots {
		if err := os.Mkdir(filepath.Join(dir, id), 0o700); err != nil {
			t.Fatal(err)
		}
		files[filepath.Join(dir, id, "bot.yaml")] = strings.TrimSpace(head) + definitionTail
	}
	for file, data := range files {
		if err := os.WriteFile(file, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	defs, err := dispatch.OpenDefinitions(dir, settings)
	if err != nil {
		t.Fatal(err)
	}
	return defs.Index()
}

// fakeInbox의 이벤트 id는 순서에 1을 더한 값이다.
type fakeInbox []event.Event

func (f fakeInbox) Read(_ context.Context, after int64, _ int) (inbox.Page, error) {
	page := inbox.Page{Next: after}
	for i, e := range f {
		if id := int64(i + 1); id > after { // 실제 Read도 limit보다 많이 돌려줄 수 있다
			page.Rows, page.Next = append(page.Rows, inbox.Row{ID: id, Event: e}), id
		}
	}
	return page, nil
}

func slackEvent(id, channel string) event.Event {
	return event.Event{
		Source: "slack", App: "A0CHAT", DedupeKey: "A0CHAT:" + id, ReceivedAt: time.Now().UTC(), Tenant: "T0", Type: "app_mention",
		BodyRole: "data", BodyOrigin: "slack_event",
		Body: []byte(`{"event":{"user":"U0","channel":"` + channel + `","ts":"1798000000.000100"}}`),
	}
}

func pullEvent(id, repository string, number int) event.Event {
	return event.Event{
		Source: "github", DedupeKey: id, ReceivedAt: time.Now().UTC(), Tenant: "bot-loop", Type: "pull_request.opened",
		BodyRole: "data", BodyOrigin: "github_webhook",
		Body: fmt.Appendf(nil, `{"repository":{"full_name":"%s"},"pull_request":{"number":%d}}`, repository, number),
	}
}

// memory는 표와 같은 규칙으로 도는 게시 기록이다. 실제 표는 통합 테스트가 본다.
type memory struct {
	mu     sync.Mutex
	refs   map[string]string
	nonces map[string]string // nonce → key
	fail   error             // Sent가 돌려줄 오류
}

func (m *memory) Claim(_ context.Context, c claim) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ref, taken := m.refs[c.key]
	if !taken {
		if c.nonce != "" {
			if _, used := m.nonces[c.nonce]; used {
				return "", false, reject(ruleApproval, "이미 쓴 nonce")
			}
			if m.nonces == nil {
				m.nonces = map[string]string{}
			}
			m.nonces[c.nonce] = c.key
		}
		m.refs[c.key] = ""
	}
	return ref, !taken, nil
}

func (m *memory) Sent(_ context.Context, c claim, ref string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail == nil {
		m.refs[c.key] = ref
	}
	return m.fail
}

func (m *memory) Release(_ context.Context, c claim) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.refs, c.key)
	maps.DeleteFunc(m.nonces, func(_, key string) bool { return key == c.key })
	return nil
}

// server는 받은 요청을 남기고 answer로 답하는 가짜 서비스다.
type server struct {
	*httptest.Server
	mu       sync.Mutex
	requests []request
}

type request struct{ line, auth, body string }

func serve(t *testing.T, answer func(w http.ResponseWriter, r request)) *server {
	t.Helper()
	s := &server{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body strings.Builder
		if _, err := copyAll(&body, r); err != nil {
			t.Error(err)
		}
		got := request{r.Method + " " + r.URL.RequestURI(), r.Header.Get("Authorization"), body.String()}
		s.mu.Lock()
		s.requests = append(s.requests, got)
		s.mu.Unlock()
		answer(w, got)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *server) posts() []request {
	s.mu.Lock()
	defer s.mu.Unlock()
	var posts []request
	for _, r := range s.requests {
		if strings.HasPrefix(r.line, "POST ") {
			posts = append(posts, r)
		}
	}
	return posts
}

func token() (string, error) { return "test-token", nil }

// publisher는 slack과 github으로 보내는 게시기다.
func publisher(t *testing.T, bots map[string]string, events fakeInbox, slack, github *server) *Publisher {
	t.Helper()
	p := &Publisher{
		Index: index(t, bots), Inbox: events, Once: &memory{refs: map[string]string{}}, Verifier: vectorVerifier(t, 1),
		Allow: func(context.Context, string, []string) error { return nil },
	}
	if slack != nil {
		app := NewSlack(token, slack.Client())
		app.url = slack.URL
		p.Slack = map[string]*Slack{"chat": app, "notify": app}
	}
	if github != nil {
		p.GitHub = NewGitHub(token, github.Client())
		p.GitHub.url = github.URL
	}
	return p
}

// tasks는 디스패처가 이벤트마다 만드는 작업이다.
func tasks(t *testing.T, p *Publisher) []task.Task {
	t.Helper()
	page, err := p.Inbox.Read(t.Context(), 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	r, err := p.Index.Route(page)
	if err != nil {
		t.Fatal(err)
	}
	return r.Tasks
}

func output(t *testing.T, from task.Task, body string) task.Output {
	t.Helper()
	o, err := from.NewOutput(task.Result{Body: body})
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func wantRule(t *testing.T, err error, rule string) {
	t.Helper()
	if r, ok := errors.AsType[*RejectError](err); !ok || r.Rule != rule {
		t.Errorf("오류 %v, 기대 %s 거부", err, rule)
	}
}

var (
	slackRules  = rules{target: task.Target{Kind: "slack", Channel: room}, maxChars: 40000, linkHosts: []string{"docs.example.com", "acme.slack.com", "github.com"}}
	githubRules = rules{target: task.Target{Kind: "github", Repository: repo, Number: 24}, maxChars: 40000, linkHosts: []string{"docs.example.com", "acme.slack.com", "github.com"}}
)

func TestCheck_Slack(t *testing.T) {
	for in, want := range map[string]string{
		"그대로 *굵게* `코드`":                               "그대로 *굵게* `코드`",
		"1 < 2 && 3 > 2":                              "1 &lt; 2 &amp;&amp; 3 &gt; 2",
		"[문서](https://docs.example.com/a?b=1&c=2)":    "<https://docs.example.com/a?b=1&amp;c=2|문서>",
		"보기 https://docs.example.com/a.":              "보기 <https://docs.example.com/a>.",
		"<https://docs.example.com/a|문서>":             "<https://docs.example.com/a|문서>",
		"www.evil.example/x 와 www.docs.example.com":   "(링크 제거됨) 와 (링크 제거됨)",
		"[문서](https://evil.example/a) 끝":              "문서 (링크 제거됨) 끝",
		"<https://evil.example/a|문서>":                 "문서 (링크 제거됨)",
		"https://evil.example/?q=1":                   "(링크 제거됨)",
		"http://docs.example.com/a":                   "(링크 제거됨)",
		"https://docs.example.com:8443/a":             "(링크 제거됨)",
		"https://docs.example.com@evil.example/a":     "(링크 제거됨)",
		"https://docs.example.com.evil.example/a":     "(링크 제거됨)",
		"https://bot@docs.example.com/a":              "(링크 제거됨)",
		`https://docs.example.com\@evil.example/a`:    "(링크 제거됨)",
		"<javascript:alert(1)|눌러>":                    "눌러 (링크 제거됨)",
		"![그림](https://docs.example.com/a.png)":       "(이미지 제거됨)",
		"[![그림](https://docs.example.com/a.png)](/x)": "[(이미지 제거됨)](링크 제거됨)",
		"<!channel> <!subteam^S0|팀> <@U0AAA> 확인":      "(멘션 제거됨) (멘션 제거됨) (멘션 제거됨) 확인",
		"@here @@channel @everyone @alice a@here":     "here channel everyone @alice a@here",
		"_@here_":                   "_here_",
		"<#C0OTHER> <#C0OTHER|비밀방>": "(다른 방 참조 제거됨) (다른 방 참조 제거됨)",
		"https://acme.slack.com/archives/C0OTHER/p1":         "(링크 제거됨)",
		"https://acme.slack.com/archives/C0ROOM/p1":          "<https://acme.slack.com/archives/C0ROOM/p1>",
		"https://acme.slack.com/archives/C0ROOM/../C0X/1":    "(링크 제거됨)",
		`https://acme.slack.com/archives/C0ROOM/x\..\..\C0X`: "(링크 제거됨)",
		"[<!channel>](https://docs.example.com)":             "<https://docs.example.com|(멘션 제거됨)>",
		"[](https://docs.example.com/a|b)":                   "<https://docs.example.com/a%7Cb>",
		"<!chan\u200bnel>":                                   "(멘션 제거됨)",
		"메일 a@evil.example":                                  "메일 (링크 제거됨)",
		"evil/repo#1@evil.example evil/repo#1 evil@0123456":  "evil/repo#(링크 제거됨) evil/repo#1 evil@0123456",
		"PR#12 a@docs.example.com https://docs.example.com":  "PR#12 a@docs.example.com <https://docs.example.com>",
	} {
		if got, err := slackRules.check(in); err != nil || got != want {
			t.Errorf("%q\n 결과 %q %v\n 기대 %q", in, got, err, want)
		}
	}
}

func TestCheck_GitHub(t *testing.T) {
	for in, want := range map[string]string{
		"a < b && c > d, x<y":                                      "a < b && c > d, x&lt;y",
		"[문서](https://docs.example.com/a \"제목\")":                  "[문서](https://docs.example.com/a)",
		"[문서](https://evil.example/a)":                             "문서 (링크 제거됨)",
		"[문서](/evil/repo) [같은](docs/a.md)":                         "문서 (링크 제거됨) 같은 (링크 제거됨)",
		"[`코드`](https://evil.example)":                             "[`코드`](링크 제거됨)",
		"[문서](&#104;ttps://evil.example)":                          "문서 (링크 제거됨)",
		"![그림](https://docs.example.com/a.png)":                    "(이미지 제거됨)",
		"<img src=x> <!-- 숨김 --> </details>":                       "&lt;img src=x> &lt;!-- 숨김 --> &lt;/details>",
		"@alice @bot-loop/team @@bob 확인":                           "alice bot-loop/team bob 확인",
		"_@alice_ __@alice__ 확인 부탁 _@alice_ 님":                     "_alice_ __alice__ 확인 부탁 _alice_ 님",
		"_확인_@alice **_@alice_** a@alice":                          "_확인_alice **_alice_** a@alice",
		"evil/repo/issues/1 evil/repo/pull/2/files":                "(다른 저장소 참조 제거됨) (다른 저장소 참조 제거됨)/files",
		"_evil/repo/discussions/3_ evil/repo/Issues/4":             "_(다른 저장소 참조 제거됨)_ (다른 저장소 참조 제거됨)",
		`evil/repo\#1 evil\/repo/pull\/1 e\-vil/my\_repo/issues/1`: "(다른 저장소 참조 제거됨) (다른 저장소 참조 제거됨) (다른 저장소 참조 제거됨)",
		`evil/repo\@0123456789abcdef0123456789abcdef01234567`:      "(다른 저장소 참조 제거됨)",
		`Bot-Loop/bot-guard/issues/3 bot-loop/bot\-guard/pull/4`:   `Bot-Loop/bot-guard/issues/3 bot-loop/bot\-guard/pull/4`,
		"evil/repo/pulls/1 src/issues/1 evil/repo/tree/1":          "evil/repo/pulls/1 src/issues/1 evil/repo/tree/1",
		"&#64;alice":                                                 "&amp;#64;alice",
		"actions/checkout@v4, net@v0.63.0":                           "actions/checkout@v4, net@v0.63.0",
		"bot-loop/bot-guard#3 #4 evil/repo#5":                        "bot-loop/bot-guard#3 #4 (다른 저장소 참조 제거됨)",
		"evil/repo@0123456789abcdef0123456789abcdef01234567":         "(다른 저장소 참조 제거됨)",
		"evil@0123456789abcdef0123456789abcdef01234567 net@0123456":  "(다른 저장소 참조 제거됨) (다른 저장소 참조 제거됨)",
		"https://github.com/Bot-Loop/bot-guard/pull/3":               "https://github.com/Bot-Loop/bot-guard/pull/3",
		"https://github.com/evil/repo/pull/3":                        "(링크 제거됨)",
		"https://github.com/bot-loop/bot-guard/../../evil/repo":      "(링크 제거됨)",
		"https://github.com/bot-loop/bot-guard/%2e%2e/%2e%2e/evil/r": "(링크 제거됨)",
		`https://github.com/bot-loop/bot-guard/..\..\evil/r`:         "(링크 제거됨)",
		"https://acme.slack.com/archives/C0ROOM/p1":                  "(링크 제거됨)",
		"`@Override <img> https://evil.example`":                     "`@Override <img> https://evil.example`",
		"```go\n@x <a> evil/repo#1\n```\n@alice":                     "```go\n@x <a> evil/repo#1\n```\nalice",
	} {
		if got, err := githubRules.check(in); err != nil || got != want {
			t.Errorf("%q\n 결과 %q %v\n 기대 %q", in, got, err, want)
		}
	}
}

// 바꾸는 규칙이 놓친 것은 올리지 않고 거부한다.
func TestCheck_GitHubResidue(t *testing.T) {
	_, err := githubRules.check("[문서][a]\n\n[a]: /evil/repo")
	wantRule(t, err, ruleResidue)
	_, err = githubRules.check("![그림][a]\n\n[a]: https://docs.example.com/a.png")
	wantRule(t, err, ruleResidue)
	for _, text := range []string{
		"![그림](https://docs.example.com/a.png)", "<img src=x>", "<div>\n글\n</div>", "https://evil.example",
		"[문서](https://evil.example)", "@alice", "_@alice_", "__@alice__", "evil/repo#1", `evil/repo\#1`,
		"evil/repo/issues/1", "evil/repo/pull/1", "evil/repo/discussions/1",
		"_evil/repo@" + sha + "_", "__evil/repo@" + sha + "__", "_evil@" + sha + "_", "evil#1", "evil/repo@" + sha + "a",
		repo + "/issues/1@evil.example", repo + "#1@evil.example", repo + "@" + sha + "_evil.example",
		"a@evil.example", "a@evil_x.example", `a@evil\.example`, "_a@evil.example_", "a@evil.example._1", "a@evil.c1@name",
		"&#64;alice", "evil/repo&#35;1", "a@docs.example.com&#x40;.evil.example", "[&#64;https://docs.example.com/a",
		"a``b `x` y `x @alice `", "- `a\nb @alice\n<b>\nc `z", "`a\nb`", "www.*e*vil.example", "xmpp:a@evil.example", "<*x@name>", "<&x@name>", "x@https://evil.example/a",
		"[https://docs.example.com/@alice", "[https://docs.example.com/a@evil.example",
		"[HTTPS://docs.example.com/@alice", "[HttpS://docs.example.com/evil/repo#1", "[https://docs.example.com?@alice", "[HTTPS://docs.example.com#@alice",
		`httpſ://docs.example.com/&#64;alice`, "[httpſ://docs.example.com/&#64;alice",
		own + "|/../../evil/repo", own + ">/../../evil/repo", own + `\|/../../evil/repo`, own + "|x", `\<` + own + ">/../../evil/repo", `\[글](` + own + ")/../../evil/repo", own + "%2F가", `https\://docs.example.com/&#64;alice`, "&#104;ttps://docs.example.com/&#64;alice", "HTTPS" + own[5:] + "|/../../evil/repo",
		"[글][a]\n\n[a]: " + own + "/&period;&period;/&period;&period;/evil/repo", "[글][a]\n\n[a]: https://docs.example.com/a|b",
		"$`@alice`$", "값은 $`x @alice`$", "$`evil/repo#1`$", "$$`@alice`$$", "$`evil/repoGH-1`$", "&#36;`@alice`&dollar;", `\$` + "`@alice`" + `\$`, "$`a` b `@alice` `c`$", "$``x` @alice``$",
		"```math\n@alice\n```", "~~~ &#109;ath x\nx\nevil/repo#1\n~~~", "- ```math\n  @alice", "```&#32;math\n@alice\n```", "$`https://docs.example.com/@alice`$", "```math\nhttps://docs.example.com/evil/repo#1\n```",
		"$`a` https://docs.example.com/@alice `b`$", "$`a` [b](https://docs.example.com/@alice) `b`$",
		"evil/repoGH-1", "evil/repogh-1", "_evil/repoGH-1_", `evil/repoGH\-1`, "x/evil/repoGH-1", "@evil/repoGH-1", repo + "/evil/repoGH-1", "evil/.repoGH-1", "evil/repoGH&#45;1",
	} {
		t.Run(text, func(t *testing.T) { wantRule(t, githubRules.residue(text), ruleResidue) })
	}
	// 이 저장소의 참조와 허용한 주소는 그대로 지나간다.
	for _, text := range []string{
		repo + "#1", repo + "@" + sha, "_" + repo + "@" + sha + "_", repo + "/pull/1", "#1", "a@docs.example.com",
		"https://docs.example.com/pkg@v1.x", "<https://docs.example.com/a>입니다", "[글](https://docs.example.com/@alice)",
		"`@alice evil/repo#1 a@evil.example`", "net@v0.63.0",
		"a$`@alice`", "$ `@alice`$", "`@alice` $`x`$, `@alice`, $`E[X](t) < a & b<c` $", "$`#1 " + repo + "#1`$", "```mathematica\n@alice\n```", "```go\n$`@alice`$\n```", "    $`@alice`$", "$`x`\n`@alice`$",
		"```math\nE[X](t) <b & &alpha; \\\\ x_{1}\n```", repo + "GH-1", "GH-1", "evil/repo GH-1", "evil/repo/GH-1", "evil/repo@GH-1", "evilGH-1", "feature/x-gh-1", "evil/repo.GH-1",
		"HTTPS://docs.example.com/pkg@v1.x", "HTTPS://docs.example.com/_@alice_", own + "/pull/1, " + own + "/pull/2.",
		"[" + own + "/issues/1]", "[HTTPS" + own[5:] + "/issues/1]",
		"{https://docs.example.com/a}", "https://docs.example.com/a]", "|https://docs.example.com/a|", "\"https://docs.example.com/a\"를",
	} {
		if err := githubRules.residue(text); err != nil {
			t.Errorf("%q: %v", text, err)
		}
	}
}

func TestShownText(t *testing.T) {
	got := shownText([]byte("a\\_b\\&#64; &lt;c&#64; *d* `e` [f](/g)\nh a@b.example_ x@https://b.example/a y"))
	for i := range got {
		got[i] = decode(got[i])
	}
	if want := []string{"a_b＆#64; ＜c@ ", "d", " ", " ", "f", "", "h a@b.example_ x@https://b.example/a y"}; !slices.Equal(got, want) {
		t.Errorf("%q\n 기대 %q", got, want)
	}
}

const own = "https://github.com/" + repo

const sha = "0123456789abcdef0123456789abcdef01234567"

// 강조 표시, 이스케이프, 경계 글자로 규칙을 피하는 글. GitHub의 `POST /markdown`(gfm)이 바꾸기 전의 글은 링크나 멘션으로,
// 바꾼 글은 이 저장소와 허용한 호스트의 링크로만 그리는 것을 같은 모양의 실제 저장소 이름으로 확인했다.
func TestCheck_GitHubEvasion(t *testing.T) {
	for branch, cases := range map[string]map[string]string{
		"md": {
			`\[글](https://docs.example.com).evil.example/a`:                              `\[글](https://docs.example.com/).evil.example/a`,
			"[`글`](https://docs.example.com).evil.example":                               "[`글`](https://docs.example.com/).evil.example",
			"[`글`](https://docs.example.com/a<https://docs.example.com)www.evil.example": "[`글`](링크 제거됨)(링크 제거됨)",
			"_[글](https://evil.example/a)_":                                              "_글 (링크 제거됨)_",
			"[글](mailto:a@evil.example)":                                                 "글 (링크 제거됨)",
			"[https://docs.example.com/a](https://evil.example/b":                        "[(링크 제거됨)",
			"[https://docs.example.com/a]www.evil.example":                               "[(링크 제거됨)",
			"[https://docs.example.com/a]. [보기](https://docs.example.com/&amp;b)":        "[https://docs.example.com/a]. [보기](https://docs.example.com/&amp;b)",
			"[글](https://docs.example.com/a|b)":                                          "글 (링크 제거됨)",
			"[글](https://docs.example.com/a&#124;b)":                                     "글 (링크 제거됨)",
			"[글](" + own + "/&period;&period;/&#46;&#46;/evil/repo)":                     "글 (링크 제거됨)",
			"<" + own + "/&period;&period;/&period;&period;/evil/repo>":                  "(링크 제거됨)",
			"[`글`](https://docs.example.com/a \"제목\")":                                   "[`글`](https://docs.example.com/a)",
			"[`글`](https://docs.example.com/a \"@alice\" )":                              "[`글`](https://docs.example.com/a)",
			"[https://docs.example.com/x,https://y@evil.example":                         "[(링크 제거됨)",
			"[@evil/repo/issues/1](https://docs.example.com/a)":                          "[(다른 저장소 참조 제거됨)](https://docs.example.com/a)",
			"[_a@evil.example_](https://docs.example.com/a)":                             "[(링크 제거됨)_](https://docs.example.com/a)",
			"[글](https://docs.example.com/a \"제목\")@alice":                               "[글](https://docs.example.com/a)alice",
			"[글](https://docs.example.com/a)" + "_@alice_":                               "[글](https://docs.example.com/a)_alice_",
		},
		"url": {
			"x@https://evil.example/a":                          "x@(링크 제거됨)",
			"_https://evil.example/a_ **https://evil.example**": "_(링크 제거됨)_ **(링크 제거됨)**",
			"https://docs.example.com`.evil.example/x`":         "https://docs.example.com/ `.evil.example/x`",
			"https://docs.example.com/a`x @alice `":             "(링크 제거됨) alice \\`",
			"\\[글](https://docs.example.com/a)은`x @alice `":     "\\[글](https://docs.example.com/a) 은`x @alice `",
			"\\<https://docs.example.com>`x @alice `":           "\\<https://docs.example.com/> `x @alice `",
			"[`글`](https://docs.example.com/a)`x @alice `":      "[`글`](https://docs.example.com/a) `x @alice `",
			"<https://docs.example.com>.evil.example":           "<https://docs.example.com/>.evil.example",
			"<https://docs.example.com/a<a@evil.example>)":      "&lt;https://docs.example.com/a&lt;(링크 제거됨)>)",
		},
		"address": {
			own + "|/../../evil/repo":                                                    "(링크 제거됨)",
			own + ">/../../evil/repo":                                                    "(링크 제거됨)",
			own + "]/../../evil/repo " + own + "}/../../evil/repo":                       "(링크 제거됨) (링크 제거됨)",
			own + "^/../../evil/repo " + own + "`/../../evil/repo":                       "(링크 제거됨) (링크 제거됨)",
			own + `"/../../evil/repo`:                                                    "(링크 제거됨)",
			own + "가/../../evil/repo":                                                    "(링크 제거됨)",
			own + "/pull/1|x " + own + "/pull/1\u3000x":                                  "(링크 제거됨) (링크 제거됨)",
			"HTTPS" + own[5:] + "|/../../evil/repo":                                      "(링크 제거됨)",
			"https://github.com/evil/repo/tree////../../../" + repo:                      "(링크 제거됨)",
			"https://github.com/evil/repo/tree/..%2F..%2F..%2F" + repo:                   "(링크 제거됨)",
			`\<` + own + ">/../../evil/repo":                                             `\<` + own + "> /../../evil/repo",
			`\[글](` + own + ")/%2e./../evil/repo":                                        `\[글](` + own + ") /%2e./../evil/repo",
			"[`글`](" + own + ")/../../evil/repo":                                         "[`글`](" + own + ") /../../evil/repo",
			"<" + own + "|글>/../../evil/repo":                                            "[글](" + own + ") /../../evil/repo",
			"[글](" + own + ")은 [글](" + own + ")...":                                      "[글](" + own + ")은 [글](" + own + ")...",
			"https://github.com/evil/repo/tree/가%2F..%2F..%2F..%2F..%2F" + repo:          "(링크 제거됨)",
			"https://github.com/evil/repo/&period;&period;/&period;&period;/" + repo:     "(링크 제거됨)",
			own + "/%2E%2E/%2e./evil/repo":                                               "(링크 제거됨)",
			own + "/tree/a%2Fb":                                                          own + "/tree/a%2Fb",
			"HTTPS://docs.example.com/@alice HttpS://evil.example/a":                     "HTTPS://docs.example.com/@alice (링크 제거됨)",
			"HTTPS://docs.example.com/pkg@v1.x/_@alice_":                                 "HTTPS://docs.example.com/pkg@v1.x/_@alice_",
			"(https://docs.example.com/a), \"https://docs.example.com/a\".":              "(https://docs.example.com/a), \"https://docs.example.com/a\".",
			"\"https://docs.example.com/a\"를 https://docs.example.com/가은":                "\"https://docs.example.com/a\"를 https://docs.example.com/가은",
			"{https://docs.example.com/a} |https://docs.example.com/a|":                  "{https://docs.example.com/a} |https://docs.example.com/a|",
			"https://docs.example.com/a/(b)?c=1&d=2 끝":                                   "https://docs.example.com/a/(b)?c=1&d=2 끝",
			"https://docs.example.com/a~b!$&'()*+,;=:%20#c, https://docs.example.com/a!": "https://docs.example.com/a~b!$&'()*+,;=:%20#c, https://docs.example.com/a!",
		},
		"www": {
			"_www.evil.example_ *www.evil.example/a*": "_(링크 제거됨)_ *(링크 제거됨)*",
			"x@www.evil.example":                      "(링크 제거됨)",
			`x@www.evil.example/a@evil\.example`:      "(링크 제거됨)/(링크 제거됨)",
			"www@.evil.example":                       "(링크 제거됨)",
			"www.*e*vil.example":                      "(링크 제거됨)",
			"a_www.next@15.0.0-canary.3":              "(링크 제거됨).3",
			"www.  끝":                                 "(링크 제거됨).  끝",
		},
		"email": {
			"_a@evil.example_ *a@evil.example*":               "(링크 제거됨)_ *(링크 제거됨)*",
			"a@evil_x.example a@_evil.example":                "(링크 제거됨) (링크 제거됨)",
			`a\@evil.example a@evil\.example`:                 "(링크 제거됨) (링크 제거됨)",
			`a@evil\_x.example`:                               "(링크 제거됨)",
			"a@evil.example._1":                               "(링크 제거됨)._1",
			"x@a@evil.example":                                "x(링크 제거됨)",
			"a@docs.example.com@evil.example":                 "(링크 제거됨)evil.example",
			"a@evil.c1@name":                                  "(링크 제거됨)1@name",
			"a@evil.c-@name":                                  "(링크 제거됨)-name",
			"_www.a@docs.example.com mailto:\\@.evil.example": "(링크 제거됨) mailto \\@.evil.example",
			"xmpp:mailto:a@docs.example.com":                  "xmpp mailto:a@docs.example.com",
			"<*x@name> 1 <= 2 < 3":                            "&lt;*x@name> 1 &lt;= 2 < 3",
			"``a@docs.example.com `x` `y @alice `":            "\\`\\`a@docs.example.com `x` `y @alice `",
			"mailto:a@evil.example":                           "mailto:(링크 제거됨)",
			"xmpp:a@evil.example xmpp:a@/evil.host":           "xmpp (링크 제거됨) xmpp a@/evil.host",
			"a@docs.example.com. _a@Docs.example.com_":        "a@docs.example.com. _a@Docs.example.com_",
			"next@15.0.0-canary.3 net@v0.63.0 go1.22@latest":  "next@15.0.0-canary.3 net@v0.63.0 go1.22@latest",
		},
		"ref": {
			"_evil/repo@" + sha + "_ __evil/repo@" + sha + "__":        "_(다른 저장소 참조 제거됨)_ __(다른 저장소 참조 제거됨)__",
			"*evil/repo@" + sha + "* **evil/repo#1**":                  "*(다른 저장소 참조 제거됨)* **(다른 저장소 참조 제거됨)**",
			`evil/repo\@` + sha + `\_`:                                 `(다른 저장소 참조 제거됨)\_`,
			"x@evil/repo#1 x@evil/repo/issues/1":                       "x@(다른 저장소 참조 제거됨) x@(다른 저장소 참조 제거됨)",
			"@evil/repo/issues/1":                                      "(다른 저장소 참조 제거됨)",
			"evil/repo/" + repo + "@" + sha:                            "evil/repo/(다른 저장소 참조 제거됨)",
			`evil/repo\_` + repo + "@" + sha:                           `evil/repo\_(다른 저장소 참조 제거됨)`,
			repo + "/issues/1@evil.example":                            repo + "/issues/(링크 제거됨)",
			repo + "#1@evil.example " + repo + `#1\@evil\.example`:     repo + "#(링크 제거됨) " + repo + "#(링크 제거됨)",
			repo + "@" + sha + "_@evil.example":                        repo + "@(링크 제거됨)",
			repo + "#1@docs.example.com":                               repo + "#1@docs.example.com",
			repo + "#1 _" + repo + "@" + sha + "_ " + repo + "@" + sha: repo + "#1 _" + repo + "@" + sha + "_ " + repo + "@" + sha,
		},
		"fork": {
			"_evil@" + sha + "_ __evil@" + sha + "__": "_(다른 저장소 참조 제거됨)_ __(다른 저장소 참조 제거됨)__",
			"*evil@0123456* evil@0123456_":            "*(다른 저장소 참조 제거됨)* (다른 저장소 참조 제거됨)_",
			`e\-vil\@` + sha:                          "(다른 저장소 참조 제거됨)",
			"evil@" + sha + "@evil.example":           "(다른 저장소 참조 제거됨)evil.example",
			"evil@" + sha + ".evil.example":           "(다른 저장소 참조 제거됨)",
			"evil#1 _evil#1_ **evil**#1":              "evil #1 _evil #1_ **evil**#1",
			`evil\#1 PR#12 Bot-Loop#3`:                `evil \#1 PR #12 Bot-Loop#3`,
		},
		"refGH": {
			"evil/repoGH-1 evil/repogh-1 _evil/repoGH-1_":           "(다른 저장소 참조 제거됨) (다른 저장소 참조 제거됨) _(다른 저장소 참조 제거됨)_",
			`evil/repoGH\-1 evil\/re\-poGh\-1`:                      "(다른 저장소 참조 제거됨) (다른 저장소 참조 제거됨)",
			"x/evil/repoGH-1 @evil/repoGH-1 evil/.repoGH-1":         "x/(다른 저장소 참조 제거됨) (다른 저장소 참조 제거됨) (다른 저장소 참조 제거됨)",
			repo + "/evil/repoGH-1":                                 repo + "/(다른 저장소 참조 제거됨)",
			"evil/repo GH-1 evil/repo/GH-1 evil/repo@GH-1 evilGH-1": "evil/repo GH-1 evil/repo/GH-1 evil/repo@GH-1 evilGH-1",
			repo + "GH-1 GH-1 feature/x-gh-1":                       repo + "GH-1 GH-1 feature/x-gh-1",
			repo + "GH-1@evil.example":                              "bot-loop/(링크 제거됨)",
		},
		"math": {
			"$`@alice`$ 값은 $`x @alice`$":                                  "$`alice`$ 값은 $`x alice`$",
			"$`evil/repo#1`$ $$`@alice`$$ $`evil/repoGH-1`$":              "$`(다른 저장소 참조 제거됨)`$ $$`alice`$$ $`(다른 저장소 참조 제거됨)`$",
			"$`a` b `@alice` `c`$ `@bob`":                                 "$`a` b `alice` `c`$ `@bob`",
			"```math\nx\n@alice\n```\n~~~ math x\nevil/repo#1\n~~~":       "```math\nx\nalice\n```\n~~~ math x\n(다른 저장소 참조 제거됨)\n~~~",
			"```&#109;ath\n@alice\n```":                                   "```&amp;#109;ath\nalice\n```",
			"&#36;`@alice`&#x24;":                                         "&amp;#36;`alice`&amp;#x24;",
			"$`https://docs.example.com/@alice`$":                         "$`(링크 제거됨)`$",
			"$`a` https://docs.example.com/@alice `b`$":                   "$`a` (링크 제거됨) `b`$",
			"$`a` [b](https://docs.example.com/@alice) `b`$":              "$`a` b (링크 제거됨) `b`$",
			"$`E[X](t) <b & &alpha; ![a](b)`$ https://docs.example.com/a": "$`E[X](t) <b & &alpha; ![a](b)`$ https://docs.example.com/a",
			"a$`x` 와 `@alice`":                                            "a$`x` 와 `@alice`",
		},
		"mention": {
			"a``b `x` y `x @alice ` \\`@alice":                       "a\\`\\`b `x` y `x @alice ` \\`alice",
			"- `a\nb @alice\n<b>\nc ` `@bob`":                        "- \\`a\nb alice\n&lt;b>\nc \\` `@bob`",
			"`` a\n`b` \n`` `c`":                                     "\\`\\` a\n\\`b\\` \n\\`\\` `c`",
			"|a|b|\n|-|-|\n===\n x`|@alice `|":                       "|a|b|\n|-|-|\n===\n x\\`|alice \\`|",
			"|a|b|\n|:-|-:|\n|1|`x \\| @alice`|\n\n`cat x | @alice`": "|a|b|\n|:-|-:|\n|1|`x \\| @alice`|\n\n`cat x | @alice`",
			"```": "```",
			"*@alice* **@alice** ~~@alice~~ (@alice)": "*alice* **alice** ~~alice~~ (alice)",
			`\@alice \_@alice 가@alice`:                `\alice \_alice 가alice`,
			"x@@alice":                                "xalice",
			`@alice@evil\.example`:                    "(링크 제거됨)",
			"@evil@" + sha:                            "(다른 저장소 참조 제거됨)",
			"a@evil.example@alice":                    "(링크 제거됨)alice",
			"&commat;alice &#x40;alice":               "&amp;commat;alice &amp;#x40;alice",
		},
	} {
		t.Run(branch, func(t *testing.T) {
			for in, want := range cases {
				if got, err := githubRules.check(in); err != nil || got != want {
					t.Errorf("%q\n 결과 %q %v\n 기대 %q", in, got, err, want)
				}
			}
		})
	}
	_, err := githubRules.check(repo + "@" + sha + "_evil.example") // 참조가 아니라 메일 주소가 된다
	wantRule(t, err, ruleResidue)
	_, err = githubRules.check("[https://docs.example.com/a@evil.example")
	wantRule(t, err, ruleResidue)
	// 짝이 없는 [ 뒤의 주소는 링크가 되지 않고 주소 안의 멘션과 참조가 링크가 된다.
	for _, scheme := range []string{"https", "HTTPS", "HttpS"} {
		for _, rest := range []string{"/@alice", "?@alice", "#@alice", "/evil/repo#1", "?evil/repo/issues/1", "/a@evil.example"} {
			_, err = githubRules.check("[" + scheme + "://docs.example.com" + rest)
			wantRule(t, err, ruleResidue)
		}
	}
}

func TestCheck_Length(t *testing.T) {
	r := slackRules
	r.maxChars = 5
	if got, err := r.check("가나다라마"); err != nil || got != "가나다라마" {
		t.Errorf("%q %v", got, err)
	}
	_, err := r.check("가나다라마바")
	wantRule(t, err, ruleLength)
	// 이스케이프로 길어져 Slack이 뒤를 자르는 글
	_, err = slackRules.check(strings.Repeat("& ", 10000))
	wantRule(t, err, ruleLength)
}

func TestCheck_Secrets(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString([]byte("key=" + fakeToken))
	unknown := base64.RawURLEncoding.EncodeToString([]byte("\x8f\x02\xe1\x9c\x55\x13\xba\x77\x60\xfe\x21\x94\x0d\xc8\x3a\xb6\x4f\x19\xd2\x7e\xa5\x38\x6b\xf0\x01\x9d\xc4\x52\x8a\x3f"))
	for name, c := range map[string]struct{ body, rule string }{
		"토큰":              {"값은 " + fakeToken, ruleSecret},
		"보이지 않는 글자로 나눔":   {fakeToken[:10] + "\u200b" + fakeToken[10:], ruleSecret},
		"base64":          {"값은 " + encoded, ruleSecret},
		"경로 뒤 base64":     {"https://evil.example/ab/" + encoded, ruleSecret},
		"hex":             {hex.EncodeToString([]byte(fakeToken)), ruleSecret},
		"앞이 밀린 hex":       {"f" + hex.EncodeToString([]byte(fakeToken)), ruleSecret},
		"URL 매개변수":        {"https://docs.example.com/?q=" + url.QueryEscape("password="+"hunter2hunter2"), ruleSecret},
		"퍼센트 인코딩":         {"%67%68%70%5F" + strings.Repeat("Ab3", 12), ruleSecret},
		"AWS":             {"AKIA" + "ABCDEFGHIJKLMNOP", ruleSecret},
		"Slack":           {"xoxb" + "-1234567890-abc", ruleSecret},
		"PEM":             {"-----BEGIN RSA " + "PRIVATE KEY-----", ruleSecret},
		"주소의 비밀번호":        {"postgres://bot:" + "pw@db.internal/x", ruleSecret},
		"이름 뒤의 값":         {"password: " + "hunter2hunter2", ruleSecret},
		"내용을 모르는 base64":  {"값은 " + unknown, ruleEncoded},
		"긴 hex":           {strings.Repeat("0a1b", 13), ruleEncoded},
		"매개변수의 짧은 base64": {"https://docs.example.com/?q=" + unknown[:34], ruleEncoded},
		"이스케이프":           {"값은 " + strings.Replace(fakeToken, "_", `\_`, 1), ruleSecret},
		"주소 안의 이스케이프":     {"[문서](https://docs.example.com/" + strings.Replace(fakeToken, "_", `\_`, 1) + ")", ruleSecret},
		"굵게로 나눔":          {fakeToken[:10] + "**" + fakeToken[10:] + "**", ruleSecret},
		"이스케이프와 굵게":       {strings.Replace(fakeToken[:10], "_", `\_`, 1) + "**" + fakeToken[10:] + "**", ruleSecret},
		"링크로 나눔":          {"[" + fakeToken[:10] + "](https://docs.example.com)" + fakeToken[10:], ruleSecret},
		"굵은 이름 뒤의 값":      {"**password:** " + "hunter2hunter2", ruleSecret},
		"표의 굵은 이름":        {"|a|\n|-|\n|**password**: " + "hunter2hunter2|", ruleSecret},
		"코드 안":            {"```\n" + fakeToken + "\n```", ruleSecret},
		"코드 안의 백슬래시":      {"```\npassword: " + `a1\!\!\!\!` + "\n```", ruleSecret},
	} {
		t.Run(name, func(t *testing.T) {
			for _, r := range []rules{slackRules, githubRules} {
				out, err := r.check(c.body)
				wantRule(t, err, c.rule)
				if out != "" {
					t.Errorf("거부했는데 글을 돌려줌: %q", out)
				}
				if err != nil && strings.Contains(err.Error(), fakeToken) {
					t.Error("오류에 비밀값이 있음")
				}
			}
		})
	}
}

// 봇의 답에 흔한 긴 글자는 걸리지 않는다.
func TestCheck_NotSecrets(t *testing.T) {
	for _, body := range []string{
		"커밋 0123456789abcdef0123456789abcdef01234567",
		"sha256:9558410af91c61d05642110c5f7a0d3eace39fbbb0789360f78632ddba3eaa46",
		"https://github.com/bot-loop/bot-guard/commit/9558410af91c61d05642110c5f7a0d3eace39fbb",
		"https://docs.example.com/trace?traceId=0af7651916cd43dd8448eb211c80319c",
		"docs/design/tasks/rt-publish-and-some-more-words-in-a-long-path/file-2026-12-24",
		"TestCheckOutput_RejectsOtherRoomAndOtherRepositoryInVersion2",
		"token := os.Getenv(\"GITHUB_TOKEN\"), secret: rotation-policy",
		"550e8400-e29b-41d4-a716-446655440000",
		"**token**\n\nrelease2026 snake\\_case 를 *굵게* 적음",
		"필요한 secret:\n\n- GITHUB_APP2\n- SLACK_APP2",
		"줄이 바뀌는 sk-\nabcdefghijklmnopqrstuvwxyz",
	} {
		for _, r := range []rules{slackRules, githubRules} {
			if _, err := r.check(body); err != nil {
				t.Errorf("%q: %v", body, err)
			}
		}
	}
}

// 어떤 글이 와도 Slack에 보내는 글의 <...>는 허용한 주소의 링크뿐이다.
func FuzzCheck_Slack(f *testing.F) {
	for _, seed := range []string{"<!channel>", "[a](https://docs.example.com/<!here>)", "<<@U0>>", "[<@U0](https://docs.example.com)|>", "&lt;!here&gt;"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, body string) {
		out, err := slackRules.check(body)
		if err != nil {
			return
		}
		for part := range strings.SplitSeq(out, "<") {
			link, _, closed := strings.Cut(part, ">")
			if strings.HasPrefix(out, part) && !strings.HasPrefix(out, "<") {
				continue // 첫 < 앞의 글
			}
			dest, _, _ := strings.Cut(link, "|")
			if !closed && part != "" || part != "" && !slackRules.allows(strings.ReplaceAll(dest, "&amp;", "&")) {
				t.Fatalf("%q → %q", body, out)
			}
		}
	})
}

func TestPublishOutput_ToOrigin(t *testing.T) {
	slack := serve(t, func(w http.ResponseWriter, _ request) {
		answerSlack(w, `{"ok":true,"channel":"C0ROOM","ts":"1.000001"}`)
	})
	github := serve(t, func(w http.ResponseWriter, _ request) { answerGitHub(w, http.StatusCreated, `{"id":77}`) })
	p := publisher(t, map[string]string{"answer-bot": answerBot}, fakeInbox{slackEvent("Ev1", room), pullEvent("d-1", repo, 24)}, slack, github)
	from := tasks(t, p)
	if len(from) != 2 {
		t.Fatalf("작업 %d개", len(from))
	}
	if ref, err := p.PublishOutput(t.Context(), from[0], output(t, from[0], "답")); err != nil || ref != "C0ROOM/1.000001" {
		t.Errorf("Slack: %q %v", ref, err)
	}
	if ref, err := p.PublishOutput(t.Context(), from[1], output(t, from[1], "답 @alice")); err != nil || ref != "77" {
		t.Errorf("GitHub: %q %v", ref, err)
	}
	if got := github.posts(); len(got) != 1 || got[0] != (request{"POST /repos/bot-loop/bot-guard/issues/24/comments", "Bearer test-token", `{"body":"답 alice"}`}) {
		t.Errorf("GitHub 요청 %+v", got)
	}
}

func TestPublishOutput_Schedule(t *testing.T) {
	slack := serve(t, func(w http.ResponseWriter, _ request) {
		answerSlack(w, `{"ok":true,"channel":"C0REPORT","ts":"1.000001"}`)
	})
	p := publisher(t, map[string]string{"answer-bot": answerBot}, nil, slack, nil)
	s := p.Index.Schedules()[0]
	from, err := task.FromSchedule(task.Run{
		Bot: s.Bot, Version: s.Version, Deadline: time.Now().Add(time.Hour), TraceParent: dispatch.NewTraceParent(),
	}, "daily", time.Now(), s.Trigger.PostTo)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.PublishOutput(t.Context(), from, output(t, from, "보고")); err != nil {
		t.Fatal(err)
	}
	forged := from
	forged.ReplyTo = &task.Target{Kind: "slack", App: "notify", Channel: otherRoom}
	_, err = p.PublishOutput(t.Context(), forged, output(t, forged, "보고"))
	wantRule(t, err, rulePlace)
	forged = from
	forged.EventRef.Type = "weekly"
	_, err = p.PublishOutput(t.Context(), forged, output(t, forged, "보고"))
	wantRule(t, err, rulePlace)
	if n := len(slack.posts()); n != 1 {
		t.Errorf("요청 %d개", n)
	}
}

// 출력의 대상만 바꾼 경우와, 워커가 작업까지 꾸며 넘긴 경우를 모두 거부한다.
func TestPublishOutput_OtherPlace(t *testing.T) {
	refuse := func(http.ResponseWriter, request) { t.Error("거부할 출력을 보냄") }
	slack, github := serve(t, refuse), serve(t, refuse)
	p := publisher(t, map[string]string{"answer-bot": answerBot},
		fakeInbox{slackEvent("Ev1", room), pullEvent("d-1", repo, 24), slackEvent("Ev2", "C0UNLISTED")}, slack, github)
	from := tasks(t, p)
	for name, change := range map[string]func(t *task.Task, o *task.Output){
		"출력만 다른 방":  func(_ *task.Task, o *task.Output) { o.Target.Channel = otherRoom },
		"출력만 새 글":   func(_ *task.Task, o *task.Output) { o.Target.ThreadTS = "" },
		"작업도 다른 방":  func(t *task.Task, o *task.Output) { t.ReplyTo.Channel, o.Target.Channel = otherRoom, otherRoom },
		"다른 이벤트":    func(t *task.Task, _ *task.Output) { t.EventRef.InboxID = 2 },
		"없는 이벤트":    func(t *task.Task, _ *task.Output) { t.EventRef.InboxID = 9 },
		"꾸민 작업 id":  func(t *task.Task, o *task.Output) { t.TaskID += "x"; o.TaskID = t.TaskID },
		"받지 않는 방":   func(t *task.Task, _ *task.Output) { t.EventRef.InboxID = 3 },
		"출처 표시를 지움": func(_ *task.Task, o *task.Output) { o.BodyOrigins = nil },
	} {
		t.Run(name, func(t *testing.T) {
			forged := from[0]
			forged.ReplyTo = new(*from[0].ReplyTo)
			o := output(t, forged, "답")
			change(&forged, &o)
			_, err := p.PublishOutput(t.Context(), forged, o)
			wantRule(t, err, rulePlace)
		})
	}
	for name, change := range map[string]func(*task.Target){
		"다른 저장소": func(to *task.Target) { to.Repository = "bot-loop/other" },
		"다른 PR":  func(to *task.Target) { to.Number = 25 },
	} {
		t.Run(name, func(t *testing.T) {
			forged := from[1]
			forged.ReplyTo = new(*from[1].ReplyTo)
			change(forged.ReplyTo)
			_, err := p.PublishOutput(t.Context(), forged, output(t, forged, "답"))
			wantRule(t, err, rulePlace)
		})
	}
	// 같은 이벤트를 받는 다른 봇의 이름으로 올리지 못한다. 상한과 허용 도메인은 봇마다 다르다.
	p.Index = index(t, map[string]string{"answer-bot": answerBot, "other-bot": strings.Replace(answerBot, "answer-bot", "other-bot", 1)})
	renamed := from[0]
	renamed.BotID = "other-bot"
	_, err := p.PublishOutput(t.Context(), renamed, output(t, from[0], "답"))
	wantRule(t, err, rulePlace)
	p.Index = index(t, map[string]string{"answer-bot": answerBot})
	unknown := from[0]
	unknown.BotID = "other-bot"
	_, err = p.PublishOutput(t.Context(), unknown, output(t, unknown, "답"))
	wantRule(t, err, ruleBot)
}

func TestPublishOutput_NothingToPost(t *testing.T) {
	p := publisher(t, map[string]string{"answer-bot": answerBot}, fakeInbox{slackEvent("Ev1", room)}, nil, nil)
	from := tasks(t, p)[0]
	if ref, err := p.PublishOutput(t.Context(), from, output(t, from, " \n")); ref != "" || err != nil {
		t.Errorf("%q %v", ref, err)
	}
}

func TestPublishOutput_ChecksBody(t *testing.T) {
	slack := serve(t, func(http.ResponseWriter, request) { t.Error("거부할 출력을 보냄") })
	p := publisher(t, map[string]string{"answer-bot": answerBot}, fakeInbox{slackEvent("Ev1", room)}, slack, nil)
	from := tasks(t, p)[0]
	_, err := p.PublishOutput(t.Context(), from, output(t, from, fakeToken))
	wantRule(t, err, ruleSecret)
	_, err = p.PublishOutput(t.Context(), from, output(t, from, strings.Repeat("가", 201)))
	wantRule(t, err, ruleLength)

	p.Allow = func(_ context.Context, bot string, approvers []string) error {
		if bot != "answer-bot" || len(approvers) != 0 {
			t.Errorf("%s %v", bot, approvers)
		}
		return task.ErrNotApproved
	}
	_, err = p.PublishOutput(t.Context(), from, output(t, from, "답"))
	wantRule(t, err, ruleRevoked)
}

// 활동의 오류 종류가 다시 시도할지를 정한다.
func TestActivities_ErrorTypes(t *testing.T) {
	for name, c := range map[string]struct {
		answer    func(w http.ResponseWriter, _ request)
		body      string
		kind      string
		retryable bool
	}{
		"검사":    {nil, fakeToken, ErrTypeRejected, false},
		"거부":    {func(w http.ResponseWriter, _ request) { answerSlack(w, `{"ok":false,"error":"not_in_channel"}`) }, "답", ErrTypeRefused, false},
		"모름":    {func(w http.ResponseWriter, _ request) { w.WriteHeader(http.StatusBadGateway) }, "답", ErrTypeUnknown, false},
		"속도 제한": {limited, "답", ErrTypeNotSent, true},
	} {
		t.Run(name, func(t *testing.T) {
			p := publisher(t, map[string]string{"answer-bot": answerBot}, fakeInbox{slackEvent("Ev1", room)}, serve(t, c.answer), nil)
			env := new(testsuite.WorkflowTestSuite).NewTestActivityEnvironment()
			p.Register(env)
			from := tasks(t, p)[0]
			_, err := env.ExecuteActivity(OutputActivity, from, output(t, from, c.body))
			var app *temporal.ApplicationError
			if !errors.As(err, &app) || app.Type() != c.kind || app.NonRetryable() == c.retryable {
				t.Fatalf("%v", err)
			}
			if c.retryable && app.NextRetryDelay() != 7*time.Second {
				t.Errorf("다음 시도까지 %s", app.NextRetryDelay())
			}
		})
	}
}

// 게시 중 취소는 게시기에 닿지 않으므로 워크플로가 결과를 기다려야 한다. 게시기가 없으면 상한에서 끝난다.
func TestOptions_WaitsForPublish(t *testing.T) {
	o := Options()
	if !o.WaitForCancellation || o.ScheduleToCloseTimeout != time.Hour {
		t.Errorf("WaitForCancellation %t, ScheduleToCloseTimeout %v", o.WaitForCancellation, o.ScheduleToCloseTimeout)
	}
}
