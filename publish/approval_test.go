package publish

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bot-loop/bot-approval/signature"
	"github.com/bot-loop/bot-record/record"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	"github.com/bot-loop/bot-runtime/registry"
	"github.com/bot-loop/bot-runtime/runrecord"
	"github.com/bot-loop/bot-runtime/task"
)

// 벡터의 키는 RFC 8032 7.1 TEST 1의 공개 시험 키다. 실제 키가 아니다.
const (
	vectorKeyID = "bot-approval-test"
	vectorSeed  = "9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60"
	vectorPub   = "d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a"
	// bot-loop/bot-guard의 testdata/approval/v2/vectors.json과 같은 내용이다.
	vectorsSHA256 = "9558410af91c61d05642110c5f7a0d3eace39fbbb0789360f78632ddba3eaa46"
	vectorNow     = 1800000010
	headSHA       = "0123456789abcdef0123456789abcdef01234567"
)

type vector struct {
	Name         string `json:"name"`
	Envelope     string `json:"envelope"`
	Now          int64  `json:"now"`
	MinApprovers int    `json:"min_approvers"`
	Expect       string `json:"expect"`
}

func vectors(t *testing.T) (signature.ActionDefs, []vector) {
	t.Helper()
	data, err := os.ReadFile("testdata/approval-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != vectorsSHA256 {
		t.Fatal("벡터가 공용 벡터와 다름")
	}
	var file struct {
		Defs []struct {
			Action       string               `json:"action"`
			Version      string               `json:"version"`
			Description  string               `json:"description"`
			Risk         string               `json:"risk"`
			RevertKind   string               `json:"revert_kind"`
			RevertAction string               `json:"revert_action"`
			Params       []signature.ParamDef `json:"params"`
		} `json:"defs"`
		Vectors []vector `json:"vectors"`
	}
	if err := json.Unmarshal(data, &file, json.MatchCaseInsensitiveNames(true)); err != nil {
		t.Fatal(err)
	}
	var defs []signature.ActionDef
	for _, d := range file.Defs {
		defs = append(defs, signature.ActionDef(d))
	}
	out, err := signature.NewActionDefs(defs...)
	if err != nil {
		t.Fatal(err)
	}
	return out, file.Vectors
}

func publicKeys(t *testing.T) map[string]string {
	t.Helper()
	pub, err := hex.DecodeString(vectorPub)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{vectorKeyID: base64.RawURLEncoding.EncodeToString(pub)}
}

// vectorVerifier는 벡터의 정의와 키를 쓴다. 벡터의 만료는 운영 설정보다 길다.
func vectorVerifier(t *testing.T, minApprovers int) *signature.Verifier {
	t.Helper()
	defs, _ := vectors(t)
	v, err := signature.NewVerifier(signature.VerifierConfig{
		Keys: publicKeys(t), MinApprovers: minApprovers, MaxTTL: 24 * time.Hour, ClockSkew: time.Minute, Actions: defs,
	})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// reviewServer는 리뷰를 받아 다시 읽을 때 그대로 돌려준다.
func reviewServer(t *testing.T) *server {
	t.Helper()
	var mu sync.Mutex
	var posted review
	return serve(t, func(w http.ResponseWriter, r request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.line == "POST /graphql":
			answerGitHub(w, 200, `{"data":{"node":{"nameWithOwner":"bot-loop/bot-guard"}}}`)
		case strings.HasPrefix(r.line, "POST "):
			posted = review{}
			if err := json.Unmarshal([]byte(r.body), &posted); err != nil {
				t.Error(err)
			}
			answerGitHub(w, 200, `{"id":900}`)
		case strings.HasSuffix(r.line, "/comments?per_page=100"):
			answerGitHub(w, 200, "["+strings.TrimSuffix(strings.Repeat("{},", len(posted.Comments)), ",")+"]")
		default:
			data, err := json.Marshal(map[string]string{"state": "COMMENTED", "commit_id": posted.CommitID, "body": posted.Body})
			if err != nil {
				t.Error(err)
			}
			answerGitHub(w, 200, string(data))
		}
	})
}

func reviewPublisher(t *testing.T, s *server) *Publisher {
	t.Helper()
	p := publisher(t, map[string]string{"review-bot": actionsReviewBot}, nil, nil, s)
	p.now = func() time.Time { return time.Unix(vectorNow, 0) }
	return p
}

const policyVector = "정책 승인과 첨부"

