// Package publish는 검사를 통과한 워커 출력과 승인된 리뷰를 Slack과 GitHub에 한 번만 올리는 Temporal 활동이다.
// 모델을 부르지 않는다. 계약은 docs/design/tasks/rt-publish.md.
package publish

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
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
	"github.com/bot-loop/bot-runtime/runrecord"
	"github.com/bot-loop/bot-runtime/task"
)

// TaskQueue는 게시기만 받는 큐다. 봇 정의에서는 이 이름이 나오지 않는다.
const TaskQueue = "publisher"

// 워크플로가 부르는 활동 이름.
const (
	OutputActivity   = "publish.output"
	ApprovedActivity = "publish.approved"
)

// 활동이 돌려주는 ApplicationError의 종류. ErrTypeNotSent와 ErrTypeUnavailable은 다시 시도하고,
// ErrTypeUnconfirmed는 다시 읽어 풀릴 수 있는 실패만 다시 시도한다.
const (
	ErrTypeRejected    = "publish_rejected"    // 검사에 걸림
	ErrTypeRefused     = "publish_refused"     // Slack이나 GitHub이 거부했고 다시 해도 같음
	ErrTypeUnknown     = "publish_unknown"     // 올라갔는지 알 수 없음. 다시 보내지 않는다
	ErrTypeNotSent     = "publish_not_sent"    // 보내지 못한 것이 확실함. 속도 제한도 여기에 든다
	ErrTypeReadback    = "publish_readback"    // 올린 리뷰가 보낸 것과 다름
	ErrTypeUnconfirmed = "publish_unconfirmed" // 리뷰를 올렸지만 다시 읽어 확인하지 못함. 문구에 리뷰 id가 있다
	ErrTypeUnavailable = "publish_unavailable" // 게시 전의 DB나 GitHub 읽기 실패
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
	Ref               string `json:"ref"`
	runrecord.Partial        // 승인된 게시가 남긴 기록. 실패하면 오류 details에 들어간다
}

// Register는 활동을 워커에 등록한다.
func (p *Publisher) Register(w worker.ActivityRegistry) {
	w.RegisterActivityWithOptions(func(ctx context.Context, t task.Task, o task.Output) (Receipt, error) {
		ref, err := p.PublishOutput(ctx, t, o)
		return finish(ref, runrecord.Partial{}, err)
	}, activity.RegisterOptions{Name: OutputActivity})
	w.RegisterActivityWithOptions(func(ctx context.Context, a Approved) (Receipt, error) {
		ctx, notes := runrecord.Begin(ctx)
		ref, err := p.PublishApproved(ctx, a)
		part, partErr := notes.Partial()
		if err = errors.Join(err, partErr); err != nil {
			part, err = afterPost(ctx, Receipt{ref, part}, err)
		}
		return finish(ref, part, err)
	}, activity.RegisterOptions{Name: ApprovedActivity})
}

// Options는 워크플로가 두 활동을 부를 때 쓰는 설정이다.
func Options() workflow.ActivityOptions {
	return workflow.ActivityOptions{
		TaskQueue: TaskQueue,
		// 요청 기한의 합보다 길어야 같은 게시의 두 시도가 겹치지 않는다.
		StartToCloseTimeout: 3 * time.Minute,
		// 게시기가 없어도 실행이 끝없이 기다리지 않는다. 측정값이 아니다.
		ScheduleToCloseTimeout: time.Hour,
		// 게시기는 heartbeat를 보내지 않아 도는 게시에 취소가 닿지 않는다. 기다리지 않으면 올라간 글을 canceled로 기록한다.
		WaitForCancellation: true,
		RetryPolicy:         &temporal.RetryPolicy{MaximumInterval: time.Minute, MaximumAttempts: 6},
	}
}

