package publish

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bot-loop/bot-approval/signature"
	"github.com/bot-loop/bot-record/record"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/bot-loop/bot-runtime/runrecord"
	"github.com/bot-loop/bot-runtime/task"
)

const (
	reviewAction = "post_review_comment"
	maxComments  = 30 // 정의의 comment_count 규칙
)

// ReviewDefinition은 bot-loop/ontology의 actions/post_review_comment.yaml이다. 승인 카드를 다시 만드는 데 쓴다.
// 발급 쪽에서 받지 않고 여기 고정한다. 정의가 바뀌면 registry/actions.json과 함께 고친다.
var ReviewDefinition = signature.ActionDef{
	Action: reviewAction, Version: "a664643c393e7804",
	Description: "PR에 리뷰 요약과 줄 지적을 게시한다",
	Risk:        "low", RevertKind: "action", RevertAction: "dismiss_review_comment",
	Params: []signature.ParamDef{
		{Name: "pr", Type: "object_ref"}, {Name: "head_sha", Type: "sha"},
		{Name: "comments", Type: "attachment"}, {Name: "summary", Type: "markdown"},
	},
}

// NewVerifier는 게시기가 실행하는 액션 하나의 승인 문서만 통과시킨다. keys는 key_id → base64url 공개 키다.
func NewVerifier(keys map[string]string) (*signature.Verifier, error) {
	defs, err := signature.NewActionDefs(ReviewDefinition)
	if err != nil {
		return nil, err
	}
	return signature.NewVerifier(signature.VerifierConfig{
		Keys: keys, MinApprovers: 1, Actions: defs,
		MaxTTL: 30 * time.Minute, ClockSkew: time.Minute, // 정의의 expires_in
	})
}

// Approved는 승인된 리뷰 하나의 게시 요청이다.
type Approved struct {
	BotID string `json:"bot_id"`
	// Task는 이 제안을 낸 실행이다. GitHub Actions에서 도는 봇만 비운다.
	Task        *task.Task        `json:"task,omitempty"`
	Envelope    []byte            `json:"envelope"`    // 승인 문서 v2 봉투의 바이트
	Attachments map[string][]byte `json:"attachments"` // 이름 → 내용
}

// PublishApproved는 서명된 승인 문서의 리뷰를 PR에 올리고 리뷰 id를 돌려준다.
// 오류와 함께 돌려준 id의 리뷰는 올라가 있다.
func (p *Publisher) PublishApproved(ctx context.Context, a Approved) (string, error) {
	now := time.Now
	if p.now != nil {
		now = p.now
	}
	verified, err := p.Verifier.Verify(a.Envelope, now())
	if err != nil {
		return "", reject(ruleApproval, "%v", err)
	}
	doc := verified.Payload
	if doc.Action != reviewAction {
		return "", reject(ruleApproval, "게시기가 실행하지 않는 액션 %s", doc.Action)
	}
	def := p.Index.Bot(a.BotID)
	if def == nil || !slices.Contains(def.Actions, doc.Action) {
		return "", reject(ruleBot, "봇 %s의 켜진 정의에 %s가 없음", a.BotID, doc.Action)
	}
	// 리뷰는 언제나 PR의 외부 글을 읽은 실행이 낸다.
	if err := task.CheckApprovers([]string{task.OriginExternalWorker}, doc.Action, doc.ActionTypeVersion, doc.Approvers); err != nil {
		return "", reject(ruleApproval, "%v", err)
	}
	r, err := reviewOf(doc, a.Attachments)
	if err != nil {
		return "", err
	}
	target, err := p.pullRequest(ctx, a, doc.Target, def.Kind == "external" && def.External.RunsOn == "github_actions")
	if err != nil {
		return "", err
	}
	text := rules{target: target, maxChars: serviceMax["github"], linkHosts: []string{"github.com"}}
	if r.Body, err = text.check(r.Body); err != nil {
		return "", err
	}
	for i := range r.Comments {
		if r.Comments[i].Body, err = text.check(r.Comments[i].Body); err != nil {
			return "", err
		}
	}
	if err := p.allow(ctx, a.BotID, doc.Approvers); err != nil {
		return "", err
	}
	id, err := p.once(ctx, claim{key: "proposal:" + doc.ProposalID, nonce: doc.Nonce, botID: a.BotID}, func(ctx context.Context) (string, error) {
		return p.GitHub.postReview(ctx, target.Repository, target.Number, r)
	})
	if err != nil {
		return "", err
	}
	// 다시 읽기에 실패해도 리뷰는 올라가 있다. id가 기록에 없으면 dismiss_review_comment로 철회할 수 없다.
	runrecord.Set(ctx, record.Span{record.ProposalID: doc.ProposalID, runrecord.ExternalRef: id})
	return id, p.GitHub.readback(ctx, target.Repository, target.Number, id, r)
}