func envelope(t *testing.T, name string) []byte {
	t.Helper()
	_, all := vectors(t)
	for _, v := range all {
		if v.Name == name {
			return []byte(v.Envelope)
		}
	}
	t.Fatalf("벡터 %q 없음", name)
	return nil
}

func approved(t *testing.T) Approved {
	t.Helper()
	return Approved{BotID: "review-bot", Envelope: envelope(t, policyVector), Attachments: map[string][]byte{"comments.json": []byte("[]")}}
}

func TestPublishApproved_Policy(t *testing.T) {
	s := reviewServer(t)
	p := reviewPublisher(t, s)
	id, err := p.PublishApproved(t.Context(), approved(t))
	if err != nil || id != "900" {
		t.Fatalf("%q %v", id, err)
	}
	want := request{"POST /repos/bot-loop/bot-guard/pulls/24/reviews", "Bearer test-token", `{"commit_id":"` + headSHA + `","event":"COMMENT","body":"요약"}`}
	if got := s.posts(); len(got) != 1 || got[0] != want {
		t.Errorf("요청 %+v", got)
	}
	if len(s.requests) != 3 {
		t.Errorf("다시 읽지 않음: %+v", s.requests)
	}
}

// 공용 벡터 가운데 게시되는 것은 유효한 리뷰 문서 하나뿐이다. 나머지는 요청을 보내지 않는다.
func TestPublishApproved_Vectors(t *testing.T) {
	_, all := vectors(t)
	if len(all) != 59 {
		t.Fatalf("벡터 %d개", len(all))
	}
	for _, v := range all {
		t.Run(v.Name, func(t *testing.T) {
			s := reviewServer(t)
			p := reviewPublisher(t, s)
			p.Verifier = vectorVerifier(t, v.MinApprovers)
			p.now = func() time.Time { return time.Unix(v.Now, 0) }
			a := approved(t)
			a.Envelope = []byte(v.Envelope)
			_, err := p.PublishApproved(t.Context(), a)
			if v.Name == policyVector {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			wantRule(t, err, ruleApproval)
			if v.Expect != "ok" && (err == nil || !strings.Contains(err.Error(), v.Expect)) {
				t.Errorf("오류 %v, 기대 %s", err, v.Expect)
			}
			if len(s.requests) != 0 {
				t.Errorf("요청을 보냄: %+v", s.requests)
			}
		})
	}
}

func TestPublishApproved_Unsigned(t *testing.T) {
	s := reviewServer(t)
	p := reviewPublisher(t, s)
	_, payload := split(t, envelope(t, policyVector))
	for name, data := range map[string]string{
		"문서 없음": "",
		"서명 없음": `{"v":2,"key_id":"bot-approval-test","payload":"` + payload + `"}`,
		"빈 서명":  `{"v":2,"key_id":"bot-approval-test","payload":"` + payload + `","sig":""}`,
		"0인 서명": `{"v":2,"key_id":"bot-approval-test","payload":"` + payload + `","sig":"` + strings.Repeat("A", 86) + `"}`,
		"모르는 키": strings.Replace(string(envelope(t, policyVector)), vectorKeyID, "other-key", 1),
		"페이로드만": `{"action":"post_review_comment"}`,
	} {
		a := approved(t)
		a.Envelope = []byte(data)
		if _, err := p.PublishApproved(t.Context(), a); err == nil {
			t.Errorf("%s: 통과함", name)
		} else {
			wantRule(t, err, ruleApproval)
		}
	}
	if len(s.requests) != 0 {
		t.Errorf("요청을 보냄: %+v", s.requests)
	}
}

func split(t *testing.T, data []byte) (doc signature.Payload, payload string) {
	t.Helper()
	var e struct {
		Payload string `json:"payload"`
	}
	if err := json.Unmarshal(data, &e); err != nil {
		t.Fatal(err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(e.Payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc, e.Payload
}

// signed는 유효한 문서를 고쳐 다시 서명한다. 서명과 카드가 맞는 문서도 게시기의 규칙을 지켜야 한다.
func signed(t *testing.T, change func(doc *signature.Payload, params map[string]string)) []byte {
	t.Helper()
	doc, _ := split(t, envelope(t, policyVector))
	params := map[string]string{}
	for _, p := range doc.Params {
		params[p.Name()], _ = p.StringValue()
	}
	change(&doc, params)
	doc.Params = nil
	for _, name := range []string{"pr", "head_sha", "comments", "summary"} {
		if value, ok := params[name]; ok {
			doc.Params = append(doc.Params, signature.StringParam(name, value))
		}
	}
	defs, _ := vectors(t)
	def, _ := defs.Get(doc.Action, doc.ActionTypeVersion)
	card, err := signature.NewCard(def, signature.CardInput{
		Target: doc.Target, BoundSHA: doc.BoundSHA, Reason: doc.Reason, Params: doc.Params, Attachments: doc.Attachments,
	})
	if err != nil {
		t.Fatal(err)
	}
	if doc.CardSHA256, err = card.SHA256(); err != nil {
		t.Fatal(err)
	}
	seed, err := hex.DecodeString(vectorSeed)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := signature.New(signature.Config{KeyID: vectorKeyID, Seed: seed, MaxTTL: 24 * time.Hour, Actions: defs})
	if err != nil {
		t.Fatal(err)
	}
	out, err := signer.Sign(doc)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func attach(doc *signature.Payload, data []byte) {
	sum := sha256.Sum256(data)
	doc.Attachments = []signature.Attachment{{Name: "comments.json", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data))}}
}

func comments(n int, body string) []byte {
	one := `{"path":"a.go","line":3,"side":"RIGHT","body":"` + body + `"}`
	return []byte("[" + strings.TrimSuffix(strings.Repeat(one+",", n), ",") + "]")
}

func TestPublishApproved_Rules(t *testing.T) {
	type change = func(doc *signature.Payload, params map[string]string)
	for name, c := range map[string]struct {
		change change
		data   []byte // 첨부. 승인 문서에 해시를 묶는다
		rule   string
	}{
		"줄 지적 30개":  {nil, comments(30, "지적"), ""},
		"줄 지적 31개":  {nil, comments(31, "지적"), ruleAttachment},
		"배열이 아님":    {nil, []byte(`{"path":"a.go"}`), ruleAttachment},
		"null":      {nil, []byte(`null`), ruleAttachment},
		"모르는 필드":    {nil, []byte(`[{"path":"a.go","in_reply_to":1}]`), ruleAttachment},
		"지적의 비밀값":   {nil, comments(1, fakeToken), ruleSecret},
		"요약의 비밀값":   {func(_ *signature.Payload, p map[string]string) { p["summary"] = fakeToken }, nil, ruleSecret},
		"빈 요약":      {func(_ *signature.Payload, p map[string]string) { p["summary"] = " " }, nil, ruleApproval},
		"대상과 다른 pr": {func(_ *signature.Payload, p map[string]string) { p["pr"] = "pr:bot-loop/other#1" }, nil, ruleApproval},
		"승인과 다른 커밋": {func(_ *signature.Payload, p map[string]string) { p["head_sha"] = strings.Repeat("a", 40) }, nil, ruleApproval},
		"묶인 커밋 없음":  {func(d *signature.Payload, p map[string]string) { d.BoundSHA = ""; delete(p, "head_sha") }, nil, ruleApproval},
		"PR이 아닌 대상": {func(d *signature.Payload, p map[string]string) { d.Target = "issue:x#1"; p["pr"] = d.Target }, nil, ruleApproval},
		"번호가 없는 대상": {func(d *signature.Payload, p map[string]string) { d.Target = "pr:bot-loop/x"; p["pr"] = d.Target }, nil, ruleApproval},
		"다른 이름의 첨부": {func(_ *signature.Payload, p map[string]string) { p["comments"] = "other.json" }, nil, ruleAttachment},
		"첨부가 둘인 문서": {func(d *signature.Payload, _ map[string]string) {
			d.Attachments = append(d.Attachments, signature.Attachment{Name: "extra.json", SHA256: strings.Repeat("a", 64), Size: 1})
		}, nil, ruleAttachment},
		"첨부 없는 문서":   {func(d *signature.Payload, _ map[string]string) { d.Attachments = nil }, nil, ruleAttachment},
		"사람 승인":      {func(d *signature.Payload, _ map[string]string) { d.Approvers = []string{"person:alice"} }, nil, ""},
		"node id 대상": {func(d *signature.Payload, p map[string]string) { d.Target = "pr:R_kgDOexample#24"; p["pr"] = d.Target }, nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			s := reviewServer(t)
			p := reviewPublisher(t, s)
			a := approved(t)
			a.Attachments["other.json"] = a.Attachments["comments.json"]
			a.Envelope = signed(t, func(doc *signature.Payload, params map[string]string) {
				if c.data != nil {
					attach(doc, c.data)
					a.Attachments["comments.json"] = c.data
				}
				if c.change != nil {
					c.change(doc, params)
				}
			})
			_, err := p.PublishApproved(t.Context(), a)
			if c.rule == "" {
				if err != nil {
					t.Fatal(err)
				}
				if posts := s.posts(); !strings.HasPrefix(posts[len(posts)-1].line, "POST /repos/bot-loop/bot-guard/pulls/24/") {
					t.Errorf("요청 %+v", posts)
				}
				return
			}
			wantRule(t, err, c.rule)
			if len(s.requests) != 0 {
				t.Errorf("요청을 보냄: %+v", s.requests)
			}
		})
	}
}

func TestPublishApproved_CleansText(t *testing.T) {
	s := reviewServer(t)
	p := reviewPublisher(t, s)
	a := approved(t)
	data := comments(1, "@alice https://evil.example/a https://github.com/bot-loop/bot-guard/pull/1")
	a.Attachments["comments.json"] = data
	a.Envelope = signed(t, func(doc *signature.Payload, params map[string]string) {
		attach(doc, data)
		params["summary"] = "![그림](https://github.com/bot-loop/bot-guard/a.png) https://github.com/evil/repo"
	})
	if _, err := p.PublishApproved(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	want := `{"commit_id":"` + headSHA + `","event":"COMMENT","body":"(이미지 제거됨) (링크 제거됨)","comments":[{"path":"a.go","line":3,"side":"RIGHT","body":"alice (링크 제거됨) https://github.com/bot-loop/bot-guard/pull/1"}]}`
	if got := s.posts(); got[0].body != want {
		t.Errorf("요청 %s\n기대 %s", got[0].body, want)
	}
}

func TestPublishApproved_Attachment(t *testing.T) {
	s := reviewServer(t)
	p := reviewPublisher(t, s)
	for name, files := range map[string]map[string][]byte{
		"없음":         nil,
		"크기가 같은 내용":  {"comments.json": []byte("{}")},
		"크기가 다른 내용":  {"comments.json": []byte("[ ]")},
		"이름이 다른 내용만": {"other.json": []byte("[]")},
	} {
		a := approved(t)
		a.Attachments = files
		_, err := p.PublishApproved(t.Context(), a)
		if err == nil {
			t.Errorf("%s: 통과함", name)
		}
		wantRule(t, err, ruleAttachment)
	}
	// 크기도 형식도 맞고 내용만 다른 지적
	a := approved(t)
	a.Envelope = signed(t, func(doc *signature.Payload, _ map[string]string) { attach(doc, comments(1, "지적")) })
	a.Attachments["comments.json"] = comments(1, "변경")
	_, err := p.PublishApproved(t.Context(), a)
	wantRule(t, err, ruleAttachment)
	if len(s.requests) != 0 {
		t.Errorf("요청을 보냄: %+v", s.requests)
	}
}

func TestPublishApproved_BotAndRevoked(t *testing.T) {
	s := reviewServer(t)
	p := reviewPublisher(t, s)
	p.Allow = func(_ context.Context, bot string, approvers []string) error {
		if bot != "review-bot" || len(approvers) != 1 || approvers[0] != "policy:post_review_comment@0123456789abcdef" {
			t.Errorf("%s %v", bot, approvers)
		}
		return task.ErrHumanApproval
	}
	_, err := p.PublishApproved(t.Context(), approved(t))
	wantRule(t, err, ruleRevoked)

	a := approved(t)
	a.BotID = "other-bot"
	_, err = p.PublishApproved(t.Context(), a)
	wantRule(t, err, ruleBot)

	p.Index = index(t, map[string]string{"review-bot": strings.Replace(actionsReviewBot, "[post_review_comment]", "[]", 1)})
	_, err = p.PublishApproved(t.Context(), approved(t))
	wantRule(t, err, ruleBot)
	if len(s.requests) != 0 {
		t.Errorf("요청을 보냄: %+v", s.requests)
	}
}

// 런타임이 실행한 봇의 리뷰는 그 실행을 부른 PR에만 올라간다.
func TestPublishApproved_PullRequestOfRun(t *testing.T) {
	s := reviewServer(t)
	p := publisher(t, map[string]string{"review-bot": runtimeReviewBot},
		fakeInbox{pullEvent("d-1", repo, 24), pullEvent("d-2", repo, 25)}, nil, s)
	p.now = func() time.Time { return time.Unix(vectorNow, 0) }
	runs := tasks(t, p)
	for name, c := range map[string]struct {
		run  *task.Task
		rule string
	}{
		"부른 PR":    {&runs[0], ""},
		"다른 PR":    {&runs[1], rulePlace},
		"작업 없음":    {nil, rulePlace},
		"꾸민 작업":    {func() *task.Task { forged := runs[1]; forged.ReplyTo = runs[0].ReplyTo; return &forged }(), rulePlace},
		"꾸민 작업 id": {func() *task.Task { forged := runs[0]; forged.TaskID += "x"; return &forged }(), rulePlace},
		"다른 봇 것":   {func() *task.Task { forged := runs[0]; forged.BotID = "other-bot"; return &forged }(), rulePlace},
	} {
		t.Run(name, func(t *testing.T) {
			before := len(s.posts())
			a := approved(t)
			a.Task = c.run
			_, err := p.PublishApproved(t.Context(), a)
			if c.rule == "" {
				if err != nil {
					t.Error(err)
				}
				return
			}
			wantRule(t, err, c.rule)
			if len(s.posts()) != before {
				t.Error("요청을 보냄")
			}
		})
	}
	// 저장소가 같은 이름이어도 작업의 저장소와 다르면 거부한다.
	a := approved(t)
	a.Task = &runs[0]
	a.Envelope = signed(t, func(doc *signature.Payload, params map[string]string) {
		doc.Target = "pr:bot-loop/other#24"
		params["pr"] = doc.Target
	})
	_, err := p.PublishApproved(t.Context(), a)
	wantRule(t, err, rulePlace)
}

func TestPublishApproved_Once(t *testing.T) {
	s := reviewServer(t)
	p := reviewPublisher(t, s)
	var wait sync.WaitGroup
	for range 8 {
		wait.Go(func() {
			if id, err := p.PublishApproved(t.Context(), approved(t)); id != "900" && !errors.Is(err, errUnknown) {
				t.Errorf("%q %v", id, err)
			}
		})
	}
	wait.Wait()
	// 올린 뒤에 다시 부르면 올리지 않고 같은 id를 돌려준다.
	if id, err := p.PublishApproved(t.Context(), approved(t)); id != "900" || err != nil {
		t.Errorf("%q %v", id, err)
	}
	if n := len(s.posts()); n != 1 {
		t.Errorf("리뷰 %d개", n)
	}
}

// 제안이 달라도 nonce가 같은 승인 문서는 한 번만 쓴다.
func TestPublishApproved_NonceOnce(t *testing.T) {
	s := reviewServer(t)
	publishNonceTwice(t, reviewPublisher(t, s), s)
}

func publishNonceTwice(t *testing.T, p *Publisher, s *server) {
	t.Helper()
	if _, err := p.PublishApproved(t.Context(), approved(t)); err != nil {
		t.Fatal(err)
	}
	a := approved(t)
	a.Envelope = signed(t, func(doc *signature.Payload, _ map[string]string) { doc.ProposalID += "x" })
	_, err := p.PublishApproved(t.Context(), a)
	wantRule(t, err, ruleApproval)
	if n := len(s.posts()); n != 1 {
		t.Errorf("리뷰 %d개", n)
	}
	// nonce가 다른 승인 문서는 막지 않는다.
	a.Envelope = signed(t, func(doc *signature.Payload, _ map[string]string) {
		doc.ProposalID += "y"
		doc.Nonce = strings.Repeat("a", len(doc.Nonce))
	})
	if _, err := p.PublishApproved(t.Context(), a); err != nil {
		t.Error(err)
	}
}

// mismatchServer는 리뷰를 받지만 다시 읽으면 다른 글을 준다.
func mismatchServer(t *testing.T) *server {
	t.Helper()
	return serve(t, func(w http.ResponseWriter, r request) {
		if strings.HasPrefix(r.line, "POST ") {
			answerGitHub(w, 200, `{"id":900}`)
		} else if strings.Contains(r.line, "/comments") {
			answerGitHub(w, 200, `[]`)
		} else {
			answerGitHub(w, 200, `{"state":"COMMENTED","commit_id":"`+headSHA+`","body":"다른 글"}`)
		}
	})
}

func TestPublishApproved_ReadbackMismatch(t *testing.T) {
	if _, err := reviewPublisher(t, mismatchServer(t)).PublishApproved(t.Context(), approved(t)); !errors.Is(err, errReadback) {
		t.Error(err)
	}
}

// 게시한 실행의 기록에 올린 리뷰의 id가 남는다. 다시 읽은 결과가 달라 실패한 실행도 리뷰는 올라가 있다.
func TestPublishApproved_RecordsReviewID(t *testing.T) {
	refused := serve(t, func(w http.ResponseWriter, _ request) { answerGitHub(w, 422, `{}`) })
	again := reviewPublisher(t, reviewServer(t))
	if _, err := again.PublishApproved(t.Context(), approved(t)); err != nil {
		t.Fatal(err)
	}
	doc, _ := split(t, approved(t).Envelope)
	for name, c := range map[string]struct {
		p       *Publisher
		ref     any // bot.external_ref. review_of_pr이 글자 그대로 비교하므로 문자열이다
		errType string
	}{
		"올림":          {reviewPublisher(t, reviewServer(t)), "900", ""},
		"이미 올린 리뷰":    {again, "900", ""},
		"다시 읽은 값이 다름": {reviewPublisher(t, mismatchServer(t)), "900", ErrTypeReadback},
		"올리지 못함":      {reviewPublisher(t, refused), nil, ErrTypeRefused},
	} {
		t.Run(name, func(t *testing.T) {
			attrs, receipt, err := recordedRun(t, c.p, approved(t))
			var app *temporal.ApplicationError
			if c.errType == "" && (err != nil || receipt.Ref != c.ref) || c.errType != "" && (!errors.As(err, &app) || app.Type() != c.errType) {
				t.Fatalf("%+v %v", receipt, err)
			}
			if got := attrs[runrecord.ExternalRef]; got != c.ref {
				t.Errorf("%s = %v, 기대값 %v", runrecord.ExternalRef, got, c.ref)
			}
			if c.ref != nil && attrs[record.ProposalID] != doc.ProposalID {
				t.Errorf("%s = %v, 기대값 %s", record.ProposalID, attrs[record.ProposalID], doc.ProposalID)
			}
		})
	}
}

// readServer는 리뷰를 받고, 다시 읽는 요청이 n번째면 fail이 준 상태 코드로 답한다. 0이면 올린 리뷰를 준다.
func readServer(t *testing.T, fail func(n int, line string) int) *server {
	t.Helper()
	ok := reviewServer(t).Config.Handler
	var mu sync.Mutex
	reads := 0
	return serve(t, func(w http.ResponseWriter, r request) {
		if !strings.HasPrefix(r.line, "POST ") {
			mu.Lock()
			reads++
			code := fail(reads, r.line)
			mu.Unlock()
			if code != 0 {
				if code == http.StatusTooManyRequests {
					w.Header().Set("Retry-After", "7")
				}
				answerGitHub(w, code, `{}`)
				return
			}
		}
		method, url, _ := strings.Cut(r.line, " ")
		ok.ServeHTTP(w, httptest.NewRequest(method, url, strings.NewReader(r.body)))
	})
}

// 다시 읽기의 실패는 게시의 거부와 다른 종류로 끝나고, 문구와 기록에 올린 리뷰의 id가 남는다.
func TestPublishApproved_ReadbackFailure(t *testing.T) {
	attempts := int(Options().RetryPolicy.MaximumAttempts)
	for code, c := range map[int]struct {
		reads int
		after time.Duration
	}{
		403: {1, 0},
		404: {attempts, 0},
		422: {1, 0},
		429: {attempts, 7 * time.Second},
		502: {attempts, 0},
	} {
		for _, path := range []string{"/reviews/900", "/comments?per_page=100"} {
			t.Run(strconv.Itoa(code)+" "+path, func(t *testing.T) {
				reads := 0
				s := readServer(t, func(_ int, line string) int {
					if !strings.HasSuffix(line, path) {
						return 0
					}
					reads++
					return code
				})
				attrs, _, err := recordedRun(t, reviewPublisher(t, s), approved(t))
				app := wantUnconfirmed(t, s, attrs, err)
				if reads != c.reads || app.NonRetryable() != (c.reads == 1) {
					t.Errorf("%d번 읽음, 기대값 %d. 재시도 안 함 %v", reads, c.reads, app.NonRetryable())
				}
				if app.NextRetryDelay() != c.after {
					t.Errorf("다음 시도까지 %s, 기대값 %s", app.NextRetryDelay(), c.after)
				}
			})
		}
	}
}

// wantUnconfirmed는 리뷰 900을 한 번 올렸지만 확인하지 못한 실행인지 본다.
func wantUnconfirmed(t *testing.T, s *server, attrs map[string]any, err error) *temporal.ApplicationError {
	t.Helper()
	var app *temporal.ApplicationError
	if !errors.As(err, &app) || app.Type() != ErrTypeUnconfirmed || !strings.Contains(app.Message(), "리뷰 900") {
		t.Fatalf("%v", err)
	}
	if n := len(s.posts()); n != 1 {
		t.Errorf("리뷰 %d개", n)
	}
	if got := attrs[runrecord.ExternalRef]; got != "900" {
		t.Errorf("%s = %v", runrecord.ExternalRef, got)
	}
	return app
}

// 올린 직후의 404가 풀리면 다시 올리지 않고 성공한다.
func TestPublishApproved_ReadbackRecovers(t *testing.T) {
	s := readServer(t, func(n int, _ string) int {
		if n == 1 {
			return http.StatusNotFound
		}
		return 0
	})
	attrs, receipt, err := recordedRun(t, reviewPublisher(t, s), approved(t))
	if err != nil || receipt.Ref != "900" || attrs[runrecord.ExternalRef] != "900" {
		t.Errorf("%+v %v %v", receipt, attrs, err)
	}
	if n := len(s.posts()); n != 1 {
		t.Errorf("리뷰 %d개", n)
	}
}

// 다시 읽기를 기다리는 사이 승인이 만료되거나 권한이 회수돼도 올리지 않은 것으로 끝나지 않는다.
func TestPublishApproved_BlockedAfterPost(t *testing.T) {
	for name, block := range map[string]func(p *Publisher){
		"승인 만료": func(p *Publisher) { p.now = func() time.Time { return time.Unix(vectorNow, 0).Add(48 * time.Hour) } },
		"권한 회수": func(p *Publisher) {
			p.Allow = func(context.Context, string, []string) error { return errors.New("회수됨") }
		},
	} {
		t.Run(name, func(t *testing.T) {
			var p *Publisher
			s := readServer(t, func(int, string) int { block(p); return http.StatusNotFound })
			p = reviewPublisher(t, s)
			attrs, _, err := recordedRun(t, p, approved(t))
			if app := wantUnconfirmed(t, s, attrs, err); !app.NonRetryable() {
				t.Error("다시 시도할 수 있는 오류로 끝남")
			}
		})
	}
}

// 앞 시도가 올렸다는 기록을 읽지 못해도 거부로 끝나지 않는다.
func TestPublishApproved_LostHeartbeat(t *testing.T) {
	p := reviewPublisher(t, reviewServer(t))
	p.Allow = func(context.Context, string, []string) error { return errors.New("회수됨") }
	env := new(testsuite.WorkflowTestSuite).NewTestActivityEnvironment()
	p.Register(env)
	env.SetHeartbeatDetails("Receipt가 아님")
	_, err := env.ExecuteActivity(ApprovedActivity, approved(t))
	var app *temporal.ApplicationError
	if !errors.As(err, &app) || app.Type() != ErrTypeUnconfirmed || !app.NonRetryable() {
		t.Error(err)
	}
}

// 보내기의 4xx는 올라가지 않은 거부다. 404도 다시 보내지 않는다.
func TestPublishApproved_PostRefused(t *testing.T) {
	for _, code := range []int{403, 404, 422} {
		s := serve(t, func(w http.ResponseWriter, _ request) { answerGitHub(w, code, `{}`) })
		_, _, err := recordedRun(t, reviewPublisher(t, s), approved(t))
		var app *temporal.ApplicationError
		if !errors.As(err, &app) || app.Type() != ErrTypeRefused || !app.NonRetryable() || len(s.posts()) != 1 {
			t.Errorf("%d: %v, 요청 %d개", code, err, len(s.posts()))
		}
	}
}

// recordedRun은 게시 활동을 부르는 워크플로를 돌리고 기록 활동이 내보낸 속성을 돌려준다.
func recordedRun(t *testing.T, p *Publisher, a Approved) (map[string]any, Receipt, error) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "runtime.yaml"), []byte("max_total_concurrency: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	exporter := tracetest.NewInMemoryExporter()
	recorder, err := runrecord.New(dir, sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter)).Tracer(""))
	if err != nil {
		t.Fatal(err)
	}
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	recorder.Register(env)
	p.Register(env)
	job := task.Task{
		TaskID: "review-bot:github:d-1", BotID: "review-bot", BotVersion: "0123456789abcdef", Trigger: "human", DataScope: "internal",
		TraceParent: "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01",
		EventRef:    task.EventRef{Source: "github", Type: "pull_request.opened", DedupeKey: "d-1"},
	}
	var receipt Receipt
	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		return runrecord.Execute(ctx, job, func(ctx workflow.Context) (jsontext.Value, error) {
			ctx = workflow.WithActivityOptions(ctx, Options())
			err := workflow.ExecuteActivity(ctx, ApprovedActivity, a).Get(ctx, &receipt)
			return receipt.Run, err
		})
	})
	spans := exporter.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("기록 %d개, 기대값 1: %v", len(spans), env.GetWorkflowError())
	}
	attrs := map[string]any{}
	for _, attr := range spans[0].Attributes {
		attrs[string(attr.Key)] = attr.Value.AsInterface()
	}
	return attrs, receipt, env.GetWorkflowError()
}

