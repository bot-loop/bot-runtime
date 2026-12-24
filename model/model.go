// Package model은 모델 제공자를 부르는 인터페이스와 제공자별 구현이다.
// 계약은 docs/design/tasks/rt-decl.md.
package model

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
)

// Client는 모델 제공자 하나다. 오류여도 토큰을 썼으면 Response.Usage에 적는다. 제공자의 실패는 *Error다.
type Client interface {
	Generate(context.Context, Request) (Response, error)
}

// Request는 모델 호출 한 번이다. temperature, top_p, top_k는 최근 모델이 거부하므로 필드를 두지 않는다.
type Request struct {
	Model           string
	Effort          string // 정의의 reasoning_effort
	System          string
	Tools           []Tool
	Messages        []Message
	MaxOutputTokens int64
}

// Tool은 모델에 알려 주는 도구 하나다.
type Tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema jsontext.Value `json:"input_schema"`
}

// Message는 대화의 한 차례다. 셋 가운데 하나만 채운다.
type Message struct {
	Text    string       // 사용자 글
	Reply   *Response    // 모델의 답. Generate가 돌려준 값을 고치지 않고 넣는다
	Results []ToolResult // 바로 앞 답의 도구 호출마다 하나
}

// ToolCall은 모델이 요청한 도구 호출이다. 이름과 인자는 검사하지 않은 값이다.
type ToolCall struct {
	ID   string
	Name string
	Args jsontext.Value
}

// ToolResult는 도구 호출의 결과다.
type ToolResult struct {
	CallID  string
	Text    string
	IsError bool
}

// Response.Stop 값. 그 밖의 값은 제공자가 준 그대로이고 정상 종료가 아니다.
const (
	StopEnd     = "end_turn"
	StopToolUse = "tool_use"
)

// Response는 모델의 답이다.
type Response struct {
	Text      string
	ToolCalls []ToolCall
	Stop      string
	Usage     Usage
	// raw는 제공자 형식의 원문이다. 추론 블록의 서명까지 그대로 돌려보내야 해서 다른 필드로 다시 만들지 않는다.
	raw any
}

// Usage는 토큰 사용량이다. 캐시에 쓰거나 캐시에서 읽은 입력도 InputTokens에 넣는다.
type Usage struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
}

// Total은 입력과 출력의 합이다.
func (u Usage) Total() int64 { return u.InputTokens + u.OutputTokens }

// Error는 제공자 호출의 실패다. 제공자의 오류 문구에는 보낸 글이 섞일 수 있어 종류만 담는다.
type Error struct {
	Status    int    // HTTP 상태. 응답을 받지 못했으면 0
	Kind      string // 제공자의 오류 종류나 실패한 단계
	Retryable bool   // 같은 요청을 다시 보내면 성공할 수 있는지
}

func (e *Error) Error() string {
	return fmt.Sprintf("모델 호출 실패: %s(HTTP %d)", e.Kind, e.Status)
}
