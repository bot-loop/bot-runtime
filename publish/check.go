// Package publish는 검사를 통과한 워커 출력과 승인된 리뷰를 Slack과 GitHub에 한 번만 올리는 Temporal 활동이다.
// 모델을 부르지 않는다. 계약은 docs/design/tasks/rt-publish.md.
package publish

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/bot-loop/bot-approval/signature"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/bot-loop/bot-runtime/dispatch"
	"github.com/bot-loop/bot-runtime/inbox"
	"github.com/bot-loop/bot-runtime/task"
)

// TaskQueue는 게시기만 받는 큐다. 봇 정의에서는 이 이름이 나오지 않는다.
const TaskQueue = "publisher"

// 워크플로가 부르는 활동 이름.
const (
	OutputActivity   = "publish.output"
	ApprovedActivity = "publish.approved"
)

// 활동이 돌려주는 ApplicationError의 종류. ErrTypeNotSent와 ErrTypeUnavailable만 다시 시도한다.
const (
	ErrTypeRejected    = "publish_rejected"    // 검사에 걸림
	ErrTypeRefused     = "publish_refused"     // Slack이나 GitHub이 거부했고 다시 해도 같음
	ErrTypeUnknown     = "publish_unknown"     // 올라갔는지 알 수 없음. 다시 보내지 않는다
	ErrTypeNotSent     = "publish_not_sent"    // 보내지 못한 것이 확실함. 속도 제한도 여기에 든다
	ErrTypeReadback    = "publish_readback"    // 올린 리뷰가 보낸 것과 다름
	ErrTypeUnavailable = "publish_unavailable" // DB나 GitHub 읽기 실패
)

// RejectError는 검사에 걸린 게시다. 다시 해도 결과가 같다. Detail에는 본문의 값을 넣지 않는다.
type RejectError struct{ Rule, Detail string }

func (e *RejectError) Error() string { return "publish: " + e.Rule + ": " + e.Detail }

// RejectError.Rule 값.
const (
	ruleBot        = "bot"        // 켜진 정의가 없거나 정의가 허용하지 않는 동작
	rulePlace      = "place"      // 이벤트나 예약이 정한 자리와 다름
	ruleRevoked    = "revoked"    // 무승인 동작 권한이 회수됨
	ruleApproval   = "approval"   // 승인 문서를 쓸 수 없음
	ruleAttachment = "attachment" // 첨부가 승인 문서와 다르거나 형식이 틀림
	ruleSecret     = "secret"     // 비밀값
	ruleEncoded    = "encoded"    // 인코딩된 긴 문자열
	ruleLength     = "length"
	ruleResidue    = "residue" // 지운 뒤에도 링크, 이미지, 멘션이 남음
)

func reject(rule, format string, args ...any) error {
	return &RejectError{rule, fmt.Sprintf(format, args...)}
}

type events interface {
	Read(ctx context.Context, after int64, limit int) (inbox.Page, error)
}

// Publisher는 게시 활동이다. 공개 필드는 모두 필수다.
type Publisher struct {
	Index    *dispatch.Index
	Inbox    events // *inbox.Store
	Once     ledger // *Once
	Slack    map[string]*Slack
	GitHub   *GitHub
	Verifier *signature.Verifier
	// Allow는 (*dispatch.Blocks).CheckApproval이다.
	Allow func(ctx context.Context, botID string, approvers []string) error

	now func() time.Time // nil이면 time.Now
}

// Receipt는 게시 결과다. Ref가 비면 게시할 글이나 자리가 없어 아무것도 올리지 않은 것이다.
type Receipt struct {
	Ref string `json:"ref"`
}

// Register는 활동을 워커에 등록한다.
func (p *Publisher) Register(w worker.ActivityRegistry) {
	w.RegisterActivityWithOptions(func(ctx context.Context, t task.Task, o task.Output) (Receipt, error) {
		return finish(p.PublishOutput(ctx, t, o))
	}, activity.RegisterOptions{Name: OutputActivity})
	w.RegisterActivityWithOptions(func(ctx context.Context, a Approved) (Receipt, error) {
		return finish(p.PublishApproved(ctx, a))
	}, activity.RegisterOptions{Name: ApprovedActivity})
}

