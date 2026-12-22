package eval

import (
	"context"
	"fmt"

	"github.com/bot-loop/bot-runtime/botdef"
)

// Result는 정의 하나의 평가 결과다.
type Result struct {
	ID           string       `json:"id"`
	Version      string       `json:"version"`
	SettingsHash string       `json:"settings_hash"`
	Passed       bool         `json:"passed"`
	Error        string       `json:"error,omitempty"` // 사례를 실행하지 못한 이유
	Cases        []CaseResult `json:"cases"`
}

// CaseResult는 사례 하나의 결과다. 모든 입력의 모든 반복이 통과해야 통과다.
type CaseResult struct {
	Name       string   `json:"name"`
	Passed     bool     `json:"passed"`
	Runs       int      `json:"runs"` // 입력 수 × 반복 수
	PassedRuns int      `json:"passed_runs"`
	Reasons    []string `json:"reasons,omitempty"`
}

// Evaluate는 botdef.Lint를 통과한 선언형 정의 하나를 평가한다. open은 설정에 맞는 모델을 돌려준다.
func Evaluate(ctx context.Context, dir string, def *botdef.Definition, open func(Settings) (Model, error), budget *Budget) Result {
	r := Result{ID: def.ID, Cases: []CaseResult{}}
	if err := r.run(ctx, dir, def, open, budget); err != nil {
		r.Error = err.Error()
		r.Passed = false
	}
	return r
}

func (r *Result) run(ctx context.Context, dir string, def *botdef.Definition, open func(Settings) (Model, error), budget *Budget) (err error) {
	if r.Version, err = botdef.Version(dir); err != nil {
		return err
	}
	s, err := loadSuite(dir, def)
	if err != nil {
		return err
	}
	settings, err := loadSettings(dir, def, s.ReasoningEffort)
	if err != nil {
		return err
	}
	if r.SettingsHash, err = settings.Hash(); err != nil {
		return err
	}
	model, err := open(settings)
	if err != nil {
		return err
	}
	r.Passed = true
	for _, c := range s.Cases {
		result := CaseResult{Name: c.Name, Runs: len(c.Inputs) * s.Repeat}
	runs:
		for i, in := range c.Inputs {
			for attempt := 1; attempt <= s.Repeat; attempt++ {
				resp, err := budget.ask(ctx, model, Request{Settings: settings, Input: in, Attempt: attempt},
					def.Budget.MaxTokensPerRun, def.Budget.Timeout.Duration)
				var reasons []string
				if err != nil {
					reasons = []string{err.Error()}
				} else {
					reasons = c.check(resp.Text, s.Abstain)
				}
				for _, reason := range reasons {
					result.Reasons = append(result.Reasons, fmt.Sprintf("입력 %d, 반복 %d: %s", i+1, attempt, reason))
				}
				if len(reasons) == 0 {
					result.PassedRuns++
				}
				if budget.stopped != "" {
					break runs
				}
			}
		}
		result.Passed = result.PassedRuns == result.Runs
		r.Passed = r.Passed && result.Passed
		r.Cases = append(r.Cases, result)
	}
	return nil
}