// afterPost는 올린 뒤의 실패를 다음 시도에 알린다. 다음 시도가 리뷰를 읽기 전에 멈춰도(승인 만료, 권한 회수)
// 올리지 않은 것으로 끝나지 않게 앞 시도의 리뷰 id와 기록을 오류에 싣는다.
func afterPost(ctx context.Context, r Receipt, err error) (runrecord.Partial, error) {
	if r.Ref != "" {
		activity.RecordHeartbeat(ctx, r)
		return r.Partial, err
	}
	if !activity.HasHeartbeatDetails(ctx) {
		return r.Partial, err
	}
	var posted Receipt
	if lost := activity.GetHeartbeatDetails(ctx, &posted); lost != nil {
		return r.Partial, &unconfirmedError{"id를 읽지 못함", errors.Join(err, lost)}
	}
	return posted.Partial, &unconfirmedError{posted.Ref, err}
}

// finish는 오류를 Temporal이 다시 시도할지 정할 수 있는 종류로 바꾼다. part는 실패해도 details로 넘긴다.
func finish(ref string, part runrecord.Partial, err error) (Receipt, error) {
	if err == nil {
		return Receipt{ref, part}, nil
	}
	kind, options := ErrTypeUnavailable, temporal.ApplicationErrorOptions{Details: []any{part}}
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
	if _, ok := errors.AsType[*unconfirmedError](err); ok {
		kind = ErrTypeUnconfirmed // 다시 시도할지는 위에서 정한 그대로다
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
	literal   bool // 수식 안의 코드. GitHub이 Markdown과 HTML로 읽지 않고 멘션과 참조만 찾는다
}

// math는 수식 안의 글에 쓰는 규칙이다. GitHub은 수식 안의 주소를 링크로 만들지 않고 주소 안에서도 멘션과 참조를 찾아,
// 허용한 주소도 남기지 않는다.
func (r rules) math(code bool) rules {
	r.linkHosts, r.literal = nil, code
	return r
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

const (
	// GitHub은 메일 주소의 호스트에 _를 받고, `a@evil\.example`처럼 이스케이프한 글자도 풀어서 링크로 만든다.
	emailPattern = `[A-Za-z0-9._%+-]+\\?@(?P<emailHost>` + hostPart + `*\\?\.(?:[A-Za-z0-9]` + hostPart + `*)?[A-Za-z])`
	hostPart     = `(?:[A-Za-z0-9]|\\?[_-]|\\?\.[A-Za-z0-9])`
	forkPattern  = `[A-Za-z0-9](?:[A-Za-z0-9]|\\?-)*\\?@[0-9a-f]{7,}`
)

var (
	emailRE    = regexp.MustCompile(emailPattern)
	forkRE     = regexp.MustCompile(forkPattern)
	wwwRE      = regexp.MustCompile(`(?i)www\.`)
	hostEndRE  = regexp.MustCompile(`^(?:\\?[_-])*(?:\\?\.)?[0-9]`)     // 호스트가 숫자로 끝나면 메일 링크가 되지 않는다. next@15.0.0-canary.3
	nextMailRE = regexp.MustCompile(`^(?:[A-Za-z0-9%+]|\\?[._-])*\\?@`) // 앞의 주소가 다음 주소의 이름이 됨
)

// 앞의 것부터 맞춘다. 묶음 이름이 토큰의 종류다.
var tokenRE = regexp.MustCompile(strings.Join([]string{
	`(?P<md>(?P<bang>!?)\[(?P<label>[^\[\]]*)\]\([ \t]*<?(?P<dest>(?:[^()\s<>]|\([^()\s<>]*\))*)>?(?:\s+(?:"[^"]*"|'[^']*'))?\s*\))`,
	`(?P<tail>\]\([^()\n]*\))`, // 앞의 대괄호 안에 코드나 다른 링크가 있어 md에 맞지 않은 링크
	`(?P<room><#[^>\n]*>)`,
	`(?P<slack><[@!][A-Za-z][^>\n]*>)`,
	`<(?P<angle>[A-Za-z][A-Za-z0-9+.-]*:[^<>\s|]*)(?:\|(?P<angleLabel>[^>\n]*))?>`,
	`(?P<url>[A-Za-z][A-Za-z0-9+.-]*://[^\s<>|]*)`,
	`(?P<www>(?i:www)\.[^\s<>|]*)`,
	`(?P<scheme>(?i:xmpp):[^\s]|(?i:mailto):\\?@)`, // 허용 도메인과 관계없이 링크로 두지 않는다
	`(?P<email>` + emailPattern + `)`,
	// GitHub은 Markdown의 이스케이프를 푼 뒤 참조를 찾는다. `소유자/저장소\#1`도 링크가 된다.
	`(?P<ref>(?P<refRepo>[A-Za-z0-9](?:[A-Za-z0-9]|\\?-)*\\?/(?:[A-Za-z0-9]|\\?[._-])+)` +
		`(?:\\?#[0-9]+|\\?/(?i:issues|pull|discussions)\\?/[0-9]+|\\?@[0-9a-f]{7,}|` +
		// `소유자/저장소GH-1`은 그 저장소의 이슈다. 앞이 -나 .이면 링크가 되지 않아 `feature/x-gh-1` 같은 이름은 둔다.
		`\B(?i:GH)\\?-[0-9]+))`,
	// 소유자@SHA와 소유자#번호는 그 소유자의 포크에 있는 커밋과 이슈다.
	// SHA 뒤에 _가 와도 기울임 표시일 수 있어 끝을 \b로 정하지 않는다.
	`(?P<fork>` + forkPattern + `)`,
	`(?P<forkIssue>(?P<forkOwner>[A-Za-z0-9](?:[A-Za-z0-9]|\\?-)*)\\?#[0-9]+)`,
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
	for {
		m := tokenRE.FindStringSubmatchIndex(s[last:])
		if m == nil {
			break
		}
		for i := range m {
			if m[i] >= 0 {
				m[i] += last
			}
		}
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
		// keep는 앞의 n바이트만 남기고 그 뒤를 다시 검사한다. 남긴 글의 끝이 다음 링크의 앞부분일 수 있다.
		keep := func(n int) {
			b.WriteString(whole[:n])
			last = m[0] + n
		}
		switch {
		case r.literal && (has("md") || has("tail") || has("entity") || has("special")): // `E[X](t)`는 링크가 아니다
			keep(1)
		case has("md"):
			label, _ := group("label")
			dest, _ := group("dest")
			if bang, _ := group("bang"); bang != "" {
				b.WriteString(noImage)
			} else {
				b.WriteString(r.link(dest, label) + gap(s[last:]))
			}
		case has("tail"):
			if dest := strings.TrimSpace(titleRE.ReplaceAllString(whole[2:len(whole)-1], "")); !slack && r.allows(dest) {
				b.WriteString("](" + closeHost(dest) + ")" + gap(s[last:]))
			} else {
				b.WriteString("]" + noLink)
			}
		case has("room"):
			b.WriteString(noRoom)
		case has("slack"):
			b.WriteString(noMention)
		case has("angle"):
			dest, _ := group("angle")
			label, labeled := group("angleLabel")
			if !slack && !labeled && r.allows(dest) {
				b.WriteString("<" + closeHost(dest) + ">" + gap(s[last:]))
			} else {
				b.WriteString(r.link(dest, label))
				if !slack {
					b.WriteString(gap(s[last:]))
				}
			}
		case has("url"), has("www"):
			if !slack {
				whole = addressRE.FindString(s[m[0]:])
				last = m[0] + len(whole)
			}
			dest := strings.TrimRight(whole, afterAddress)
			full := dest
			if has("www") {
				full = "https://" + dest
			}
			if !slack && strings.Count(full, "://") > 1 { // 짝이 없는 [ 뒤에서는 안쪽 주소의 글이 메일 주소나 참조가 된다
				b.WriteString(noLink)
			} else {
				b.WriteString(r.link(full, ""))
				if !slack {
					b.WriteString(gap(s[m[0]+len(dest):]))
				}
			}
			b.WriteString(whole[len(dest):])
		case has("scheme"):
			name, _, _ := strings.Cut(whole, ":")
			b.WriteString(name + " ")
			last = m[0] + len(name) + 1
		case has("email"):
			host, _ := group("emailHost")
			switch {
			case !slack && forkRE.MatchString(whole):
				b.WriteString(noRepo)
			case !wwwRE.MatchString(whole) && hostEndRE.MatchString(s[last:]) && !nextMailRE.MatchString(s[last:]):
				keep(strings.Index(whole, "@") + 1)
			case !wwwRE.MatchString(whole) && r.allowsMail(host) && !nextMailRE.MatchString(s[last:]):
				b.WriteString(whole)
			default:
				b.WriteString(noLink)
			}
		case has("ref"):
			if repo, _ := group("refRepo"); slack || strings.EqualFold(unescape(repo), r.target.Repository) && !inPath(s[:m[0]]) {
				keep(strings.LastIndexAny(whole, "#@/") + 1)
			} else {
				b.WriteString(noRepo)
			}
		case has("fork"):
			if slack {
				keep(strings.Index(whole, "@") + 1)
			} else {
				b.WriteString(noRepo)
			}
		case has("forkIssue"):
			owner, _ := group("forkOwner")
			own, _, _ := strings.Cut(r.target.Repository, "/")
			keep(len(owner))
			if !slack && !strings.EqualFold(unescape(owner), own) {
				b.WriteByte(' ') // `PR#12` 같은 글이 흔해 지우지 않고 띄운다. 띄우면 이 저장소의 번호다
			}
			b.WriteString(whole[len(owner):])
			last = m[0] + len(whole)
		case has("mention"):
			at := len(whole) - len(strings.TrimLeft(whole, "@"))
			// 앞의 _는 기울임 표시일 수 있어 멘션으로 본다. `_@이름_`은 GitHub에서 멘션이 된다.
			// @가 이어지면 GitHub은 `a@b.c1@이름`의 뒤쪽을 메일 링크로 만들어 앞의 @도 지운다.
			before := b.String()
			inWord := at == 1 && before != "" && isAlnum(before[len(before)-1]) && !nextMailRE.MatchString(s[m[0]+at:])
			if slack && !slackEveryone.MatchString(whole) || inWord {
				keep(at)
			} else {
				last = m[0] + at
			}
		case has("entity"): // Markdown은 엔티티를 글자로 바꾼 뒤 멘션을 찾는다
			b.WriteString("&amp;" + whole[1:])
		case slack:
			b.WriteString(slackEscape(whole))
		case whole == "<" && last < len(s) && strings.ContainsRune("/!?.#$%&'*+=^_`{|}~-", rune(s[last])),
			whole == "<" && last < len(s) && isAlnum(s[last]): // HTML 태그와 `<*x@이름>` 같은 메일 링크
			b.WriteString("&lt;")
		default:
			b.WriteString(whole)
		}
	}
	b.WriteString(s[last:])
	return b.String()
}

// GitHub이 주소로 읽는 구간이다. 이 구간 전체를 검사해야 뒤에 이어 적은 글이 주소를 바꾸지 못한다.
var addressRE = regexp.MustCompile(`^[^\s\v<]*`)

// 주소 끝에 붙은 문장 부호. 이것만 붙어서는 다른 곳을 가리키는 주소가 되지 않는다.
const afterAddress = ".,;:!?'\"`*_~)]}>|"

// notAddress는 GitHub 글의 주소에 허용하지 않는 글자인지 본다. RFC 3986의 글자에서 대괄호를 빼고, `"주소"를`처럼
// 조사가 붙는 글을 위해 따옴표와 ASCII가 아닌 글자를 더했다. 더한 글자는 주소에서 구분자로 쓰이지 않는다.
func notAddress(c rune) bool {
	if c < utf8.RuneSelf {
		return !isAlnum(byte(c)) && !strings.ContainsRune(`-._~:/?#@!$&'()*+,;=%"`, c)
	}
	return !unicode.IsGraphic(c) || unicode.IsSpace(c)
}

var (
	titleRE  = regexp.MustCompile(`\s+(?:"[^"]*"|'[^']*')\s*$`)
	entityRE = regexp.MustCompile(`&[#A-Za-z0-9]+;`)
	dotRE    = regexp.MustCompile(`%2[eE]`)
	parentRE = regexp.MustCompile(`/(?:\.|%2[eE]){2}`)
)

// inPath는 before 뒤의 글이 경로의 중간인지 본다. GitHub은 `남의/저장소/우리/저장소@SHA`를 남의 저장소의 커밋으로 잇는다.
func inPath(before string) bool {
	rest := strings.TrimRightFunc(before, func(c rune) bool {
		return c != '/' && (c < utf8.RuneSelf && isAlnum(byte(c)) || strings.ContainsRune(`._-\\`, c))
	})
	return strings.HasSuffix(rest, "/")
}

// gap은 주소 뒤에 띄울 공백을 돌려준다. GitHub은 `\[글](주소)`처럼 링크 문법이 되지 않은 글의 주소를 공백까지 읽는다.
// 붙여 두면 코드를 여는 `까지 주소에 들어가 검사하지 않은 코드 안의 글이 링크나 멘션이 되고, 뒤의 /..이 다른 저장소를 가리킨다.
func gap(after string) string {
	after = addressRE.FindString(after)
	if strings.Contains(after, "`") || parentRE.MatchString(after) {
		return " "
	}
	return ""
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
		return closeHost(dest)
	}
	return "[" + shown + "](" + closeHost(dest) + ")"
}

// closeHost는 호스트로 끝나는 주소에 /를 붙인다. GitHub은 `\[글](https://허용한.호스트).evil.example`처럼
// 링크 문법이 되지 않은 괄호나 코드 표시 뒤까지 주소로 보아, 그대로 두면 다른 호스트가 된다.
func closeHost(dest string) string {
	if strings.Count(dest, "/") == 2 && !strings.ContainsAny(dest, "?#") {
		return dest + "/"
	}
	return dest
}

// allows는 허용한 호스트의 https 주소이고 다른 방이나 저장소를 가리키지 않는지 본다.
func (r rules) allows(raw string) bool {
	if r.target.Kind == "github" {
		// `[글](주소)`와 `<주소>`의 엔티티는 글자로 바뀐다. 맨 주소에서는 그대로 남아 둘 다 본다.
		decoded := entityRE.ReplaceAllStringFunc(raw, html.UnescapeString)
		return !strings.ContainsFunc(decoded, notAddress) && r.allowsURL(raw) && r.allowsURL(decoded)
	}
	return r.allowsURL(raw)
}

func (r rules) allowsURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil ||
		!slices.Contains(r.linkHosts, strings.ToLower(u.Host)) {
		return false
	}
	// 브라우저처럼 ..을 풀어야 /우리/저장소/../../남의/저장소를 가려낸다. 브라우저는 %2e를 점으로 보고 %2F는 /로 보지 않는다.
	// 원문이 있으면 원문을 쓴다. EscapedPath는 ASCII가 아닌 글자가 섞이면 %2F를 푼 경로를 돌려준다.
	parts := strings.Split(path.Clean("/"+dotRE.ReplaceAllString(cmp.Or(u.RawPath, u.EscapedPath()), ".")), "/")[1:]
	host := strings.ToLower(u.Host)
	switch {
	case strings.Contains(u.Path, `\`):
		return false
	case host == "slack.com" || strings.HasSuffix(host, ".slack.com"):
		return r.target.Kind == "slack" && len(parts) > 1 && parts[0] == "archives" && parts[1] == r.target.Channel
	case r.target.Kind == "github" && (host == "github.com" || host == "raw.githubusercontent.com"):
		// path.Clean은 빈 칸을 지우고 브라우저는 남겨서 //가 있으면 ..을 푼 결과가 다르다.
		return !strings.Contains(u.Path, "//") && len(parts) > 1 && strings.EqualFold(parts[0]+"/"+parts[1], r.target.Repository)
	}
	return true
}

// allowsMail은 메일 주소의 호스트가 허용 목록에 있는지 본다.
func (r rules) allowsMail(host string) bool {
	return slices.Contains(r.linkHosts, strings.ToLower(unescape(host)))
}

// GitHub과 규칙이 다른 메일 주소의 자동 링크는 끄고 residue가 emailRE로 찾는다.
// goldmark는 주소 앞의 `도 메일 주소에 넣어 코드의 경계를 다르게 본다.
var markdown = goldmark.New(goldmark.WithExtensions(
	extension.Table, extension.Strikethrough, extension.TaskList,
	extension.NewLinkify(extension.WithLinkifyEmailRegexp(regexp.MustCompile(`^[^\s\S]`))),
)).Parser()

// goldmark는 소문자로 적은 주소만 링크로 본다. (?i)는 GitHub이 주소로 보지 않는 httpſ까지 맞춰 쓰지 않는다.
const schemePattern = `[Hh][Tt][Tt][Pp][Ss]://`

var schemeRE = regexp.MustCompile(schemePattern)

// parse는 GitHub처럼 주소의 scheme을 대소문자 구분 없이 읽는다. 글자의 위치는 바뀌지 않는다.
func parse(source []byte) ast.Node {
	return markdown.Parse(text.NewReader(schemeRE.ReplaceAllFunc(source, bytes.ToLower)))
}

var (
	// GitHub은 $가 바로 앞에 붙은 인라인 코드부터 $가 바로 뒤에 붙은 인라인 코드까지를 한 수식으로 읽는다. 사이의 글과 다른 코드도 수식이 된다.
	mathRE = regexp.MustCompile(dollarPattern + "`.*`" + `\\?` + dollarPattern)
	// 언어가 math인 코드 블록. GitHub이 받지 않는 `Math`와 `math,x`도 함께 본다.
	mathInfoRE = regexp.MustCompile(`(?i)^\s*math\b`)
)

const dollarPattern = `(?:\$|&(?:#0*36|#[xX]0*24|dollar);)`

// plainParts는 GitHub이 코드로 보이는 부분을 뺀 글마다 f를 부르고 그 결과로 바꾼 글을 돌려준다.
// 수식 안의 코드는 GitHub이 멘션과 참조를 찾으므로 빼지 않는다. in은 그 글에 쓸 규칙이다.
func (r rules) plainParts(s string, f func(in rules, part string) string) string {
	type span struct {
		from, to int
		math     bool
	}
	var code []span
	source := []byte(s)
	formulas := mathRE.FindAllStringIndex(s, -1)
	inFormula := func(from, to int) bool {
		return slices.ContainsFunc(formulas, func(m []int) bool { return m[0] <= from && to <= m[1] })
	}
	walk(parse(source), func(n ast.Node) {
		switch n := n.(type) {
		case *ast.CodeBlock:
			for _, seg := range n.Lines().Sliced(0, n.Lines().Len()) {
				code = append(code, span{seg.Start, seg.Stop, false})
			}
		case *ast.FencedCodeBlock:
			math := n.Info != nil && mathInfoRE.MatchString(html.UnescapeString(string(n.Info.Segment.Value(source))))
			for _, seg := range n.Lines().Sliced(0, n.Lines().Len()) {
				code = append(code, span{seg.Start, seg.Stop, math})
			}
		case *ast.CodeSpan:
			if _, _, ok := codeLine(n, source); !ok {
				return
			}
			for c := n.FirstChild(); c != nil; c = c.NextSibling() {
				if t, ok := c.(*ast.Text); ok {
					from, to := t.Segment.Start, t.Segment.Stop
					code = append(code, span{from, to, inFormula(from, to)})
				}
			}
		}
	})
	slices.SortFunc(code, func(a, b span) int { return cmp.Compare(a.from, b.from) })
	var b strings.Builder
	last := 0
	plain := func(to int) {
		in := r
		if inFormula(last, to) {
			in = r.math(false)
		}
		b.WriteString(f(in, s[last:to]))
		last = to
	}
	for _, c := range code {
		if c.from < last {
			continue
		}
		plain(c.from)
		if c.math {
			b.WriteString(f(r.math(true), s[c.from:c.to]))
		} else {
			b.WriteString(s[c.from:c.to])
		}
		last = c.to
	}
	plain(len(s))
	return b.String()
}

// 표의 머리글 아래 줄.
var tableRE = regexp.MustCompile(`(?m)^[ \t>|:*+0-9.)-]*(?:[|:][ \t]*-|-[ \t]*[|:])[ \t|:-]*$`)

// codeLine은 인라인 코드의 ` 까지 넣은 범위와, GitHub도 코드로 볼지를 돌려준다. 여러 줄이면 GitHub이 그 사이에서
// 문단을 나눌 수 있고(HTML 줄), 표의 줄이면 코드 안의 |에서 칸을 나눌 수 있다.
func codeLine(n *ast.CodeSpan, source []byte) (from, to int, ok bool) {
	first, ok := n.FirstChild().(*ast.Text)
	if !ok {
		return 0, 0, false
	}
	from, to = first.Segment.Start, n.LastChild().(*ast.Text).Segment.Stop
	for from > 0 && source[from-1] != '`' {
		from--
	}
	for to < len(source) && source[to] != '`' {
		to++
	}
	code := string(source[from:to])
	ok = !strings.Contains(code, "\n")
	if strings.Contains(strings.ReplaceAll(code, `\|`, ""), "|") {
		block := source[:from]
		ok = ok && !tableRE.Match(block[max(bytes.LastIndex(block, []byte("\n\n")), 0):])
	}
	for from > 0 && source[from-1] == '`' {
		from--
	}
	for to < len(source) && source[to] == '`' {
		to++
	}
	return from, to, ok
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
	walk(parse(source), func(n ast.Node) {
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

var (
	escapedRE   = regexp.MustCompile(`\\[!-/:-@\[-\x60{-~]|&[#A-Za-z0-9]+;`)
	shownURLRE  = regexp.MustCompile(schemePattern + `[^\s<]*`)
	shownHostRE = regexp.MustCompile(schemePattern + `[^\s</?#]*[/?#]?`)
)

// 다시 검사할 때 링크 문법이나 엔티티로 보지 않게 바꾸는 글자.
var inert = strings.NewReplacer("<", "＜", ">", "＞", "&", "＆", "[", "［", "]", "］")

// shownText는 GitHub이 멘션, 참조, 메일 주소를 찾는 글이다. 코드와 `[글](주소)`의 주소를 뺀다.
// 강조 표시는 글을 나눈다. 이스케이프와 엔티티는 그대로라 decode로 푼다.
func shownText(source []byte) []string {
	var lines []string
	walk(parse(source), func(n ast.Node) {
		if n.Parent() == nil || n.Parent().Kind() == ast.KindCodeSpan {
			return
		}
		switch n := n.(type) {
		case *ast.Text:
			value := string(n.Segment.Value(source))
			if prev, ok := n.PreviousSibling().(*ast.Text); ok && !prev.SoftLineBreak() && !prev.HardLineBreak() {
				lines[len(lines)-1] += value
			} else {
				lines = append(lines, value)
			}
		case *ast.AutoLink: // 앞뒤 글과 붙여 보면 다른 주소가 된다
			lines = append(lines, string(n.Label(source)))
		}
	})
	return lines
}

// decode는 이스케이프와 엔티티를 풀고 다시 검사할 때 문법으로 보일 글자를 바꾼다.
func decode(line string) string {
	return inert.Replace(escapedRE.ReplaceAllStringFunc(line, func(m string) string {
		if m[0] == '\\' {
			return m[1:]
		}
		return html.UnescapeString(m)
	}))
}

// escapeTicks는 코드를 열거나 닫지 않는 `와 codeLine이 코드로 보지 않는 인라인 코드의 `를 이스케이프한다. GitHub은 한 문단에 짝이 없는 `가 있으면
// 두 번째 코드부터 코드로 보지 않아, 검사하지 않은 코드 안의 글이 링크나 멘션이 된다.
func escapeTicks(s string) string {
	source := []byte(s)
	var ticks []int
	walk(parse(source), func(n ast.Node) {
		from, to := 0, 0
		switch n := n.(type) {
		case *ast.Text:
			if n.Parent().Kind() != ast.KindCodeSpan {
				from, to = n.Segment.Start, n.Segment.Stop
			}
		case *ast.CodeSpan:
			if start, stop, ok := codeLine(n, source); !ok {
				from, to = start, stop
			}
		}
		escaped := false
		for i := from; i < to; i++ {
			if source[i] == '`' && !escaped {
				ticks = append(ticks, i)
			}
			escaped = source[i] == '\\' && !escaped
		}
	})
	slices.Sort(ticks)
	var b strings.Builder
	last := 0
	for _, i := range ticks {
		b.WriteString(s[last:i] + `\`)
		last = i
	}
	return b.String() + s[last:]
}

func (r rules) cleanMarkdown(s string) string { return escapeTicks(r.plainParts(s, rules.clean)) }

// residue는 바꾼 글을 다시 해석해 지웠어야 할 것이 남았는지 본다. 바꾸는 동안 코드의 경계가 움직인 경우를 여기서 막는다.
func (r rules) residue(s string) error {
	var err error
	left := func(what string) { err = reject(ruleResidue, "지울 수 없음: %s", what) }
	source := []byte(s)
	walk(parse(source), func(n ast.Node) {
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
			if n.AutoLinkType == ast.AutoLinkURL && !r.allows(strings.TrimRight(string(n.URL(source)), afterAddress)) {
				left("링크")
			}
			_, host, _ := strings.Cut(string(n.Label(source)), "@")
			if n.AutoLinkType == ast.AutoLinkEmail && !r.allowsMail(host) {
				left("메일 링크")
			}
		}
	})
	// 앞에서 만든 &lt;를 다시 바꾸지 않도록 &를 다른 글자로 두고, 한 번 더 바꿔도 같은지 본다.
	r.plainParts(s, func(in rules, part string) string {
		part = strings.ReplaceAll(part, "&", "＆")
		if in.clean(part) != part {
			left("링크나 멘션")
		}
		return part
	})
	if escapeTicks(s) != s {
		left("짝이 없는 `")
	}
	// 이스케이프나 엔티티로 적은 것은 원문에 보이지 않아 푼 글도 같은 방법으로 본다.
	lines := shownText(source)
	// GitHub은 짝이 없는 [ 뒤에서는 주소를 링크로 만들지 않아 주소 안의 메일 주소, 멘션, 참조가 링크가 된다.
	bracket := slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, "[") })
	for _, line := range lines {
		if bracket {
			line = shownHostRE.ReplaceAllString(line, "https ")
		} else {
			line = shownURLRE.ReplaceAllString(line, " ")
		}
		// 주소를 뺀 뒤에 푼다. `https\://`는 풀면 주소처럼 보이지만 GitHub은 링크로 만들지 않고 그 안에서 멘션을 찾는다.
		line = strings.ReplaceAll(decode(line), "://", "：//")
		if r.clean(line) != line {
			left("주소 안의 멘션이나 참조")
		}
		// clean이 남긴 이 저장소의 참조도 뒤에 글자가 붙으면 메일 주소의 일부가 된다. `저장소@SHA_evil.example`
		for _, m := range emailRE.FindAllStringSubmatchIndex(line, -1) {
			if !hostEndRE.MatchString(line[m[1]:]) && !r.allowsMail(line[m[2]:m[3]]) {
				left("메일 링크")
			}
		}
	}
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