// 보내지 않은 것이 확실할 때만 다시 보낸다.
func TestOnce_Outcomes(t *testing.T) {
	answers := map[string]error{
		"보내지 못함": &sendError{err: errors.New("x"), retry: true},
		"모름":     errUnknown,
	}
	want := map[string]int{"보내지 못함": 2, "모름": 1}
	got := map[string]int{}
	for name, first := range answers {
		p := &Publisher{Once: &memory{refs: map[string]string{}}}
		for range 2 {
			_, _ = p.once(t.Context(), claim{key: "k"}, func(context.Context) (string, error) {
				got[name]++
				if got[name] == 1 {
					return "", first
				}
				return "ref", nil
			})
		}
	}
	if !maps.Equal(got, want) {
		t.Errorf("보낸 횟수 %v, 기대 %v", got, want)
	}

	// 올렸지만 기록하지 못하면 실패로 알리고 다시 보내지 않는다.
	m := &memory{refs: map[string]string{}, fail: errors.New("DB 끊김")}
	p := &Publisher{Once: m}
	posts := 0
	for range 2 {
		ref, err := p.once(t.Context(), claim{key: "k"}, func(context.Context) (string, error) { posts++; return "ref", nil })
		if ref != "" || !errors.Is(err, errUnknown) {
			t.Errorf("%q %v", ref, err)
		}
	}
	if posts != 1 {
		t.Errorf("%d번 보냄", posts)
	}
}

