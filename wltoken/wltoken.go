// Package wltoken은 봇 실행 하나에만 쓰는 워크로드 토큰 wltoken.v1을 발급하고 검증한다.
package wltoken

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/bot-loop/bot-runtime/schema"
)

const (
	Issuer      = "bot-runtime"
	Audience    = "ontology"
	Type        = "wltoken.v1+jwt"
	MaxBytes    = 4096 // bot-guard 프록시가 받는 토큰 파일의 상한
	MaxLifetime = 24 * time.Hour
	ClockSkew   = 30 * time.Second // iat에만 적용한다

	ScopeQuery   = "query"
	ScopePropose = "propose"
)

const botPrefix = "bot:"

var (
	// ErrRunOver는 토큰의 만료가 발급 시각보다 늦지 않을 때의 오류다.
	ErrRunOver = errors.New("wltoken: 실행 시간이 끝남")
	// ErrScope는 모르는 범위거나 정의에 그 범위의 도구나 액션이 없을 때의 오류다.
	ErrScope = errors.New("wltoken: 정의에 없는 범위")

	ErrUntrusted = errors.New("wltoken: 믿는 키로 서명한 wltoken.v1이 아님")
	ErrExpired   = errors.New("wltoken: 만료됨")
	ErrAudience  = errors.New("wltoken: 다른 대상의 토큰")
	ErrOtherBot  = errors.New("wltoken: 다른 봇의 토큰")
)

// InvalidError는 값이 계약에 맞지 않을 때의 오류다. 키와 토큰의 일부를 담지 않는다.
type InvalidError struct{ Reason string }

func (e *InvalidError) Error() string { return "wltoken: " + e.Reason }

// Claims는 wltoken.v1의 claim이다.
type Claims struct {
	Issuer     string   `json:"iss"`
	Audience   []string `json:"aud"`
	Subject    string   `json:"sub"`
	IssuedAt   int64    `json:"iat"`
	ExpiresAt  int64    `json:"exp"`
	ID         string   `json:"jti"`
	BotVersion string   `json:"bot_version"`
	TraceID    string   `json:"trace_id"`
	Trigger    string   `json:"trigger"`
	OnBehalfOf string   `json:"on_behalf_of,omitempty"`
	ActChain   []string `json:"act_chain"`
	Owner      string   `json:"owner"`
	DataScope  string   `json:"data_scope"`
	Scope      string   `json:"scope"`
	Queries    []string `json:"queries,omitempty"`
	Actions    []string `json:"actions,omitempty"`
	ApprovalID string   `json:"approval_id,omitempty"` // 승인 뒤 실행에만 있다
}

// CheckBot은 botID의 실행에서 온 토큰인지 본다.
func (c Claims) CheckBot(botID string) error {
	if c.Subject != botPrefix+botID {
		return ErrOtherBot
	}
	return nil
}

var compiled = sync.OnceValues(func() (*jsonschema.Schema, error) { return schema.Compile(schema.WltokenV1) })

// readClaims는 claim JSON을 읽고 형식을 검사한다. 발급과 검증이 같이 쓴다.
func readClaims(data []byte) (Claims, error) {
	var c Claims
	if err := json.Unmarshal(data, &c); err != nil {
		return Claims{}, &InvalidError{"claim을 읽을 수 없음"} // err에는 값이 들어 있다
	}
	s, err := compiled()
	if err != nil {
		return Claims{}, err
	}
	if err := schema.Validate(s, data); err != nil {
		var violation *schema.ViolationError
		if errors.As(err, &violation) {
			return Claims{}, &InvalidError{"wltoken.v1 위반: " + strings.Join(violation.Places, ", ")}
		}
		return Claims{}, err
	}
	if err := c.check(); err != nil {
		return Claims{}, err
	}
	return c, nil
}

// check는 스키마로 볼 수 없는 것을 본다. ActChain이 비어 있지 않아야 한다.
func (c Claims) check() error {
	person := func(actor string) bool { return !strings.HasPrefix(actor, botPrefix) }
	first, rest := c.ActChain[0], c.ActChain[1:]
	switch lifetime := c.ExpiresAt - c.IssuedAt; {
	case c.ActChain[len(rest)] != c.Subject:
		return &InvalidError{"act_chain의 끝이 sub와 다름"}
	case c.OnBehalfOf != "" && first != c.OnBehalfOf:
		return &InvalidError{"act_chain의 처음이 on_behalf_of와 다름"}
	case c.OnBehalfOf == "" && person(first):
		return &InvalidError{"on_behalf_of가 없는데 act_chain에 사람이 있음"}
	case slices.ContainsFunc(rest, person):
		return &InvalidError{"act_chain의 중간에 사람이 있음"}
	case lifetime <= 0 || lifetime > int64(MaxLifetime/time.Second):
		return &InvalidError{"유효 시간이 0초 이하이거나 24시간을 넘음"}
	}
	return nil
}

// Token은 서명한 토큰이다. fmt와 JSON 출력에는 값이 나오지 않는다.
// 다른 구조체의 비공개 필드에 담으면 fmt가 Format을 부르지 못해 값이 나온다.
type Token struct{ compact string }

// Compact는 Authorization 헤더, 프록시의 토큰 파일, 발급 활동의 결과에만 쓴다.
func (t Token) Compact() string { return t.compact }

// Format은 어느 서식이든 값을 가린다.
func (t Token) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, "wltoken.Token(가림)") }

// MarshalJSON은 언제나 오류다.
func (t Token) MarshalJSON() ([]byte, error) {
	return nil, errors.New("wltoken: Token은 JSON으로 쓸 수 없음. Compact를 씀")
}
