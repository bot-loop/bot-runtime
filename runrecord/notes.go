// Package runrecord는 실행 하나를 bot-record의 record.Run 하나로 남긴다. 대사에 쓰는 수는 tally가 센다.
// 계약은 docs/design/tasks/rt-record.md.
package runrecord

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"maps"
	"sync"
	"time"

	"github.com/bot-loop/bot-record/record"
)

type notesKey struct{}

// Notes는 활동 하나가 도는 동안 남긴 속성과 단계다.
type Notes struct {
	mu    sync.Mutex
	attrs record.Span
	steps []record.Step
}

// Begin은 ctx에 Notes를 둔다. 그 뒤로 Set, Model, Tool이 여기에 모인다.
func Begin(ctx context.Context) (context.Context, *Notes) {
	n := &Notes{attrs: record.Span{}}
	return context.WithValue(ctx, notesKey{}, n), n
}

func add(ctx context.Context, f func(*Notes)) {
	n, ok := ctx.Value(notesKey{}).(*Notes)
	if !ok {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	f(n)
}

// Set은 이 실행의 기록에 봇 고유 속성을 더한다. 이름은 bot.으로 시작하고 값은 문자열, 숫자, 불리언이다.
// 원문을 넣지 않는다. bot-record의 검사에 걸리면 실행이 실패한다. Begin을 거치지 않은 ctx면 아무것도 하지 않는다.
func Set(ctx context.Context, attrs record.Span) {
	add(ctx, func(n *Notes) { maps.Copy(n.attrs, attrs) })
}

// Model은 start에 시작해 지금 끝난 모델 호출을 단계로 더한다.
func Model(ctx context.Context, start time.Time, provider, model string, inputTokens, outputTokens int64) {
	step(ctx, start, "model", record.Span{
		record.ProviderName: provider, record.RequestModel: model,
		record.InputTokens: inputTokens, record.OutputTokens: outputTokens,
	})
}

// Tool은 start에 시작해 지금 끝난 읽기 도구 호출을 단계로 더한다.
func Tool(ctx context.Context, start time.Time, name string, failed bool) {
	status := "ok"
	if failed {
		status = "error"
	}
	step(ctx, start, "tool", record.Span{record.ToolName: name, record.ToolReadonly: true, record.ToolResultStatus: status})
}

func step(ctx context.Context, start time.Time, name string, attrs record.Span) {
	s := record.Step{Name: name, Start: start, End: time.Now(), Attrs: attrs}
	add(ctx, func(n *Notes) { n.steps = append(n.steps, s) })
}

// Partial은 활동의 결과나 실패한 활동의 오류 details에 넣어 워크플로로 보내는 기록이다.
// Run은 record.Run의 JSON이고, 작업에서 나오는 속성과 실행 시각은 Execute가 채운다.
type Partial struct {
	Run jsontext.Value `json:"run,omitzero"`
}

// Partial은 지금까지 모인 기록이다. JSON으로 쓸 수 없는 값이 있으면 오류다.
func (n *Notes) Partial() (Partial, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	data, err := json.Marshal(record.Run{Attrs: n.attrs, Steps: n.steps})
	if err != nil {
		return Partial{}, fmt.Errorf("runrecord: 기록을 JSON으로 쓸 수 없음: %w", err)
	}
	return Partial{Run: data}, nil
}
