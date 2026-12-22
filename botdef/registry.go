package botdef

import (
	"fmt"
	"slices"

	"github.com/bot-loop/bot-runtime/registry"
)

// 등록부 대조 규칙 이름. CodeLint 문제의 Keyword다.
const (
	RuleUnknownTool    = "unknown_tool"
	RuleWriteTool      = "write_tool"
	RuleUnknownAction  = "unknown_action"
	RuleActionProposer = "action_proposer"
)

// checkRegistry는 정의의 tools와 actions가 등록부에 있고 이 봇이 쓸 수 있는 것인지 확인한다.
func checkRegistry(def *Definition, reg *registry.Registry, report func(pointer, rule, format string, args ...any)) {
	for i, name := range def.Tools {
		at := fmt.Sprintf("/tools/%d", i)
		tool, ok := reg.Tools[name]
		switch {
		case !ok:
			report(at, RuleUnknownTool, "도구 %q가 registry/tools.yaml에 없음", name)
		case !tool.ReadOnly:
			report(at, RuleWriteTool, "도구 %q는 읽기 전용이 아님. 변경은 actions로 제안해야 함", name)
		}
	}
	for i, id := range def.Actions {
		at := fmt.Sprintf("/actions/%d", i)
		action, ok := reg.Actions[id]
		switch {
		case !ok:
			report(at, RuleUnknownAction, "액션 유형 %q가 registry/actions.json에 없음", id)
		case !slices.Contains(action.ProposerBots, def.ID):
			report(at, RuleActionProposer, "액션 유형 %q의 proposers.bots에 봇 %q가 없음", id, def.ID)
		}
	}
}
