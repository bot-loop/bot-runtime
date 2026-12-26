// Package ajvcases는 다른 언어용 골든 사례를 Ajv로 판정하는 CI 단계를 검사한다.
package ajvcases

import (
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

// 단계가 빠지거나 실패가 가려지면 Go와 Ajv의 판정이 갈려도 CI가 통과한다.
func TestStepFailsCheck(t *testing.T) {
	data, err := os.ReadFile("../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	var w struct {
		Jobs map[string]map[string]any `yaml:"jobs"`
	}
	if err := yaml.Load(data, &w); err != nil {
		t.Fatal(err)
	}
	check := w.Jobs["check"]
	if _, ok := check["continue-on-error"]; ok {
		t.Error("check에 continue-on-error가 있음")
	}
	steps, _ := check["steps"].([]any)
	for _, s := range steps {
		step, _ := s.(map[string]any)
		if step["name"] != "ajv golden cases" {
			continue
		}
		// if, continue-on-error, shell은 실패를 가릴 수 있어 다른 키를 받지 않는다.
		if keys := slices.Sorted(maps.Keys(step)); !slices.Equal(keys, []string{"name", "run", "working-directory"}) {
			t.Errorf("단계의 키 %q", keys)
		}
		if step["working-directory"] != "tools/ajvcases" {
			t.Errorf("working-directory %v", step["working-directory"])
		}
		run, _ := step["run"].(string)
		want := []string{"npm ci --ignore-scripts", "node --test", "node check.mjs ../../task/testdata"}
		if got := strings.Split(strings.TrimSpace(run), "\n"); !slices.Equal(got, want) {
			t.Errorf("명령 %q, 기대값 %q", got, want)
		}
		return
	}
	t.Fatal("ajv golden cases 단계가 없음")
}