// Options는 워크플로가 두 활동을 부를 때 쓰는 설정이다.
func Options() workflow.ActivityOptions {
	return workflow.ActivityOptions{
		TaskQueue: TaskQueue,
		// 요청 기한의 합보다 길어야 같은 게시의 두 시도가 겹치지 않는다.
		StartToCloseTimeout: 3 * time.Minute,
		RetryPolicy:         &temporal.RetryPolicy{MaximumInterval: time.Minute, MaximumAttempts: 6},
	}
}

// finish는 오류를 Temporal이 다시 시도할지 정할 수 있는 종류로 바꾼다.
func finish(ref string, err error) (Receipt, error) {
	if err == nil {
		return Receipt{ref}, nil
	}
	kind, options := ErrTypeUnavailable, temporal.ApplicationErrorOptions{}
	var sent *sendError
	if _, ok := errors.AsType[*RejectError](err); ok {
		kind, options.NonRetryable = ErrTypeRejected, true
	} else if errors.Is(err, errUnknown) {
		kind, options.NonRetryable = ErrTypeUnknown, true
	} else if errors.Is(err, errReadback) {
		kind, options.NonRetryable = ErrTypeReadback, true
	} else if errors.As(err, &sent) && sent.retry {
		kind, options.NextRetryDelay = ErrTypeNotSent, sent.after
	} else if sent != nil {
		kind, options.NonRetryable = ErrTypeRefused, true
	}
	return Receipt{}, temporal.NewApplicationErrorWithOptions(err.Error(), kind, options)
}

// PublishOutput은 출력을 작업을 부른 방, 스레드, PR에 올리고 올린 글의 id를 돌려준다.
func (p *Publisher) PublishOutput(ctx context.Context, t task.Task, o task.Output) (string, error) {
	want, err := p.origin(ctx, t)
	if err != nil {
		return "", err
	}
	if err := task.CheckOutput(want, o); err != nil {
		return "", reject(rulePlace, "%v", err)
	}
	if want.ReplyTo == nil || strings.TrimSpace(o.Body) == "" {
		return "", nil
	}
	def := p.Index.Bot(t.BotID)
	body, err := rules{target: *want.ReplyTo, maxChars: def.Output.MaxChars, linkHosts: def.Output.LinkHosts}.check(o.Body)
	if err != nil {
		return "", err
	}
	if err := p.allow(ctx, t.BotID, nil); err != nil {
		return "", err
	}
	return p.once(ctx, claim{key: "output:" + want.TaskID, botID: t.BotID}, func(ctx context.Context) (string, error) {
		if want.ReplyTo.Kind == "slack" {
			app := p.Slack[want.ReplyTo.App]
			if app == nil {
				return "", &sendError{err: fmt.Errorf("publish: Slack 앱 %s의 토큰이 설정에 없음", want.ReplyTo.App)}
			}
			return app.post(ctx, *want.ReplyTo, body)
		}
		return p.GitHub.comment(ctx, want.ReplyTo.Repository, want.ReplyTo.Number, body)
	})
}

func (p *Publisher) allow(ctx context.Context, botID string, approvers []string) error {
	if err := p.Allow(ctx, botID, approvers); err != nil {
		return reject(ruleRevoked, "%v", err)
	}
	return nil
}

