package botdef

import (
	"slices"
	"testing"

	"github.com/bot-loop/bot-runtime/registry"
)

func TestLintRegistry(t *testing.T) {
	reg := &registry.Registry{
		Tools: map[string]registry.Tool{
			"read_pull_request": {ReadOnly: true, BotGuardPath: "/pulls"}, // code-research 예시가 쓴다
			"read_docs":         {ReadOnly: true, OntologyQuery: "docs"},
			"merge_pull":        {BotGuardPath: "/merge"},
		},
		Actions: map[string]registry.Action{
			"ask":     {ID: "ask", ProposerBots: []string{"ops-board", "doc-answer"}},
			"promote": {ID: "promote", ProposerBots: []string{"deploy-verify"}},
			"close":   {ID: "close"},
		},
	}
	cases := []struct {
		name, tools, actions string
		want                 []string // "경로 규칙"
	}{
		{"등록된 도구와 허용된 액션 통과", "[read_docs, read_pull_request]", "[ask]", nil},
		{"없는 도구", "[read_docs, none]", "[]", []string{"/tools/1 unknown_tool"}},
		{"쓰기 도구", "[merge_pull]", "[]", []string{"/tools/0 write_tool"}},
		{"없는 액션", "[]", "[ask, none]", []string{"/actions/1 unknown_action"}},
		{"다른 봇만 제안할 수 있는 액션", "[]", "[promote]", []string{"/actions/0 action_proposer"}},
		{"봇이 제안할 수 없는 액션", "[]", "[close]", []string{"/actions/0 action_proposer"}},
		{"한 번에 모두 보고", "[none, merge_pull]", "[none, promote]",
			[]string{"/tools/0 unknown_tool", "/tools/1 write_tool", "/actions/0 unknown_action", "/actions/1 action_proposer"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := copyExamples(t)
			edit(t, dir, "doc-answer/bot.yaml", "tools: []", "tools: "+c.tools)
			edit(t, dir, "doc-answer/bot.yaml", "actions: []", "actions: "+c.actions)
			_, invalid, err := lint(dir, reg)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, e := range invalid {
				for _, p := range e.Problems {
					got = append(got, p.Path+" "+p.Keyword)
				}
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}