// 취소된 뒤에도 보낸 결과를 남긴다.
func TestOnce_RecordsAfterCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	m := &live{memory: memory{refs: map[string]string{}}}
	p := &Publisher{Once: m}
	ref, err := p.once(ctx, claim{key: "k"}, func(context.Context) (string, error) { cancel(); return "ref", nil })
	if ref != "ref" || err != nil || m.refs["k"] != "ref" {
		t.Errorf("%q %v %v", ref, err, m.refs)
	}
}

// live는 DB처럼 끝난 ctx를 거부한다.
type live struct{ memory }

func (l *live) Sent(ctx context.Context, c claim, ref string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return l.memory.Sent(ctx, c, ref)
}

// 등록부의 버전은 ontology 정의 파일의 해시다. 정의가 바뀌면 여기서 멈추고 ReviewDefinition도 다시 본다.
func TestReviewDefinition_Registered(t *testing.T) {
	r, err := registry.Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Actions[ReviewDefinition.Action].Version; got != ReviewDefinition.Version {
		t.Errorf("등록부의 버전 %s, 게시기의 버전 %s", got, ReviewDefinition.Version)
	}
}

// 운영 검증기는 벡터의 정의 버전(0123456789abcdef)을 모르고 30분보다 긴 문서도 받지 않는다.
func TestNewVerifier(t *testing.T) {
	v, err := NewVerifier(publicKeys(t))
	if err != nil {
		t.Fatal(err)
	}
	for expires, code := range map[int64]string{3600: "exceeds_max_ttl", 1800: "unknown_action_type"} {
		_, err := v.Verify(signed(t, func(doc *signature.Payload, _ map[string]string) { doc.ExpiresAt = doc.ApprovedAt + expires }), time.Unix(vectorNow, 0))
		if err == nil || !strings.Contains(err.Error(), code) {
			t.Errorf("%d초: %v", expires, err)
		}
	}
	if _, err := NewVerifier(nil); err == nil {
		t.Error("키 없이 만듦")
	}
}
