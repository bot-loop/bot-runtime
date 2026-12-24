package model

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/bot-loop/bot-runtime/netout"
)

// wire는 보낸 요청을 남기고 정한 응답을 차례로 돌려주는 연결이다. 응답이 떨어지면 마지막 것을 되풀이한다.
type wire struct {
	requests []*http.Request
	bodies   []map[string]jsontext.Value
	replies  []func() (*http.Response, error)
}

func (w *wire) RoundTrip(r *http.Request) (*http.Response, error) {
	data, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	var body map[string]jsontext.Value
	if err := json.Unmarshal(data, &body); err != nil {
		return nil, err
	}
	w.requests, w.bodies = append(w.requests, r), append(w.bodies, body)
	res, err := w.replies[min(len(w.requests), len(w.replies))-1]()
	if res != nil {
		res.Request = r
	}
	return res, err
}

func reply(status int, contentType, body string) func() (*http.Response, error) {
	return func() (*http.Response, error) {
		return &http.Response{
			StatusCode: status,
			Header:     http.Header{"Content-Type": {contentType}, "Retry-After-Ms": {"1"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	}
}

func events(list ...string) func() (*http.Response, error) {
	var b strings.Builder
	for _, data := range list {
		var e struct{ Type string }
		if err := json.Unmarshal([]byte(data), &e); err != nil {
			panic(err)
		}
		_, _ = fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", e.Type, data)
	}
	return reply(http.StatusOK, "text/event-stream", b.String())
}

const (
	messageStart = `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"cache_creation_input_tokens":200,"cache_read_input_tokens":3000,"output_tokens":1}}}`
	messageStop  = `{"type":"message_stop"}`
)

// toolUse는 추론 블록 뒤에 도구를 부르는 답이다.
func toolUse() func() (*http.Response, error) {
	return events(messageStart,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"c2lnbmVk"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"read_issue","input":{}}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"number\":"}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"7}"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":40}}`,
		messageStop)
}

func text(s string) func() (*http.Response, error) {
	return events(messageStart,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":%q}}`, s),
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":5}}`,
		messageStop)
}

func connect(w *wire) *Anthropic { return NewAnthropic("test-key", &http.Client{Transport: w}) }

var request = Request{
	Model: "claude-test", Effort: "medium", System: "지침",
	Tools: []Tool{{"read_issue", "이슈를 읽는다",
		jsontext.Value(`{"type":"object","properties":{"number":{"type":"integer"}},"required":["number"],"additionalProperties":false}`)}},
	Messages:        []Message{{Text: "질문"}},
	MaxOutputTokens: 1000,
}

func compact(t *testing.T, v []byte) string {
	t.Helper()
	var b bytes.Buffer
	if err := json.Compact(&b, v); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestAnthropic_ToolRoundTrip(t *testing.T) {
	w := &wire{replies: []func() (*http.Response, error){toolUse(), text("답")}}
	c := connect(w)
	first, err := c.Generate(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if first.Stop != StopToolUse || len(first.ToolCalls) != 1 || first.ToolCalls[0].Name != "read_issue" ||
		first.ToolCalls[0].ID != "toolu_1" || string(first.ToolCalls[0].Args) != `{"number":7}` {
		t.Errorf("첫 답 %+v", first)
	}
	if want := (Usage{3210, 40}); first.Usage != want {
		t.Errorf("사용량 %+v, 기대값 %+v. 캐시에 쓰고 읽은 입력도 세야 함", first.Usage, want)
	}

	next := request
	next.Messages = append(slices.Clone(request.Messages), Message{Reply: &first},
		Message{Results: []ToolResult{{CallID: "toolu_1", Text: "결과", IsError: true}}})
	second, err := c.Generate(t.Context(), next)
	if err != nil {
		t.Fatal(err)
	}
	if second.Text != "답" || second.Stop != StopEnd || second.Usage != (Usage{3210, 5}) {
		t.Errorf("둘째 답 %+v", second)
	}

	var sent []struct {
		Role    string
		Content []jsontext.Value
	}
	if err := json.Unmarshal(w.bodies[1]["messages"], &sent); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 3 || sent[1].Role != "assistant" || len(sent[1].Content) != 2 || sent[2].Role != "user" {
		t.Fatalf("둘째 요청의 대화 %s", w.bodies[1]["messages"])
	}
	// 서명한 추론 블록을 빼거나 고치면 API가 거부한다
	if got := compact(t, sent[1].Content[0]); !strings.Contains(got, `"signature":"c2lnbmVk"`) || !strings.Contains(got, `"type":"thinking"`) {
		t.Errorf("추론 블록 %s", got)
	}
	if got := string(sent[2].Content[0]); !strings.Contains(got, `"tool_use_id":"toolu_1"`) || !strings.Contains(got, `"is_error":true`) {
		t.Errorf("도구 결과 %s", got)
	}
	// 앞부분이 바뀌면 추론 블록이 무효가 되고 캐시도 못 쓴다
	for _, key := range []string{"system", "tools"} {
		if a, b := string(w.bodies[0][key]), string(w.bodies[1][key]); a == "" || a != b {
			t.Errorf("%s가 요청마다 다름: %s, %s", key, a, b)
		}
	}
}

func TestAnthropic_RequestBody(t *testing.T) {
	// SDK가 환경 변수에서 스스로 읽는 값은 쓰지 않는다
	t.Setenv("ANTHROPIC_API_KEY", "env-key")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "env-token")
	t.Setenv("ANTHROPIC_BASE_URL", "https://elsewhere.example")
	t.Setenv("ANTHROPIC_CUSTOM_HEADERS", "X-From-Env: 1")
	w := &wire{replies: []func() (*http.Response, error){text("답")}}
	if _, err := connect(w).Generate(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	body := w.bodies[0]
	for _, name := range []string{"temperature", "top_p", "top_k"} {
		if v, ok := body[name]; ok {
			t.Errorf("요청 본문에 %s=%s가 있음", name, v)
		}
	}
	for key, want := range map[string]string{
		"model": `"claude-test"`, "max_tokens": `1000`, "stream": `true`, "output_config": `{"effort":"medium"}`,
	} {
		if got := string(body[key]); got != want {
			t.Errorf("%s %s, 기대값 %s", key, got, want)
		}
	}
	if got := string(body["tools"]); !strings.Contains(got, `"additionalProperties":false`) || !strings.Contains(got, `"required":["number"]`) {
		t.Errorf("도구 스키마 %s", got)
	}
	r := w.requests[0]
	if r.URL.String() != AnthropicURL+"/v1/messages" {
		t.Errorf("주소 %s", r.URL)
	}
	headers := fmt.Sprint(r.Header)
	if !strings.Contains(headers, "test-key") || strings.Contains(headers, "env-") || r.Header.Get("X-From-Env") != "" {
		t.Error("넘긴 키만 써야 함")
	}
}

func TestAnthropic_Errors(t *testing.T) {
	failure := func(status int, kind string) func() (*http.Response, error) {
		return reply(status, "application/json", fmt.Sprintf(`{"type":"error","error":{"type":%q,"message":"보낸 글의 일부"}}`, kind))
	}
	broken := func(err error) func() (*http.Response, error) {
		return func() (*http.Response, error) { return nil, err }
	}
	for name, c := range map[string]struct {
		reply func() (*http.Response, error)
		want  Error
		used  int64
	}{
		"잘못된 요청":     {failure(400, "invalid_request_error"), Error{400, "invalid_request_error", false}, 0},
		"인증":         {failure(401, "authentication_error"), Error{401, "authentication_error", false}, 0},
		"호출 한도":      {failure(429, "rate_limit_error"), Error{429, "rate_limit_error", true}, 0},
		"과부하":        {failure(529, "overloaded_error"), Error{529, "overloaded_error", true}, 0},
		"스트림 중 과부하":  {events(messageStart, `{"type":"error","error":{"type":"overloaded_error","message":"보낸 글의 일부"}}`), Error{200, "overloaded_error", true}, 3211},
		"끝나지 않은 스트림": {events(messageStart), Error{0, "stream", true}, 3211},
		"허용 목록 밖":    {broken(netout.ErrNotAllowed), Error{0, "egress_not_allowed", false}, 0},
		"프록시의 거부":    {broken(&netout.ProxyError{StatusCode: 404, Err: errors.New("x")}), Error{404, "egress_proxy", false}, 0},
		"프록시 중단":     {broken(&netout.ProxyError{Err: errors.New("x")}), Error{0, "egress_proxy", true}, 0},
		"연결 끊김":      {broken(io.ErrUnexpectedEOF), Error{0, "connection", true}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel() // SDK가 다시 시도하는 사이의 대기가 겹치게 한다
			res, err := connect(&wire{replies: []func() (*http.Response, error){c.reply}}).Generate(t.Context(), request)
			var got *Error
			if !errors.As(err, &got) || *got != c.want {
				t.Fatalf("오류 %#v, 기대값 %+v", err, c.want)
			}
			if strings.Contains(err.Error(), "보낸 글") {
				t.Errorf("오류에 제공자의 문구가 들어감: %v", err)
			}
			if res.Usage.Total() != c.used {
				t.Errorf("쓴 토큰 %d, 기대값 %d", res.Usage.Total(), c.used)
			}
		})
	}
}

// 받은 원문이 없는 답을 넣으면 추론 블록이 빠진 대화를 보내게 된다.
func TestAnthropic_RejectsForeignReply(t *testing.T) {
	w := &wire{replies: []func() (*http.Response, error){text("답")}}
	r := request
	r.Messages = []Message{{Text: "질문"}, {Reply: &Response{Text: "만든 답"}}}
	if _, err := connect(w).Generate(t.Context(), r); err == nil || len(w.requests) != 0 {
		t.Errorf("오류 %v, 요청 %d번", err, len(w.requests))
	}
}
