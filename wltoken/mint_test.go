package wltoken

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bot-loop/bot-record/record"

	"github.com/bot-loop/bot-runtime/botdef"
	"github.com/bot-loop/bot-runtime/registry"
	"github.com/bot-loop/bot-runtime/task"
)

func readTask(t *testing.T, name string) task.Task {
	t.Helper()
	data, err := os.ReadFile("../task/testdata/" + name + ".task.json")
	if err != nil {
		t.Fatal(err)
	}
	var v task.Task
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// started는 slack-mention의 received_at 1초 뒤다. 작업의 timeout은 120초, deadline은 received_at의 10분 뒤다.
var started = time.Date(2026, 12, 23, 1, 2, 4, 0, time.UTC)

// mentionRequest는 slack-mention 작업의 질의 토큰을 요청한다.
func mentionRequest(t *testing.T) Request {
	t.Helper()
	v := readTask(t, "slack-mention")
	return Request{
		Task: v,
		Bot: &botdef.Definition{
			ID: v.BotID, Owner: "docs-team", DataScope: "internal",
			Tools:   []string{"read_issue", "search_issues", "search_docs", "find_issues"},
			Actions: []string{"create_issue"},
		},
		Version: v.BotVersion, Scope: ScopeQuery, StartedAt: started,
	}
}

func newPair(t *testing.T) (*Signer, *Verifier) {
	t.Helper()
	key, _ := rfcKeys(t)
	signer, err := NewSigner([]byte(key.PrivateKey+"\n"), &registry.Registry{Tools: map[string]registry.Tool{
		"read_issue":    {ReadOnly: true, BotGuardPath: "/repos/{repo}/issues/{number}"},
		"search_issues": {ReadOnly: true, OntologyQuery: "open-issues"},
		"find_issues":   {ReadOnly: true, OntologyQuery: "open-issues"},
		"search_docs":   {ReadOnly: true, OntologyQuery: "documents"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := NewVerifier([]byte(key.PublicKey), Audience)
	if err != nil {
		t.Fatal(err)
	}
	return signer, verifier
}

// mint는 발급한 토큰을 같은 시각에 검증해 claim을 돌려준다.
func mint(t *testing.T, r Request, now time.Time) (Token, Claims) {
	t.Helper()
	signer, verifier := newPair(t)
	token, err := signer.Mint(r, now)
	if err != nil {
		t.Fatal(err)
	}
	c, err := verifier.Verify(token.Compact(), now)
	if err != nil {
		t.Fatal(err)
	}
	return token, c
}

func rejects(t *testing.T, r Request, now time.Time) error {
	t.Helper()
	signer, _ := newPair(t)
	token, err := signer.Mint(r, now)
	if err == nil || token != (Token{}) {
		t.Fatalf("오류 %v, 기대값은 오류와 빈 토큰", err)
	}
	return err
}

func TestMint_Claims(t *testing.T) {
	r := mentionRequest(t)
	first, c := mint(t, r, started)
	if len(c.ID) < 16 {
		t.Errorf("jti %q", c.ID)
	}
	second, d := mint(t, r, started)
	if first == second || c.ID == d.ID {
		t.Error("두 토큰의 jti가 같음")
	}
	c.ID = ""
	want := Claims{
		Issuer: "bot-runtime", Audience: []string{"ontology"}, Subject: "bot:doc-answer",
		IssuedAt: started.Unix(), ExpiresAt: started.Unix() + 120,
		BotVersion: "0123456789abcdef", TraceID: "0af7651916cd43dd8448eb211c80319c",
		Trigger: "human", OnBehalfOf: "slack:T0EXAMPLE/U0EXAMPLE",
		ActChain: []string{"slack:T0EXAMPLE/U0EXAMPLE", "bot:doc-answer"},
		Owner:    "docs-team", DataScope: "internal", Scope: "query", Queries: []string{"open-issues", "documents"},
	}
	if !reflect.DeepEqual(c, want) {
		t.Errorf("claim %+v\n기대값 %+v", c, want)
	}
}

func TestMint_Expiry(t *testing.T) {
	end := started.Add(120 * time.Second)
	for _, c := range []struct {
		name   string
		change func(*Request)
		now    time.Time
		want   time.Time // 0이면 ErrRunOver
	}{
		{"시작할 때 발급", func(*Request) {}, started, end},
		{"시작 100초 뒤에 발급", func(*Request) {}, started.Add(100 * time.Second), end},
		{"초 아래를 버림", func(r *Request) { r.StartedAt = started.Add(900 * time.Millisecond) }, started.Add(time.Second), end},
		{"이른 deadline", func(r *Request) { r.Task.Deadline = started.Add(30 * time.Second) }, started, started.Add(30 * time.Second)},
		{"이른 승인 만료", func(r *Request) { r.Approval = &Approval{"proposal-0001", started.Add(40 * time.Second)} }, started, started.Add(40 * time.Second)},
		{"만료와 같은 시각", func(*Request) {}, end, time.Time{}},
		{"끝난 실행", func(*Request) {}, end.Add(time.Hour), time.Time{}},
		{"지난 deadline", func(r *Request) { r.StartedAt = r.Task.Deadline }, readTask(t, "slack-mention").Deadline, time.Time{}},
		{"지난 승인", func(r *Request) { r.Approval = &Approval{"proposal-0001", started} }, started, time.Time{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := mentionRequest(t)
			c.change(&r)
			if c.want.IsZero() {
				if err := rejects(t, r, c.now); !errors.Is(err, ErrRunOver) {
					t.Errorf("오류 %v, 기대값은 ErrRunOver", err)
				}
				return
			}
			if _, got := mint(t, r, c.now); got.ExpiresAt != c.want.Unix() || got.IssuedAt != c.now.Unix() {
				t.Errorf("iat %d, exp %d, 기대값 %d, %d", got.IssuedAt, got.ExpiresAt, c.now.Unix(), c.want.Unix())
			}
		})
	}

	if got := code(rejects(t, mentionRequest(t), started.Add(-time.Second))); got != "invalid" {
		t.Errorf("미래의 시작 시각: %s", got)
	}
}

func TestMint_Approval(t *testing.T) {
	payload := func(token Token) map[string]any {
		data, err := base64.RawURLEncoding.DecodeString(strings.Split(token.Compact(), ".")[1])
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		return doc
	}
	r := mentionRequest(t)
	r.Scope = ScopePropose
	token, _ := mint(t, r, started)
	if value, ok := payload(token)["approval_id"]; ok {
		t.Errorf("승인 전 토큰에 approval_id %v", value)
	}

	r.StartedAt = r.Task.Deadline.Add(time.Hour)
	r.Approval = &Approval{ID: "proposal-0001", ExpiresAt: r.StartedAt.Add(time.Hour)}
	token, c := mint(t, r, r.StartedAt)
	if value := payload(token)["approval_id"]; value != "proposal-0001" {
		t.Errorf("approval_id %v", value)
	}
	if want := r.StartedAt.Add(120 * time.Second).Unix(); c.ExpiresAt != want {
		t.Errorf("deadline이 지난 승인 뒤 실행의 exp %d, 기대값 %d", c.ExpiresAt, want)
	}
}

func TestMint_Scope(t *testing.T) {
	r := mentionRequest(t)
	if _, c := mint(t, r, started); !slices.Equal(c.Queries, []string{"open-issues", "documents"}) || c.Actions != nil {
		t.Errorf("query 토큰의 queries %q, actions %q", c.Queries, c.Actions)
	}
	r.Scope = ScopePropose
	if _, c := mint(t, r, started); !slices.Equal(c.Actions, []string{"create_issue"}) || c.Queries != nil {
		t.Errorf("propose 토큰의 queries %q, actions %q", c.Queries, c.Actions)
	}

	for name, change := range map[string]func(*Request){
		"온톨로지 질의가 없음": func(r *Request) { r.Bot.Tools = []string{"read_issue"} },
		"액션이 없음":      func(r *Request) { r.Scope, r.Bot.Actions = ScopePropose, nil },
		"모르는 범위":      func(r *Request) { r.Scope = "approve" },
		"빈 범위":        func(r *Request) { r.Scope = "" },
	} {
		r := mentionRequest(t)
		change(&r)
		if err := rejects(t, r, started); !errors.Is(err, ErrScope) {
			t.Errorf("%s: 오류 %v, 기대값은 ErrScope", name, err)
		}
	}
}

func TestMint_OtherDefinition(t *testing.T) {
	for name, change := range map[string]func(*Request){
		"다른 봇":  func(r *Request) { r.Bot.ID = "doc-search" },
		"다른 버전": func(r *Request) { r.Version = "fedcba9876543210" },
	} {
		r := mentionRequest(t)
		change(&r)
		if got := code(rejects(t, r, started)); got != "invalid" {
			t.Errorf("%s: %s, 기대값은 invalid", name, got)
		}
	}
}

func TestMint_Rejects(t *testing.T) {
	for name, change := range map[string]func(*Request){
		"쉼표가 든 요청자": func(r *Request) { r.Task.OnBehalfOf = "jira:example.atlassian.net/secret,bot:ops-board" },
		"4096바이트를 넘는 목록": func(r *Request) {
			r.Scope, r.Bot.Actions = ScopePropose, numbered("secret", 50, 64)
		},
		"UTF-8이 아닌 승인 id": func(r *Request) {
			r.Approval = &Approval{ID: "secret\xff", ExpiresAt: started.Add(time.Hour)}
		},
		"빈 승인 id":       func(r *Request) { r.Approval = &Approval{ExpiresAt: started.Add(time.Hour)} },
		"빈 traceparent": func(r *Request) { r.Task.TraceParent = "" },
	} {
		r := mentionRequest(t)
		change(&r)
		err := rejects(t, r, started)
		if code(err) != "invalid" || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: 오류 %v, 기대값은 값이 없는 *InvalidError", name, err)
		}
	}
}

func TestChain_TokenMatchesRecord(t *testing.T) {
	parent := readTask(t, "slack-mention")
	r := mentionRequest(t)
	r.Task.TaskID, r.Task.BotID, r.Bot.ID = "doc-search:slack:A0EXAMPLE:Ev0EXAMPLE", "doc-search", "doc-search"
	called, err := r.Task.CallFrom(parent)
	if err != nil {
		t.Fatal(err)
	}
	r.Task = called
	_, c := mint(t, r, started)

	run := record.Run{Start: started, End: started.Add(time.Second), Attrs: record.Span{
		record.BotID: called.BotID, record.BotVersion: called.BotVersion, record.Trigger: called.Trigger,
		record.TaskKey: called.TaskID, record.ExecutionStatus: "success",
		record.DataScope: called.DataScope, record.OnBehalfOf: called.OnBehalfOf, record.ActorChain: called.ActorChain(),
	}}
	if err := run.Validate(nil); err != nil {
		t.Fatal(err)
	}
	want := []string{"slack:T0EXAMPLE/U0EXAMPLE", "bot:doc-answer", "bot:doc-search"}
	recorded := strings.Split(run.Attrs[record.ActorChain].(string), ",")
	if !slices.Equal(recorded, want) || !slices.Equal(c.ActChain, want) {
		t.Errorf("기록의 사슬 %q, 토큰의 사슬 %q, 기대값 %q", recorded, c.ActChain, want)
	}
	if c.OnBehalfOf != run.Attrs[record.OnBehalfOf] {
		t.Errorf("토큰의 요청자 %q, 기록의 요청자 %q", c.OnBehalfOf, run.Attrs[record.OnBehalfOf])
	}
}

func TestToken_HiddenInOutput(t *testing.T) {
	token, _ := mint(t, mentionRequest(t), started)
	holder := struct{ Token Token }{token}
	hidden := func(name, out string) {
		t.Helper()
		for _, part := range strings.Split(token.Compact(), ".") {
			for _, form := range []string{part, fmt.Sprintf("%x", part), fmt.Sprintf("%X", part), fmt.Sprintf("%d", []byte(part))} {
				if strings.Contains(out, strings.Trim(form, "[]")) {
					t.Errorf("%s: 토큰이 나옴: %s", name, out)
				}
			}
		}
	}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d"} {
		hidden(verb, fmt.Sprintf(verb, token))
		hidden(verb+" 포인터", fmt.Sprintf(verb, &token))
		hidden(verb+" 필드", fmt.Sprintf(verb, holder))
	}
	for _, v := range []any{token, &token, holder} {
		data, err := json.Marshal(v)
		if err == nil {
			t.Errorf("%T: JSON으로 씀", v)
		} else {
			hidden("JSON 오류", err.Error())
		}
		hidden("JSON", string(data))
	}
}
