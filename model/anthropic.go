package model

import (
	"cmp"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"net/http"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/anthropics/anthropic-sdk-go/v2/packages/param"

	"github.com/bot-loop/bot-runtime/netout"
)

const (
	// AnthropicProvider는 정의의 models[].provider에 적는 이름이다.
	AnthropicProvider = "anthropic"
	// AnthropicURL은 Anthropic API의 주소다. netout.New에 넘긴다.
	AnthropicURL = "https://api.anthropic.com"
)

// Anthropic은 Claude API다.
type Anthropic struct{ messages anthropic.MessageService }

// NewAnthropic은 netout.New가 만든 클라이언트로 부르는 Anthropic을 만든다.
// SDK는 ANTHROPIC_* 환경 변수의 키, 주소, 헤더를 스스로 읽으므로 끈다. 워커가 고른 키와 주소만 쓴다.
func NewAnthropic(key string, client *http.Client) *Anthropic {
	c := anthropic.NewClient(
		option.WithoutEnvironmentDefaults(),
		option.WithBaseURL(AnthropicURL),
		option.WithAPIKey(key),
		option.WithHTTPClient(client),
	)
	return &Anthropic{c.Messages}
}

// Generate는 스트림으로 받는다. 답이 길어도 중간의 프록시가 조용한 연결로 보고 끊지 않는다.
func (a *Anthropic) Generate(ctx context.Context, r Request) (Response, error) {
	params, err := anthropicParams(r)
	if err != nil {
		return Response{}, err
	}
	stream := a.messages.NewStreaming(ctx, params)
	defer func() { _ = stream.Close() }()
	var m anthropic.Message
	for stream.Next() {
		if err := m.Accumulate(stream.Current()); err != nil {
			return Response{Usage: anthropicUsage(m.Usage)}, &Error{Kind: "stream"}
		}
	}
	usage := anthropicUsage(m.Usage)
	if err := stream.Err(); err != nil {
		return Response{Usage: usage}, anthropicError(err)
	}
	if m.StopReason == "" { // 끝을 알리는 이벤트 없이 스트림이 닫힘
		return Response{Usage: usage}, &Error{Kind: "stream", Retryable: true}
	}
	res := Response{Stop: string(m.StopReason), Usage: usage, raw: m.ToParam()}
	for _, block := range m.Content {
		switch b := block.AsAny().(type) {
		case anthropic.TextBlock:
			res.Text += b.Text
		case anthropic.ToolUseBlock:
			res.ToolCalls = append(res.ToolCalls, ToolCall{b.ID, b.Name, jsontext.Value(b.Input)})
		}
	}
	return res, nil
}

func anthropicParams(r Request) (anthropic.MessageNewParams, error) {
	params := anthropic.MessageNewParams{
		Model:        r.Model,
		MaxTokens:    r.MaxOutputTokens,
		System:       []anthropic.TextBlockParam{{Text: r.System}},
		OutputConfig: anthropic.OutputConfigParam{Effort: anthropic.OutputConfigEffort(r.Effort)},
		CacheControl: anthropic.NewCacheControlEphemeralParam(), // 도구 루프는 같은 앞부분을 매번 다시 보낸다
	}
	for _, t := range r.Tools {
		params.Tools = append(params.Tools, anthropic.ToolUnionParam{OfTool: &anthropic.ToolParam{
			Name:        t.Name,
			Description: anthropic.String(t.Description),
			InputSchema: param.Override[anthropic.ToolInputSchemaParam](json.RawMessage(t.InputSchema)),
		}})
	}
	for _, m := range r.Messages {
		switch {
		case m.Reply != nil:
			raw, ok := m.Reply.raw.(anthropic.MessageParam)
			if !ok {
				return params, errors.New("model: Generate가 돌려주지 않은 답은 대화에 넣을 수 없음")
			}
			params.Messages = append(params.Messages, raw)
		case m.Results != nil:
			var blocks []anthropic.ContentBlockParamUnion
			for _, res := range m.Results {
				blocks = append(blocks, anthropic.NewToolResultBlock(res.CallID, res.Text, res.IsError))
			}
			params.Messages = append(params.Messages, anthropic.NewUserMessage(blocks...))
		default:
			params.Messages = append(params.Messages, anthropic.NewUserMessage(anthropic.NewTextBlock(m.Text)))
		}
	}
	return params, nil
}

func anthropicUsage(u anthropic.Usage) Usage {
	return Usage{u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens, u.OutputTokens}
}

// anthropicError는 SDK가 스스로 재시도한 뒤에도 남은 오류를 나눈다.
func anthropicError(err error) error {
	var api *anthropic.Error
	var proxy *netout.ProxyError
	switch {
	case errors.As(err, &api):
		kind := cmp.Or(string(api.Type()), "unknown_error")
		retry := api.StatusCode == http.StatusRequestTimeout || api.StatusCode == http.StatusConflict ||
			api.StatusCode == http.StatusTooManyRequests || api.StatusCode >= 500 ||
			// 스트림 도중의 오류는 상태가 200이라 종류로 가린다
			strings.Contains(" overloaded_error api_error rate_limit_error timeout_error ", " "+kind+" ")
		return &Error{Status: api.StatusCode, Kind: kind, Retryable: retry}
	case errors.Is(err, netout.ErrNotAllowed):
		return &Error{Kind: "egress_not_allowed"}
	case errors.As(err, &proxy):
		return &Error{Status: proxy.StatusCode, Kind: "egress_proxy", Retryable: proxy.Retryable()}
	default:
		return &Error{Kind: "connection", Retryable: true}
	}
}