// origin은 inbox의 이벤트나 정의의 예약에서 작업을 다시 만든다. 워커가 넘긴 작업의 자리는 믿지 않는다.
func (p *Publisher) origin(ctx context.Context, t task.Task) (task.Task, error) {
	if p.Index.Bot(t.BotID) == nil {
		return task.Task{}, reject(ruleBot, "켜진 정의가 없는 봇 %s", t.BotID)
	}
	var tasks []task.Task
	if t.EventRef.Source == "schedule" {
		for _, s := range p.Index.Schedules() {
			if s.Bot.ID != t.BotID || s.Trigger.Name != t.EventRef.Type {
				continue
			}
			again, err := task.FromSchedule(task.Run{
				Bot: s.Bot, Version: s.Version, Deadline: t.Deadline, TraceParent: t.TraceParent,
			}, s.Trigger.Name, t.EventRef.ReceivedAt, s.Trigger.PostTo)
			if err != nil {
				return task.Task{}, reject(rulePlace, "예약 작업을 다시 만들 수 없음")
			}
			tasks = append(tasks, again)
		}
	} else {
		page, err := p.Inbox.Read(ctx, t.EventRef.InboxID-1, 1)
		if err != nil {
			return task.Task{}, err
		}
		page.Rows = slices.DeleteFunc(page.Rows, func(r inbox.Row) bool { return r.ID != t.EventRef.InboxID })
		routed, err := p.Index.Route(page)
		if err != nil {
			return task.Task{}, err
		}
		tasks = routed.Tasks
	}
	for _, again := range tasks {
		if again.TaskID == t.TaskID && again.BotID == t.BotID {
			again.BotVersion = t.BotVersion // 실행하는 동안 정의가 바뀌었을 수 있다. 상한은 지금 정의의 것을 쓴다
			return again, nil
		}
	}
	return task.Task{}, reject(rulePlace, "작업 %s를 부른 이벤트나 예약이 없음", t.TaskID)
}

// rules는 글 하나에 적용할 검사다.
type rules struct {
	target    task.Target
	maxChars  int
	linkHosts []string
}

// 서비스가 받는 글의 상한. 넘으면 Slack은 뒤를 잘라 올리고 GitHub은 거부한다.
var serviceMax = map[string]int{"slack": 40000, "github": 65536}

// check는 글을 검사하고 허용하지 않는 링크, 이미지, 멘션, 다른 방과 저장소 참조를 지워 target에 올릴 글로 바꾼다.
func (r rules) check(body string) (string, error) {
	if n := utf8.RuneCountInString(body); n > r.maxChars {
		return "", reject(ruleLength, "%d자. 상한은 %d자", n, r.maxChars)
	}
	// 보이지 않는 글자를 남기면 비밀값을 나눠 적어 검사를 지나갈 수 있다.
	body = strings.Map(func(c rune) rune {
		if c != '\n' && c != '\t' && (unicode.IsControl(c) || unicode.Is(unicode.Cf, c)) {
			return -1
		}
		return c
	}, body)
	if err := leaks(body); err != nil {
		return "", err
	}
	// 링크 주소에 든 이스케이프는 visible에 나오지 않아 글 전체도 풀어서 본다.
	if err := leaks(unescape(body)); err != nil {
		return "", err
	}
	var out string
	if r.target.Kind == "slack" {
		if err := leaks(visible(body)); err != nil { // Slack 링크 문법은 Markdown이 아니어서 바꾸기 전의 글을 본다
			return "", err
		}
		out = r.clean(body)
	} else {
		out = r.cleanMarkdown(body)
		if err := leaks(visible(out)); err != nil {
			return "", err
		}
		if err := r.residue(out); err != nil {
			return "", err
		}
	}
	if n := utf8.RuneCountInString(out); n > serviceMax[r.target.Kind] {
		return "", reject(ruleLength, "게시할 글로 바꾼 뒤 %d자. 상한은 %d자", n, serviceMax[r.target.Kind])
	}
	return out, nil
}

// 지운 자리에 남기는 글. 대괄호를 쓰면 뒤의 글자와 붙어 링크 문법이 될 수 있다.
const (
	noLink    = "(링크 제거됨)"
	noImage   = "(이미지 제거됨)"
	noMention = "(멘션 제거됨)"
	noRoom    = "(다른 방 참조 제거됨)"
	noRepo    = "(다른 저장소 참조 제거됨)"
)

