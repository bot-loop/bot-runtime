package main

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bot-loop/bot-runtime/botdef"
)

// change는 버전이 바뀐 정의 하나다.
type change struct {
	id            string
	owner         string // 바꾸기 전 소유 팀. 새 정의면 새 소유 팀
	before, after string // 정의 버전. 없으면 빈 문자열
	raises        []string
}

// diff는 base와 head의 bots/에서 버전이 다른 정의를 id 순서로 돌려준다.
func diff(base, head string, headDefs []*botdef.Definition) ([]change, error) {
	baseBots := filepath.Join(base, "bots")
	// base의 invalid는 버린다. 그렇게 빠진 정의는 아래에서 상향으로 처리한다.
	baseDefs, _, err := botdef.Lint(baseBots)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(baseBots)
	if err != nil {
		return nil, err
	}
	before, after := byID(baseDefs), byID(headDefs)
	existed := map[string]bool{}
	var ids []string
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			existed[e.Name()] = true
			ids = append(ids, e.Name())
		}
	}
	for id := range after {
		if !existed[id] {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)

	var changes []change
	for _, id := range ids {
		c := change{id: id}
		if existed[id] {
			if c.before, err = botdef.Version(filepath.Join(baseBots, id)); err != nil {
				return nil, err
			}
		}
		if after[id] != nil {
			if c.after, err = botdef.Version(filepath.Join(head, "bots", id)); err != nil {
				return nil, err
			}
		}
		if c.before == c.after {
			continue
		}
		if existed[id] && before[id] == nil {
			c.raises = append(c.raises, "이전 정의를 읽을 수 없음")
		}
		c.raises = append(c.raises, raises(before[id], after[id])...)
		if d := cmp.Or(before[id], after[id]); d != nil {
			c.owner = d.Owner
		}
		changes = append(changes, c)
	}
	return changes, nil
}

func byID(defs []*botdef.Definition) map[string]*botdef.Definition {
	m := map[string]*botdef.Definition{}
	for _, d := range defs {
		m[d.ID] = d
	}
	return m
}

// raises는 런타임 담당 승인이 더 필요한 항목이다. 없던 정의(before nil)는 동작과 예산이 0인 정의와 비교한다.
// 그러지 않으면 정의를 지웠다가 다시 만들거나 id를 바꿔 예산을 올릴 수 있다.
func raises(before, after *botdef.Definition) []string {
	var items []string
	if (before != nil && before.Tier == "core") || (after != nil && after.Tier == "core") {
		items = append(items, "tier: core")
	}
	if after == nil {
		return items
	}
	if before == nil {
		before = new(botdef.Definition)
	}
	for _, a := range after.Actions {
		if !slices.Contains(before.Actions, a) {
			items = append(items, "actions 추가: "+a)
		}
	}
	if before.DataScope != after.DataScope {
		items = append(items, fmt.Sprintf("data_scope: %s → %s", cmp.Or(before.DataScope, "없음"), after.DataScope))
	}
	b, a := before.Budget, after.Budget
	for _, f := range []struct {
		name          string
		up            bool
		before, after any
	}{
		{"max_concurrency", a.MaxConcurrency > b.MaxConcurrency, b.MaxConcurrency, a.MaxConcurrency},
		{"max_runs_per_day", a.MaxRunsPerDay > b.MaxRunsPerDay, b.MaxRunsPerDay, a.MaxRunsPerDay},
		{"max_tokens_per_run", a.MaxTokensPerRun > b.MaxTokensPerRun, b.MaxTokensPerRun, a.MaxTokensPerRun},
		{"timeout", a.Timeout.Duration > b.Timeout.Duration, b.Timeout, a.Timeout},
		{"max_cost_per_day", a.MaxCostPerDay > b.MaxCostPerDay, b.MaxCostPerDay, a.MaxCostPerDay},
		// 아래 둘의 0은 정의에 없다는 뜻이라 지우는 것도 올리는 것으로 본다.
		{"max_steps_per_run", a.MaxStepsPerRun > b.MaxStepsPerRun || a.MaxStepsPerRun == 0 && b.MaxStepsPerRun > 0, b.MaxStepsPerRun, a.MaxStepsPerRun},
		{"max_cost_per_run", a.MaxCostPerRun > b.MaxCostPerRun || a.MaxCostPerRun == 0 && b.MaxCostPerRun > 0, b.MaxCostPerRun, a.MaxCostPerRun},
	} {
		if f.up {
			items = append(items, fmt.Sprintf("budget.%s: %v → %v", f.name, f.before, f.after))
		}
	}
	return items
}

// runtimeRaises는 모든 정의에 걸리는 bots/runtime.yaml의 상향 항목이다.
func runtimeRaises(base, head string) ([]string, error) {
	after, err := botdef.ReadRuntime(filepath.Join(head, "bots"))
	if err != nil {
		return nil, err
	}
	var items []string
	before, err := botdef.ReadRuntime(filepath.Join(base, "bots"))
	if err != nil {
		// 올렸는지 알 수 없으므로 상향으로 보고, 값이 없는 설정과 비교한다.
		items = append(items, "이전 설정을 읽을 수 없음")
		before = new(botdef.RuntimeConfig)
	}
	if after.MaxTotalConcurrency > before.MaxTotalConcurrency {
		items = append(items, fmt.Sprintf("max_total_concurrency: %d → %d", before.MaxTotalConcurrency, after.MaxTotalConcurrency))
	}
	for _, p := range after.InternalProviders {
		if !slices.Contains(before.InternalProviders, p) {
			items = append(items, "internal_providers 추가: "+p)
		}
	}
	return items, nil
}

func render(changes []change, runtime []string) string {
	var b strings.Builder
	b.WriteString("## 봇 정의 변경\n\n")
	if len(changes) == 0 {
		b.WriteString("바뀐 정의 없음\n")
	} else {
		b.WriteString("| 정의 | 이전 버전 | 새 버전 | 상향 항목 |\n|---|---|---|---|\n")
	}
	for _, c := range changes {
		_, _ = fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", c.id,
			cmp.Or(c.before, "없음"), cmp.Or(c.after, "삭제"), cmp.Or(strings.Join(c.raises, "<br>"), "없음"))
	}
	if len(runtime) > 0 {
		_, _ = fmt.Fprintf(&b, "\nbots/runtime.yaml 상향 항목\n\n- %s\n", strings.Join(runtime, "\n- "))
	}
	return b.String()
}
