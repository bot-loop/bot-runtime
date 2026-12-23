// Package task는 디스패처가 워커에 넘기는 task.v1과 워커가 게시기에 넘기는 output.v1을 만들고 검사한다.
package task

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/bot-loop/bot-runtime/botdef"
	"github.com/bot-loop/bot-runtime/event"
	"github.com/bot-loop/bot-runtime/schema"
)

// MaxBodyBytes는 작업에 바로 넣는 이벤트 본문의 상한이다.
const MaxBodyBytes = 128 << 10

// Task.Trigger 값. bot-record의 bot.trigger와 같다.
const (
	TriggerHuman     = "human"
	TriggerInterject = "interject"
	TriggerSchedule  = "schedule"
	TriggerBot       = "bot" // 다른 봇이 부름
)

const (
	sourceSchedule = "schedule"
	roleData       = "data"
	roleInstruct   = "instruction"
	publishNone    = "none"
)

// Task는 task.v1이다. 모든 타입의 Unknown은 모르는 필드를 받아 다시 쓸 때 그대로 내보낸다.
type Task struct {
	TaskID      string         `json:"task_id"`
	BotID       string         `json:"bot_id"`
	BotVersion  string         `json:"bot_version"`
	EventRef    EventRef       `json:"event_ref"`
	Trigger     string         `json:"trigger"`
	OnBehalfOf  string         `json:"on_behalf_of,omitempty"`
	CalledBy    []string       `json:"called_by,omitempty"` // 부른 실행의 ActChain. TriggerBot일 때만 있다
	DataScope   string         `json:"data_scope"`
	Deadline    time.Time      `json:"deadline"`
	Budget      Budget         `json:"budget"`
	TraceParent string         `json:"traceparent"`
	Input       *Input         `json:"input,omitempty"`    // 예약 실행이면 nil
	ReplyTo     *Target        `json:"reply_to,omitempty"` // nil이면 게시하지 않는다
	Unknown     jsontext.Value `json:",embed"`
}

// EventRef는 실행을 부른 이벤트나 예약 시각이다. 예약이면 Tenant와 InboxID가 없다.
type EventRef struct {
	Source     string         `json:"source"`
	Tenant     string         `json:"tenant,omitempty"`
	Type       string         `json:"type"`
	DedupeKey  string         `json:"dedupe_key"`
	ReceivedAt time.Time      `json:"received_at"`
	InboxID    int64          `json:"inbox_id,omitzero"`
	Unknown    jsontext.Value `json:",embed"`
}

// Budget은 실행 하나의 상한이다.
type Budget struct {
	MaxTokens      int64          `json:"max_tokens"`
	TimeoutSeconds int64          `json:"timeout_seconds"`
	Unknown        jsontext.Value `json:",embed"`
}

// Input은 이벤트 본문과 그 표시다. Body와 BodyRef 중 하나만 있다.
type Input struct {
	BodyRole   string         `json:"body_role"`
	BodyOrigin string         `json:"body_origin"`
	Body       jsontext.Value `json:"body,omitzero"` // omitempty는 빈 객체 본문도 지운다
	BodyRef    *BodyRef       `json:"body_ref,omitempty"`
	Unknown    jsontext.Value `json:",embed"`
}

// BodyRef는 객체 저장소에 둔 본문의 위치다. SHA256과 Size는 암호화하기 전 본문의 값이다.
type BodyRef struct {
	URI     string         `json:"uri"`
	SHA256  string         `json:"sha256"`
	Size    int64          `json:"size"`
	Unknown jsontext.Value `json:",embed"`
}

// Target은 게시할 자리다. Kind마다 쓰는 필드가 다르다.
type Target struct {
	Kind       string         `json:"kind"`
	App        string         `json:"app,omitempty"`
	Channel    string         `json:"channel,omitempty"`
	ThreadTS   string         `json:"thread_ts,omitempty"`
	Repository string         `json:"repository,omitempty"`
	Number     int64          `json:"number,omitzero"`
	Unknown    jsontext.Value `json:",embed"`
}

// ErrBodyTooLarge는 이벤트 본문이 MaxBodyBytes를 넘을 때의 오류다.
var ErrBodyTooLarge = errors.New("task: 이벤트 본문이 128KiB를 넘음")