// reviewOf는 승인 문서와 첨부에서 리뷰를 만든다.
func reviewOf(doc signature.Payload, files map[string][]byte) (review, error) {
	params := map[string]string{}
	for _, param := range doc.Params {
		if value, ok := param.StringValue(); ok {
			params[param.Name()] = value
		}
	}
	switch {
	case params["pr"] != doc.Target:
		return review{}, reject(ruleApproval, "pr이 승인 문서의 대상과 다름")
	case params["head_sha"] == "" || params["head_sha"] != doc.BoundSHA:
		return review{}, reject(ruleApproval, "head_sha가 승인한 커밋과 다름")
	case strings.TrimSpace(params["summary"]) == "":
		return review{}, reject(ruleApproval, "summary가 비어 있음")
	case len(doc.Attachments) != 1 || doc.Attachments[0].Name != params["comments"]:
		return review{}, reject(ruleAttachment, "첨부는 comments 하나여야 함")
	}
	want, data := doc.Attachments[0], files[params["comments"]]
	if sum := sha256.Sum256(data); int64(len(data)) != want.Size || hex.EncodeToString(sum[:]) != want.SHA256 {
		return review{}, reject(ruleAttachment, "%s의 크기나 해시가 승인 문서와 다름", want.Name)
	}
	r := review{CommitID: doc.BoundSHA, Event: "COMMENT", Body: params["summary"]}
	if err := json.Unmarshal(data, &r.Comments, json.RejectUnknownMembers(true)); err != nil || r.Comments == nil {
		return review{}, reject(ruleAttachment, "%s가 줄 지적 배열이 아님", want.Name)
	}
	if len(r.Comments) > maxComments {
		return review{}, reject(ruleAttachment, "줄 지적 %d개. 상한은 %d개", len(r.Comments), maxComments)
	}
	return r, nil
}

// pullRequest는 승인 문서의 대상 pr:<저장소>#<번호>를 읽는다. 저장소는 소유자/이름이나 GitHub node id다.
// 실행을 부른 PR과 다르면 거부한다.
func (p *Publisher) pullRequest(ctx context.Context, a Approved, id string, fromActions bool) (task.Target, error) {
	rest, isPR := strings.CutPrefix(id, "pr:")
	repository, digits, _ := strings.Cut(rest, "#")
	number, err := strconv.ParseInt(digits, 10, 64)
	if !isPR || repository == "" || err != nil || number < 1 {
		return task.Target{}, reject(ruleApproval, "대상이 PR이 아님")
	}
	var from *task.Target
	if a.Task != nil && a.Task.BotID == a.BotID {
		run, err := p.origin(ctx, *a.Task)
		if err != nil {
			return task.Target{}, err
		}
		from = run.ReplyTo
	}
	if from == nil && (a.Task != nil || !fromActions) {
		return task.Target{}, reject(rulePlace, "제안한 실행을 부른 PR을 알 수 없음")
	}
	if !strings.Contains(repository, "/") {
		if repository, err = p.GitHub.repositoryName(ctx, repository); err != nil {
			return task.Target{}, err
		}
	}
	if from != nil && (from.Kind != "github" || !strings.EqualFold(from.Repository, repository) || from.Number != number) {
		return task.Target{}, reject(rulePlace, "승인 문서의 PR이 실행을 부른 PR과 다름")
	}
	return task.Target{Kind: "github", Repository: repository, Number: number}, nil
}

// claim은 게시 하나를 가리킨다. nonce는 승인 문서로 올릴 때만 있다.
type claim struct{ key, nonce, botID string }

// ledger는 무엇을 올렸는지 남긴다.
type ledger interface {
	// Claim은 처음 부른 쪽에만 fresh를 준다. 이미 올렸으면 그 ref를 준다.
	Claim(ctx context.Context, c claim) (ref string, fresh bool, err error)
	Sent(ctx context.Context, c claim, ref string) error
	Release(ctx context.Context, c claim) error
}

