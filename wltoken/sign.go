package wltoken

import (
	"crypto/ecdsa"
	"crypto/rand"
	jsonv1 "encoding/json"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/bot-loop/bot-runtime/botdef"
	"github.com/bot-loop/bot-runtime/registry"
	"github.com/bot-loop/bot-runtime/task"
)

// Request는 토큰 하나의 발급 요청이다.
type Request struct {
	Task      task.Task
	Bot       *botdef.Definition
	Version   string    // Bot의 botdef.Version
	Scope     string    // ScopeQuery나 ScopePropose
	StartedAt time.Time // 실행이 시작한 시각. 재시도해도 같은 값
	Approval  *Approval // 승인 뒤 실행에만 있다. 이때 StartedAt은 승인 뒤 단계의 시작 시각이다
}

// Approval은 서명을 확인한 승인 문서 v2의 값이다.
type Approval struct {
	ID        string // proposal_id
	ExpiresAt time.Time
}

// Signer는 토큰을 발급한다. 서명 키를 가지므로 디스패처에서만 만든다.
type Signer struct {
	key      *ecdsa.PrivateKey
	kid      string
	registry *registry.Registry
}

// NewSigner의 privateKey는 PKCS#8 DER을 한 줄 base64로 적은 것이다. 끝 줄바꿈 하나는 받는다.
func NewSigner(privateKey []byte, r *registry.Registry) (*Signer, error) {
	key, err := readPrivateKey(privateKey)
	if err != nil {
		return nil, err
	}
	kid, err := keyID(&key.PublicKey)
	if err != nil {
		return nil, err
	}
	return &Signer{key: key, kid: kid, registry: r}, nil
}

// payload는 검사한 claim JSON을 그대로 서명하게 한다.
type payload struct {
	jwt.Claims
	data jsonv1.RawMessage
}

func (p payload) MarshalJSON() ([]byte, error) { return p.data, nil }

// Mint는 실행과 함께 끝나는 토큰을 만든다.
func (s *Signer) Mint(r Request, now time.Time) (Token, error) {
	t := r.Task
	if t.BotID != r.Bot.ID || t.BotVersion != r.Version {
		return Token{}, &InvalidError{"작업과 정의의 봇 id나 버전이 다름"}
	}
	if r.StartedAt.After(now) {
		return Token{}, &InvalidError{"시작 시각이 발급 시각보다 늦음"}
	}
	c := Claims{
		Issuer: Issuer, Audience: []string{Audience}, Subject: botPrefix + t.BotID,
		IssuedAt: now.Unix(), ID: rand.Text(),
		BotVersion: t.BotVersion, TraceID: traceID(t.TraceParent),
		Trigger: t.Trigger, OnBehalfOf: t.OnBehalfOf, ActChain: t.ActChain(),
		Owner: r.Bot.Owner, DataScope: r.Bot.DataScope, Scope: r.Scope,
	}
	switch r.Scope {
	case ScopeQuery:
		c.Queries = s.queries(r.Bot.Tools)
	case ScopePropose:
		c.Actions = r.Bot.Actions
	}
	if len(c.Queries) == 0 && len(c.Actions) == 0 {
		return Token{}, ErrScope
	}

	limit := t.Deadline
	if r.Approval != nil {
		if r.Approval.ID == "" { // 빈 값은 claim에서 빠져 승인 전 토큰처럼 보인다
			return Token{}, &InvalidError{"승인의 proposal_id가 비어 있음"}
		}
		c.ApprovalID, limit = r.Approval.ID, r.Approval.ExpiresAt
	}
	end := r.StartedAt.Add(time.Duration(t.Budget.TimeoutSeconds) * time.Second)
	if limit.Before(end) {
		end = limit
	}
	c.ExpiresAt = end.Unix()
	if !time.Unix(c.ExpiresAt, 0).After(now) {
		return Token{}, ErrRunOver
	}
	return s.sign(c)
}

func (s *Signer) sign(c Claims) (Token, error) {
	data, err := json.Marshal(c)
	if err != nil {
		return Token{}, &InvalidError{"claim을 JSON으로 쓸 수 없음"} // err에는 값이 들어 있을 수 있다
	}
	if _, err := readClaims(data); err != nil {
		return Token{}, err
	}
	unsigned := jwt.NewWithClaims(jwt.SigningMethodES256, payload{data: data})
	unsigned.Header[jwt.HeaderType] = Type
	unsigned.Header[jwt.HeaderKeyID] = s.kid
	compact, err := unsigned.SignedString(s.key)
	if err != nil {
		return Token{}, fmt.Errorf("wltoken: 서명: %w", err)
	}
	if len(compact) > MaxBytes {
		return Token{}, &InvalidError{fmt.Sprintf("토큰 %d바이트가 상한 %d바이트를 넘음", len(compact), MaxBytes)}
	}
	return Token{compact}, nil
}

// queries는 정의의 도구 가운데 온톨로지 저장된 질의의 이름이다.
func (s *Signer) queries(tools []string) []string {
	var names []string
	for _, tool := range tools {
		name := s.registry.Tools[tool].OntologyQuery
		if name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// traceID는 W3C traceparent의 둘째 값이다. 형식이 틀리면 빈 값이고 스키마가 거부한다.
func traceID(traceParent string) string {
	fields := strings.Split(traceParent, "-")
	if len(fields) != 4 {
		return ""
	}
	return fields[1]
}