// InvalidError는 값이나 문서가 계약에 맞지 않을 때의 오류다. Reason에는 위반한 값의 일부가 들어갈 수 있다.
type InvalidError struct {
	Schema string // task.v1, output.v1
	Reason string
}

func (e *InvalidError) Error() string { return "task: " + e.Schema + " 위반: " + e.Reason }

// Run은 디스패처가 실행마다 정하는 값이다.
type Run struct {
	Bot         *botdef.Definition
	Version     string // botdef.Version
	Deadline    time.Time
	TraceParent string // 디스패처 span
}

// FromEvent는 inbox 이벤트로 작업을 만든다. slackApp은 e.App을 정의의 용도 이름으로 바꾼 값이고 Slack이 아니면 비운다.
func FromEvent(r Run, e event.Event, inboxID int64, slackApp string) (Task, error) {
	if len(e.Body) > MaxBodyBytes {
		return Task{}, ErrBodyTooLarge
	}
	requester, replyTo, err := readOrigin(e, slackApp)
	if err != nil {
		return Task{}, taskV1.invalid(err)
	}
	trigger := TriggerInterject
	if e.Source == event.SourceSlack && (e.Type == "app_mention" || e.Type == "message.im") {
		trigger = TriggerHuman
	}
	return r.task(Task{
		EventRef: EventRef{
			Source: e.Source, Tenant: e.Tenant, Type: e.Type, DedupeKey: e.DedupeKey,
			ReceivedAt: e.ReceivedAt.UTC().Truncate(time.Microsecond), InboxID: inboxID,
		},
		Trigger:    trigger,
		OnBehalfOf: requester,
		Input:      &Input{BodyRole: e.BodyRole, BodyOrigin: e.BodyOrigin, Body: jsontext.Value(e.Body)},
		ReplyTo:    replyTo,
	})
}

// FromSchedule은 예약 실행의 작업을 만든다. postTo.Channel은 config 이름을 푼 방 id이고, 게시하지 않으면 postTo가 nil이다.
func FromSchedule(r Run, name string, at time.Time, postTo *botdef.PostTo) (Task, error) {
	at = at.UTC().Truncate(time.Second)
	var replyTo *Target
	if postTo != nil {
		replyTo = &Target{Kind: "slack", App: postTo.App, Channel: postTo.Channel}
	}
	return r.task(Task{
		EventRef: EventRef{
			Source: sourceSchedule, Type: name, DedupeKey: name + ":" + at.Format(time.RFC3339), ReceivedAt: at,
		},
		Trigger: TriggerSchedule,
		ReplyTo: replyTo,
	})
}

// task는 이벤트와 예약에 공통인 값을 t에 채우고 검사한다.
func (r Run) task(t Task) (Task, error) {
	t.TaskID = r.Bot.ID + ":" + t.EventRef.Source + ":" + t.EventRef.DedupeKey
	t.BotID, t.BotVersion = r.Bot.ID, r.Version
	t.DataScope = r.Bot.DataScope
	t.Deadline = r.Deadline.UTC().Truncate(time.Microsecond)
	t.Budget = Budget{
		MaxTokens:      r.Bot.Budget.MaxTokensPerRun,
		TimeoutSeconds: int64(r.Bot.Budget.Timeout.Duration / time.Second),
	}
	t.TraceParent = r.TraceParent
	if r.Bot.Output.Publish == publishNone {
		t.ReplyTo = nil
	}
	if !t.Deadline.After(t.EventRef.ReceivedAt) {
		return Task{}, taskV1.invalid(errors.New("deadline이 received_at보다 늦지 않음"))
	}
	if err := taskV1.checkValue(t); err != nil {
		return Task{}, err
	}
	return t, nil
}