// once는 c를 먼저 차지한 때만 post를 부른다. 올라가지 않은 것이 확실한 실패일 때만 자리를 돌려놓는다.
func (p *Publisher) once(ctx context.Context, c claim, post func(context.Context) (string, error)) (string, error) {
	ref, fresh, err := p.Once.Claim(ctx, c)
	switch {
	case err != nil:
		return "", err
	case ref != "":
		return ref, nil
	case !fresh:
		return "", fmt.Errorf("%w: %s를 보내다 멈춘 기록이 있음", errUnknown, c.key)
	}
	ref, err = post(ctx)
	// 보낸 뒤에 취소돼도 결과는 남긴다.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), requestTimeout)
	defer cancel()
	var unsent *sendError
	switch {
	case errors.As(err, &unsent):
		if released := p.Once.Release(ctx, c); released != nil {
			return "", fmt.Errorf("%w: %w: %w", errUnknown, err, released) // 자리가 남아 다시 보낼 수 없다
		}
		return "", err
	case err != nil:
		return "", err
	}
	if err := p.Once.Sent(ctx, c, ref); err != nil {
		return "", fmt.Errorf("%w: %s로 올렸지만 남기지 못함: %w", errUnknown, ref, err)
	}
	return ref, nil
}

// Once는 publication 표다.
type Once struct{ pool *pgxpool.Pool }

// OpenOnce는 연결 풀을 열고 표를 읽을 수 있는지 확인한다.
func OpenOnce(ctx context.Context, connString string) (*Once, error) {
	pool, err := pgxpool.New(ctx, connString)
	if err != nil {
		return nil, fmt.Errorf("publish: 연결 설정: %w", err)
	}
	if _, err := pool.Exec(ctx, "SELECT key, nonce, bot_id, external_ref, sent_at FROM publication LIMIT 0"); err != nil {
		pool.Close()
		return nil, fmt.Errorf("publish: 게시 기록 표: %w", err)
	}
	return &Once{pool}, nil
}

// Close는 연결 풀을 닫는다.
func (o *Once) Close() { o.pool.Close() }

// Claim은 행을 넣은 쪽에만 fresh를 준다. nonce만 겹치면 다른 제안이 같은 승인 문서를 쓴 것이라 거부한다.
func (o *Once) Claim(ctx context.Context, c claim) (ref string, fresh bool, err error) {
	tag, err := o.pool.Exec(ctx,
		"INSERT INTO publication (key, nonce, bot_id) VALUES ($1, nullif($2, ''), $3) ON CONFLICT DO NOTHING", c.key, c.nonce, c.botID)
	if err != nil {
		return "", false, fmt.Errorf("publish: 게시 차지: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return "", true, nil
	}
	var key string
	err = o.pool.QueryRow(ctx, `
SELECT key, coalesce(external_ref, '') FROM publication
 WHERE key = $1 OR nonce = nullif($2, '') ORDER BY key = $1 DESC LIMIT 1`, c.key, c.nonce).Scan(&key, &ref)
	if err != nil { // 그 사이 다른 시도가 행을 지웠어도 여기로 온다. 다시 시도하면 차지한다
		return "", false, fmt.Errorf("publish: 게시 기록 읽기: %w", err)
	}
	if key != c.key {
		return "", false, reject(ruleApproval, "이미 쓴 nonce")
	}
	return ref, false, nil
}

// Sent는 올린 글의 id를 남긴다.
func (o *Once) Sent(ctx context.Context, c claim, ref string) error {
	return o.one(ctx, "UPDATE publication SET external_ref = $2, sent_at = now() WHERE key = $1 AND external_ref IS NULL", c.key, ref)
}

// Release는 보내지 않은 게시의 행을 지운다.
func (o *Once) Release(ctx context.Context, c claim) error {
	return o.one(ctx, "DELETE FROM publication WHERE key = $1 AND external_ref IS NULL", c.key)
}

func (o *Once) one(ctx context.Context, sql string, args ...any) error {
	tag, err := o.pool.Exec(ctx, sql, args...)
	if err == nil && tag.RowsAffected() != 1 {
		err = errors.New("차지한 행이 없음")
	}
	if err != nil {
		return fmt.Errorf("publish: 게시 기록: %w", err)
	}
	return nil
}