// 앞의 것부터 맞춘다. 묶음 이름이 토큰의 종류다.
var tokenRE = regexp.MustCompile(strings.Join([]string{
	`(?P<md>(?P<bang>!?)\[(?P<label>[^\[\]]*)\]\([ \t]*<?(?P<dest>(?:[^()\s<>]|\([^()\s<>]*\))*)>?(?:\s+(?:"[^"]*"|'[^']*'))?\s*\))`,
	`(?P<tail>\]\([^()\n]*\))`, // 앞의 대괄호 안에 코드나 다른 링크가 있어 md에 맞지 않은 링크
	`(?P<room><#[^>\n]*>)`,
	`(?P<slack><[@!][A-Za-z][^>\n]*>)`,
	`<(?P<angle>[A-Za-z][A-Za-z0-9+.-]*:[^>\s|]*)(?:\|(?P<angleLabel>[^>\n]*))?>`,
	`(?P<url>[A-Za-z][A-Za-z0-9+.-]*://[^\s<>|]*)`,
	`(?P<www>(?i:www)\.[^\s<>|]+)`,
	`(?P<email>[A-Za-z0-9._%+-]+@(?P<emailHost>(?:[A-Za-z0-9-]+\.)+[A-Za-z]{2,}))`,
	// GitHub은 Markdown의 이스케이프를 푼 뒤 참조를 찾는다. `소유자/저장소\#1`도 링크가 된다.
	`(?P<ref>(?P<refRepo>[A-Za-z0-9](?:[A-Za-z0-9]|\\?-)*\\?/(?:[A-Za-z0-9]|\\?[._-])+)` +
		`(?:\\?#[0-9]+|\\?/(?i:issues|pull|discussions)\\?/[0-9]+|\\?@[0-9a-f]{7,40}\b))`,
	`(?P<fork>[A-Za-z0-9][A-Za-z0-9-]*@[0-9a-f]{7,40}\b)`, // 소유자@SHA는 그 소유자의 포크에 있는 커밋이다
	`(?P<mention>@+[A-Za-z0-9][A-Za-z0-9_-]*(?:/[A-Za-z0-9._-]+)?)`,
	`(?P<entity>&(?:#[0-9]+|#[xX][0-9A-Fa-f]+|[A-Za-z][A-Za-z0-9]*);)`,
	`(?P<special>[<>&])`,
}, "|"))

var slackEveryone = regexp.MustCompile(`^@+(?:here|channel|everyone|group)_*$`)

// clean은 코드로 보이지 않는 글을 바꾼다. Slack 글은 여기서 만든 링크 밖의 <, >, &를 모두 이스케이프한다.
func (r rules) clean(s string) string {
	slack := r.target.Kind == "slack"
	var b strings.Builder
	last := 0
	for _, m := range tokenRE.FindAllStringSubmatchIndex(s, -1) {
		group := func(name string) (string, bool) {
			i := 2 * tokenRE.SubexpIndex(name)
			if m[i] < 0 {
				return "", false
			}
			return s[m[i]:m[i+1]], true
		}
		has := func(name string) bool { _, ok := group(name); return ok }
		b.WriteString(s[last:m[0]])
		last = m[1]
		whole := s[m[0]:m[1]]
		switch {
		case has("md"):
			label, _ := group("label")
			dest, _ := group("dest")
			if bang, _ := group("bang"); bang != "" {
				b.WriteString(noImage)
			} else {
				b.WriteString(r.link(dest, label))
			}
		case has("tail"):
			if dest := strings.TrimSpace(whole[2 : len(whole)-1]); !slack && r.allows(dest) {
				b.WriteString("](" + dest + ")")
			} else {
				b.WriteString("]" + noLink)
			}
		case has("room"):
			b.WriteString(noRoom)
		case has("slack"):
			b.WriteString(noMention)
		case has("angle"):
			dest, _ := group("angle")
			label, _ := group("angleLabel")
			b.WriteString(r.link(dest, label))
		case has("url"), has("www"):
			dest := strings.TrimRight(whole, ".,;:!?'\"`*_~)]}")
			full := dest
			if has("www") {
				full = "https://" + dest
			}
			b.WriteString(r.link(full, "") + whole[len(dest):])
		case has("email"):
			if host, _ := group("emailHost"); slices.Contains(r.linkHosts, strings.ToLower(host)) {
				b.WriteString(whole)
			} else {
				b.WriteString(noLink)
			}
		case has("ref"):
			if repo, _ := group("refRepo"); slack || strings.EqualFold(unescape(repo), r.target.Repository) {
				b.WriteString(whole)
			} else {
				b.WriteString(noRepo)
			}
		case has("fork"):
			if slack {
				b.WriteString(whole)
			} else {
				b.WriteString(noRepo)
			}
		case has("mention"):
			// 앞의 _는 기울임 표시일 수 있어 멘션으로 본다. `_@이름_`은 GitHub에서 멘션이 된다.
			if m[0] > 0 && isAlnum(s[m[0]-1]) || slack && !slackEveryone.MatchString(whole) {
				b.WriteString(whole)
			} else {
				b.WriteString(strings.TrimLeft(whole, "@"))
			}
		case has("entity"): // Markdown은 엔티티를 글자로 바꾼 뒤 멘션을 찾는다
			b.WriteString("&amp;" + whole[1:])
		case slack:
			b.WriteString(slackEscape(whole))
		case whole == "<" && last < len(s) && strings.ContainsRune("/!?", rune(s[last])),
			whole == "<" && last < len(s) && isAlnum(s[last]): // HTML 태그
			b.WriteString("&lt;")
		default:
			b.WriteString(whole)
		}
	}
	b.WriteString(s[last:])
	return b.String()
}

func slackEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// link는 허용하는 주소만 링크로 쓴다. label이 비면 주소를 그대로 보인다.
func (r rules) link(dest, label string) string {
	shown := r.clean(label)
	slackURL := slackEscape(strings.ReplaceAll(dest, "|", "%7C"))
	switch {
	case !r.allows(dest) && strings.TrimSpace(shown) == "":
		return noLink
	case !r.allows(dest):
		return shown + " " + noLink
	case r.target.Kind == "slack" && shown == "":
		return "<" + slackURL + ">"
	case r.target.Kind == "slack":
		return "<" + slackURL + "|" + strings.ReplaceAll(shown, "\n", " ") + ">"
	case shown == "":
		return dest
	}
	return "[" + shown + "](" + dest + ")"
}

// allows는 허용한 호스트의 https 주소이고 다른 방이나 저장소를 가리키지 않는지 본다.
func (r rules) allows(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil ||
		!slices.Contains(r.linkHosts, strings.ToLower(u.Host)) {
		return false
	}
	// 브라우저처럼 ..을 풀어야 /우리/저장소/../../남의/저장소를 가려낸다.
	parts := strings.Split(path.Clean("/"+u.Path), "/")[1:]
	host := strings.ToLower(u.Host)
	switch {
	case strings.Contains(u.Path, `\`):
		return false
	case host == "slack.com" || strings.HasSuffix(host, ".slack.com"):
		return r.target.Kind == "slack" && len(parts) > 1 && parts[0] == "archives" && parts[1] == r.target.Channel
	case r.target.Kind == "github" && (host == "github.com" || host == "raw.githubusercontent.com"):
		return len(parts) > 1 && strings.EqualFold(parts[0]+"/"+parts[1], r.target.Repository)
	}
	return true
}

var markdown = goldmark.New(goldmark.WithExtensions(extension.GFM)).Parser()

// plainParts는 GitHub이 코드로 보이는 부분을 뺀 글마다 f를 부르고 그 결과로 바꾼 글을 돌려준다.
func plainParts(s string, f func(string) string) string {
	var code [][2]int
	add := func(seg text.Segment) { code = append(code, [2]int{seg.Start, seg.Stop}) }
	source := []byte(s)
	walk(markdown.Parse(text.NewReader(source)), func(n ast.Node) {
		switch n := n.(type) {
		case *ast.CodeBlock, *ast.FencedCodeBlock:
			for _, seg := range n.Lines().Sliced(0, n.Lines().Len()) {
				add(seg)
			}
		case *ast.CodeSpan:
			for c := n.FirstChild(); c != nil; c = c.NextSibling() {
				if t, ok := c.(*ast.Text); ok {
					add(t.Segment)
				}
			}
		}
	})
	slices.SortFunc(code, func(a, b [2]int) int { return cmp.Compare(a[0], b[0]) })
	var b strings.Builder
	last := 0
	for _, c := range code {
		if c[0] < last {
			continue
		}
		b.WriteString(f(s[last:c[0]]) + s[c[0]:c[1]])
		last = c[1]
	}
	b.WriteString(f(s[last:]))
	return b.String()
}

func walk(n ast.Node, f func(ast.Node)) {
	f(n)
	for c := n.FirstChild(); c != nil; c = c.NextSibling() {
		walk(c, f)
	}
}

// unescape는 Markdown의 백슬래시 이스케이프를 푼다.
func unescape(s string) string { return string(util.UnescapePunctuations([]byte(s))) }

// visible은 Markdown을 그렸을 때 보이는 글이다. 굵게나 링크 표시로 나눠 적은 값이 여기서 이어진다.
// 코드 블록과 주소만 적은 링크는 원문과 같아 넣지 않는다.
func visible(s string) string {
	var b strings.Builder
	source := []byte(s)
	walk(markdown.Parse(text.NewReader(source)), func(n ast.Node) {
		if n.Type() == ast.TypeBlock {
			b.WriteByte(0) // 공백이면 `secret:` 뒤 목록의 첫 낱말을 값으로 본다
		}
		if t, ok := n.(*ast.Text); ok {
			b.Write(t.Segment.Value(source))
			if t.SoftLineBreak() || t.HardLineBreak() {
				b.WriteByte('\n')
			}
		}
	})
	return unescape(b.String())
}

func (r rules) cleanMarkdown(s string) string { return plainParts(s, r.clean) }

// residue는 바꾼 글을 다시 해석해 지웠어야 할 것이 남았는지 본다. 바꾸는 동안 코드의 경계가 움직인 경우를 여기서 막는다.
func (r rules) residue(s string) error {
	var err error
	left := func(what string) { err = reject(ruleResidue, "%s를 지울 수 없음", what) }
	source := []byte(s)
	walk(markdown.Parse(text.NewReader(source)), func(n ast.Node) {
		switch n := n.(type) {
		case *ast.Image:
			left("이미지")
		case *ast.RawHTML, *ast.HTMLBlock:
			left("HTML")
		case *ast.Link:
			if !r.allows(string(n.Destination)) {
				left("링크")
			}
		case *ast.AutoLink:
			if n.AutoLinkType == ast.AutoLinkURL && !r.allows(string(n.URL(source))) {
				left("링크")
			}
		}
	})
	// 앞에서 만든 &lt;를 다시 바꾸지 않도록 &를 다른 글자로 두고, 한 번 더 바꿔도 같은지 본다.
	plainParts(strings.ReplaceAll(s, "&", "＆"), func(part string) string {
		if r.clean(part) != part {
			left("멘션이나 참조")
		}
		return part
	})
	return err
}

// 형식으로 알아볼 수 있는 비밀값. review-bot의 finding/secret.go와 같은 규칙이다.
var secretREs = []*regexp.Regexp{
	regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`),
	regexp.MustCompile(`\bgh[opusr]_[A-Za-z0-9_.-]{20,}`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}`),
	regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`),
	regexp.MustCompile(`\bx(?:ox[a-z]|app)-[A-Za-z0-9-]{10,}`),
	regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{20,}`),
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`),
	regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s/:@]*:[^\s/@]+@`),
}

var (
	namedSecretRE = regexp.MustCompile(`(?i)(?:(?:password|passwd|secret|token|api[_-]?key|access[_-]?key)[A-Za-z0-9_-]*["'\x60]?\s*[=:]\s*["'\x60]?|\bbearer\s+)([!#-&(-_a-~]{8,})`)
	percentRE     = regexp.MustCompile(`(?:%[0-9A-Fa-f]{2})+`)
	hexRE         = regexp.MustCompile(`[0-9A-Fa-f]{16,}`)
	runRE         = regexp.MustCompile(`[A-Za-z0-9+/_=-]{16,}`)
	paramsRE      = regexp.MustCompile(`://[^\s<>?#]*[?#]([^\s<>]*)`)
)

// 측정값이 아닌 설계 값이다.
const (
	maxEncoded      = 40 // 글에 있는 문자열
	maxEncodedParam = 32 // URL의 ?와 # 뒤에 있는 문자열
)

// leaks는 비밀값, 인코딩한 비밀값, 내용을 알 수 없는 긴 인코딩 문자열이 있으면 오류다.
func leaks(s string) error {
	s = percentRE.ReplaceAllStringFunc(s, func(m string) string {
		decoded, _ := hex.DecodeString(strings.ReplaceAll(m, "%", "")) // percentRE가 형식을 보장한다
		return string(decoded)
	})
	if hasSecret(s) {
		return reject(ruleSecret, "비밀값으로 보이는 글이 있음")
	}
	for _, run := range hexRE.FindAllString(s, -1) {
		for from := range 2 {
			even := run[from : len(run)-(len(run)-from)%2]
			if decoded, err := hex.DecodeString(even); err == nil && hasSecret(string(decoded)) {
				return reject(ruleSecret, "16진수로 적은 비밀값이 있음")
			}
		}
	}
	for _, run := range runRE.FindAllString(s, -1) {
		for from := range 4 { // 앞에 다른 글자가 붙으면 base64의 경계가 밀린다
			if hasSecret(decodeBase64(run[from:])) {
				return reject(ruleSecret, "base64로 적은 비밀값이 있음")
			}
		}
		if encoded(run, maxEncoded) {
			return reject(ruleEncoded, "인코딩된 긴 문자열이 있음")
		}
	}
	for _, m := range paramsRE.FindAllStringSubmatch(s, -1) {
		if slices.ContainsFunc(runRE.FindAllString(m[1], -1), func(run string) bool { return encoded(run, maxEncodedParam) }) {
			return reject(ruleEncoded, "URL 매개변수에 인코딩된 긴 문자열이 있음")
		}
	}
	return nil
}

func hasSecret(s string) bool {
	if slices.ContainsFunc(secretREs, func(re *regexp.Regexp) bool { return re.MatchString(s) }) {
		return true
	}
	// 글자와 숫자가 섞인 값만 본다. `secret: rotation-policy` 같은 평범한 글이 걸리지 않는다.
	return slices.ContainsFunc(namedSecretRE.FindAllStringSubmatch(s, -1), func(m []string) bool {
		return strings.ContainsAny(m[1], "0123456789") && strings.ContainsFunc(m[1], unicode.IsLetter)
	})
}

// decodeBase64는 풀 수 있는 앞부분을 푼다.
func decodeBase64(s string) string {
	s, _, _ = strings.Cut(strings.NewReplacer("+", "-", "/", "_").Replace(s), "=")
	if len(s)%4 == 1 {
		s = s[:len(s)-1]
	}
	decoded, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil { // runRE의 글자만 있어 길이 말고는 틀릴 수 없다
		return ""
	}
	return string(decoded)
}

// encoded는 run에 longest자 이상의 16진수나 base64가 있는지 본다. 해시 길이(32, 40, 64자)의 16진수는 커밋이나 trace id로 보고 뺀다.
// base64는 이름이나 경로와 달리 대문자, 소문자, 숫자가 거의 글자마다 바뀐다.
func encoded(run string, longest int) bool {
	total, letters, switches := len(run), 0, 0
	var upper, lower, digit bool
	for part := range strings.FieldsFuncSeq(run, func(c rune) bool { return strings.ContainsRune("+/_=-", c) }) {
		if hexRE.FindString(part) == part && strings.ContainsAny(part, "0123456789") {
			if n := len(part); n == 32 || n == 40 || n == 64 {
				total -= n
				continue
			} else if n >= longest {
				return true
			}
		}
		for i := range len(part) {
			letters++
			upper, lower, digit = upper || kind(part[i]) == 'A', lower || kind(part[i]) == 'a', digit || kind(part[i]) == '0'
			if i > 0 && kind(part[i]) != kind(part[i-1]) {
				switches++
			}
		}
	}
	return total >= longest && upper && lower && digit && switches*100 >= 45*letters
}

// kind는 영문 대문자면 A, 소문자면 a, 숫자면 0이다.
func kind(c byte) byte {
	switch {
	case c >= 'A' && c <= 'Z':
		return 'A'
	case c >= 'a' && c <= 'z':
		return 'a'
	case c >= '0' && c <= '9':
		return '0'
	}
	return 0
}

func isAlnum(c byte) bool { return kind(c) != 0 }