// readOrigin은 서명이 확인된 이벤트 본문에서 요청자와 게시할 자리를 읽는다.
func readOrigin(e event.Event, slackApp string) (requester string, replyTo *Target, err error) {
	switch e.Source {
	case event.SourceSlack:
		var body struct {
			Event struct {
				User     string `json:"user"`
				Channel  string `json:"channel"`
				TS       string `json:"ts"`
				ThreadTS string `json:"thread_ts"`
			} `json:"event"`
		}
		if err := json.Unmarshal(e.Body, &body); err != nil {
			return "", nil, err
		}
		thread := body.Event.ThreadTS
		if thread == "" {
			thread = body.Event.TS
		}
		if thread == "" {
			return "", nil, errors.New("event.ts와 event.thread_ts가 없음") // 비워 두면 방에 새 글로 게시된다
		}
		if body.Event.User != "" {
			requester = "slack:" + e.Tenant + "/" + body.Event.User
		}
		return requester, &Target{Kind: "slack", App: slackApp, Channel: body.Event.Channel, ThreadTS: thread}, nil
	case event.SourceGitHub:
		type numbered struct {
			Number int64 `json:"number"`
		}
		var body struct {
			Sender struct {
				Login string `json:"login"`
			} `json:"sender"`
			Repository struct {
				FullName string `json:"full_name"`
			} `json:"repository"`
			Issue       numbered `json:"issue"`
			PullRequest numbered `json:"pull_request"`
		}
		if err := json.Unmarshal(e.Body, &body); err != nil {
			return "", nil, err
		}
		if body.Sender.Login != "" {
			requester = "github:" + body.Sender.Login
		}
		number := body.Issue.Number
		if number == 0 {
			number = body.PullRequest.Number
		}
		if number != 0 {
			replyTo = &Target{Kind: "github", Repository: body.Repository.FullName, Number: number}
		}
		return requester, replyTo, nil
	case event.SourceJira:
		var body struct {
			User struct {
				AccountID string `json:"accountId"`
			} `json:"user"`
		}
		if err := json.Unmarshal(e.Body, &body); err != nil {
			return "", nil, err
		}
		if body.User.AccountID != "" {
			requester = "jira:" + e.Tenant + "/" + body.User.AccountID
		}
		return requester, nil, nil
	default:
		return "", nil, fmt.Errorf("모르는 출처 %q", e.Source)
	}
}

// contract는 내장 스키마 하나와 그 이름이다.
type contract struct {
	name     string
	compiled func() (*jsonschema.Schema, error)
}

func newContract(name, text string) contract {
	return contract{name, sync.OnceValues(func() (*jsonschema.Schema, error) { return schema.Compile(text) })}
}

var (
	taskV1   = newContract("task.v1", schema.TaskV1)
	outputV1 = newContract("output.v1", schema.OutputV1)
)

func (c contract) invalid(err error) error { return &InvalidError{Schema: c.name, Reason: err.Error()} }

func (c contract) check(data []byte) error {
	s, err := c.compiled()
	if err != nil {
		return err
	}
	err = schema.Validate(s, data)
	var violation *schema.ViolationError
	if errors.As(err, &violation) {
		return &InvalidError{Schema: c.name, Reason: violation.Reason}
	}
	return err
}

func (c contract) checkValue(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return c.invalid(err)
	}
	return c.check(data)
}

// read는 중복 키와 잘못된 UTF-8을 거부하고 키의 대소문자를 구분해 읽은 뒤 스키마로 검사한다.
func (c contract) read(data []byte, v any) error {
	if err := json.Unmarshal(data, v); err != nil {
		return c.invalid(err)
	}
	return c.check(data)
}

// 메서드가 없는 타입으로 바꿔 UnmarshalJSON과 MarshalJSON이 자신을 다시 부르지 않게 한다.
type (
	plainTask   Task
	plainOutput Output
)

// UnmarshalJSON은 task.v1로 검사하고 읽는다.
func (t *Task) UnmarshalJSON(data []byte) error {
	var v plainTask
	if err := taskV1.read(data, &v); err != nil {
		return err
	}
	*t = Task(v)
	return nil
}

// UnmarshalJSON은 output.v1로 검사하고 읽는다.
func (o *Output) UnmarshalJSON(data []byte) error {
	var v plainOutput
	if err := outputV1.read(data, &v); err != nil {
		return err
	}
	*o = Output(v)
	return nil
}

// MarshalJSON은 검사하지 않는다. Temporal Go SDK는 활동이 오류를 돌려줘도 빈 결과를 인코딩하고,
// 그 인코딩이 실패하면 활동의 오류 대신 인코딩 오류를 남긴다.
func (t Task) MarshalJSON() ([]byte, error) { return json.Marshal(plainTask(t)) }

// MarshalJSON은 Task와 같은 이유로 검사하지 않는다.
func (o Output) MarshalJSON() ([]byte, error) { return json.Marshal(plainOutput(o)) }
