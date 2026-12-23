// Package event는 관문이 받은 값으로 event.v1을 만들고 schema/event.v1.json으로 검사한다.
package event

import (
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
	"sync"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/bot-loop/bot-runtime/schema"
)

// Received.Source와 Event.Source 값.
const (
	SourceSlack  = "slack"
	SourceGitHub = "github"
	SourceJira   = "jira"
)

// Received는 관문 어댑터가 출처에서 받은 값이다. 본문의 구분과 출처는 New가 정하므로 필드가 없다.
type Received struct {
	Source      string
	App         string // Slack만
	DedupeKey   string
	Tenant      string
	Type        string
	TraceParent string // 없으면 빈 문자열
	Body        []byte
}

// Event는 event.v1이다.
type Event struct {
	Source      string          `json:"source"`
	App         string          `json:"app,omitempty"`
	DedupeKey   string          `json:"dedupe_key"`
	ReceivedAt  time.Time       `json:"received_at"`
	Tenant      string          `json:"tenant"`
	Type        string          `json:"type"`
	BodyRole    string          `json:"body_role"`
	BodyOrigin  string          `json:"body_origin"`
	TraceParent string          `json:"traceparent,omitempty"`
	Body        json.RawMessage `json:"body"`
}

// ErrBody는 본문이 JSON 객체가 아닐 때의 오류다.
var ErrBody = errors.New("event: 본문이 JSON 객체가 아님")

// InvalidError는 본문 밖의 필드가 event.v1에 맞지 않을 때의 오류다.
type InvalidError struct{ Reason string }

func (e *InvalidError) Error() string { return "event: event.v1 위반: " + e.Reason }

// 모르는 출처는 빈 문자열이 되어 스키마 검사가 거부한다.
var origins = map[string]string{
	SourceSlack:  "slack_event",
	SourceGitHub: "github_webhook",
	SourceJira:   "jira_webhook",
}

// New는 BodyRole과 BodyOrigin을 채우고 event.v1로 검사한다. at은 UTC 마이크로초로 자른다.
func New(r Received, at time.Time) (Event, error) {
	if !json.Valid(r.Body) || bytes.TrimLeft(r.Body, " \t\r\n")[0] != '{' {
		return Event{}, ErrBody
	}
	e := Event{
		Source:      r.Source,
		App:         r.App,
		DedupeKey:   r.DedupeKey,
		ReceivedAt:  at.UTC().Truncate(time.Microsecond),
		Tenant:      r.Tenant,
		Type:        r.Type,
		BodyRole:    "data", // 지금 출처 셋은 모두 외부 글이다
		BodyOrigin:  origins[r.Source],
		TraceParent: r.TraceParent,
	}
	// 본문의 스키마 조건은 객체 하나뿐이고 위에서 확인했다. 큰 본문을 다시 풀지 않는다.
	e.Body = json.RawMessage("{}")
	if err := validate(e); err != nil {
		return Event{}, err
	}
	e.Body = r.Body
	return e, nil
}

func validate(e Event) error {
	s, err := compiled()
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(e)
	if err != nil {
		return &InvalidError{Reason: err.Error()} // received_at의 연도가 0~9999 밖
	}
	err = schema.Validate(s, encoded)
	var violation *schema.ViolationError
	if errors.As(err, &violation) {
		return &InvalidError{Reason: violation.Reason}
	}
	return err
}

var compiled = sync.OnceValues(func() (*jsonschema.Schema, error) {
	return schema.Compile(schema.EventV1)
})

// SlackType은 Slack 이벤트의 type과 channel_type을 정의의 events 표기로 바꾼다.
func SlackType(typ, channelType string) string {
	if typ != "message" || channelType == "" {
		return typ
	}
	switch channelType {
	case "channel", "group":
		channelType += "s"
	}
	return typ + "." + channelType
}

var actionName = regexp.MustCompile(`^[a-z][a-z_]*$`)

// GitHubType은 X-GitHub-Event 값과 본문의 action을 정의의 events 표기로 바꾼다.
// repository_dispatch의 action은 호출한 쪽이 정한 임의의 글이라 이름 형식이 아니면 버린다.
func GitHubType(name, action string) string {
	if !actionName.MatchString(action) {
		return name
	}
	return name + "." + action
}
