package task

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"
)

// Output은 output.v1이다.
type Output struct {
	TaskID       string         `json:"task_id"`
	BotID        string         `json:"bot_id"`
	BotVersion   string         `json:"bot_version"`
	Target       *Target        `json:"target,omitempty"` // Task.ReplyTo의 사본
	Body         string         `json:"body"`             // 비면 게시하지 않는다
	BodyRole     string         `json:"body_role"`
	BodyOrigins  []string       `json:"body_origins"`
	EvidenceRefs []string       `json:"evidence_refs"`
	Unknown      jsontext.Value `json:",embed"`
}

// 도구 이름으로 적을 수 없는 글의 출처.
const (
	OriginAgentSandbox   = "agent_sandbox"
	OriginExternalWorker = "external_worker"
)

// ToolOrigin은 읽기 도구 결과의 출처다. name은 정의의 tools에 있는 이름이다.
func ToolOrigin(name string) string { return "tool:" + name }

// Result는 실행 코드가 정하는 값이다. 게시 대상과 표시는 NewOutput이 정하므로 필드가 없다.
type Result struct {
	Body         string // 비면 게시하지 않는다
	EvidenceRefs []string
	ReadOrigins  []string // 실행 중에 더 읽은 글의 출처
}

// NewOutput은 작업의 게시 대상을 옮기고 작업과 실행이 읽은 글의 표시를 이어받는다.
func (t Task) NewOutput(r Result) (Output, error) {
	origins := slices.Clone(r.ReadOrigins)
	if t.Input != nil {
		origins = append(origins, t.Input.BodyOrigin)
	}
	slices.Sort(origins)
	origins = slices.Compact(origins)
	role := roleInstruct
	if len(origins) > 0 {
		role = roleData
	}
	o := Output{
		TaskID: t.TaskID, BotID: t.BotID, BotVersion: t.BotVersion,
		Body: r.Body, BodyRole: role, BodyOrigins: origins, EvidenceRefs: r.EvidenceRefs,
	}
	if t.ReplyTo != nil {
		target := *t.ReplyTo
		o.Target = &target
	}
	if err := outputV1.checkValue(o); err != nil {
		return Output{}, err
	}
	return o, nil
}

// MismatchError는 출력이 작업과 맞지 않을 때의 오류다.
type MismatchError struct{ Field string }

func (e *MismatchError) Error() string { return "task: 출력의 " + e.Field + "가 작업과 다름" }

// CheckOutput은 게시 전에 출력이 이 작업의 것인지 본다. 통과한 뒤에도 게시에는 t.ReplyTo를 쓴다.
func CheckOutput(t Task, o Output) error {
	for _, f := range []struct{ name, task, output string }{
		{"task_id", t.TaskID, o.TaskID},
		{"bot_id", t.BotID, o.BotID},
		{"bot_version", t.BotVersion, o.BotVersion},
	} {
		if f.task != f.output {
			return &MismatchError{Field: f.name}
		}
	}
	want, err := canonical(t.ReplyTo)
	if err != nil {
		return err
	}
	got, err := canonical(o.Target)
	if err != nil {
		return err
	}
	if !bytes.Equal(want, got) {
		return &MismatchError{Field: "target"}
	}
	if t.Input != nil && !slices.Contains(o.BodyOrigins, t.Input.BodyOrigin) {
		return &MismatchError{Field: "body_origins"}
	}
	return nil
}

// canonical은 모르는 필드까지 비교할 수 있게 키 순서와 표기를 맞춘다.
// 정수를 float64로 바꾸면 2^53을 넘는 서로 다른 값이 같아지므로 정수는 적힌 대로 둔다.
func canonical(target *Target) ([]byte, error) {
	data, err := json.Marshal(target)
	if err != nil {
		return nil, err
	}
	v := jsontext.Value(data)
	if err := v.Canonicalize(jsontext.CanonicalizeRawInts(false)); err != nil {
		return nil, err
	}
	return v, nil
}

var (
	// ErrNotApproved는 승인자가 없는 쓰기 제안의 오류다.
	ErrNotApproved = errors.New("task: 승인이 없는 쓰기 제안")
	// ErrHumanApproval은 외부 글을 읽은 실행의 쓰기 제안에 정책 승인만 있을 때의 오류다.
	ErrHumanApproval = errors.New("task: 외부 글을 읽은 실행의 쓰기 제안에는 사람 승인이 필요함")
)

const (
	policyPrefix = "policy:"
	// policyAction은 외부 글을 읽은 실행도 정책 승인으로 실행할 수 있는 액션 하나다.
	// 실행을 부른 PR에만 쓰고 되돌릴 수 있다. 설정으로 늘리지 않는다.
	policyAction = "post_review_comment"
)

// CheckApprovers는 쓰기 제안을 실행하기 직전에 부른다. origins는 제안한 실행의 Output.BodyOrigins다.
// approvers는 서명을 확인한 승인 문서 v2의 값이다.
func CheckApprovers(origins []string, action, actionTypeVersion string, approvers []string) error {
	if len(approvers) == 0 {
		return ErrNotApproved
	}
	byPolicy := slices.ContainsFunc(approvers, func(a string) bool { return strings.HasPrefix(a, policyPrefix) })
	if !byPolicy || len(origins) == 0 {
		return nil
	}
	if action == policyAction && len(approvers) == 1 && approvers[0] == policyPrefix+policyAction+"@"+actionTypeVersion {
		return nil
	}
	return ErrHumanApproval
}
