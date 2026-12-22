package eval

import (
	"os"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

const workflowFile = "../.github/workflows/eval.yml"

// checkWorkflow는 PR에서 온 코드가 모델 키를 볼 수 있는 구성을 찾는다.
func checkWorkflow(data []byte) (problems []string, err error) {
	var w map[string]any
	if err := yaml.Load(data, &w); err != nil {
		return nil, err
	}
	on, _ := w["on"].(map[string]any)
	if _, ok := on["pull_request"]; !ok {
		problems = append(problems, "pull_request에서 실행하지 않음")
	}
	for event := range on {
		// pull_request_target과 workflow_run은 포크 PR에도 저장소 비밀값을 준다.
		if event != "pull_request" && event != "schedule" && event != "workflow_dispatch" {
			problems = append(problems, "허용하지 않은 이벤트 "+event)
		}
	}
	jobs, _ := w["jobs"].(map[string]any)
	delete(w, "jobs")
	jobs["(공통)"] = w
	for name, job := range jobs {
		text, err := yaml.Marshal(job)
		if err != nil {
			return nil, err
		}
		condition, _ := job.(map[string]any)["if"].(string)
		if strings.Contains(string(text), "secrets") && condition != "github.event_name != 'pull_request'" {
			problems = append(problems, "PR에서 실행되는 "+name+"에 비밀값이 있음")
		}
	}
	defaults, _ := w["defaults"].(map[string]any)
	if run, _ := defaults["run"].(map[string]any); run["shell"] != "bash" {
		problems = append(problems, "pipefail이 꺼져 평가 실패가 가려짐")
	}
	return problems, nil
}

func TestWorkflowKeepsKeyFromPullRequests(t *testing.T) {
	data, err := os.ReadFile(workflowFile)
	if err != nil {
		t.Fatal(err)
	}
	workflow := string(data)
	if !strings.Contains(workflow, "secrets.EVAL_MODEL_API_KEY") {
		t.Fatal("모델 키를 쓰는 job이 없음")
	}
	problems, err := checkWorkflow(data)
	if err != nil || len(problems) > 0 {
		t.Fatal(problems, err)
	}
	const secret = "    env: {KEY: \"${{ secrets.EVAL_MODEL_API_KEY }}\"}\n"
	cases := []struct{ name, old, new, want string }{
		{"pull_request_target", "  pull_request:\n", "  pull_request:\n  pull_request_target:\n", "허용하지 않은 이벤트 pull_request_target"},
		{"PR job에 키", "    if: github.event_name == 'pull_request'\n", "    if: github.event_name == 'pull_request'\n" + secret, "eval에 비밀값"},
		{"live의 조건 삭제", "    if: github.event_name != 'pull_request'\n", "", "live에 비밀값"},
		{"모든 job에 키", "jobs:\n", "env: {KEY: \"${{ secrets.EVAL_MODEL_API_KEY }}\"}\njobs:\n", "(공통)에 비밀값"},
		{"pipefail 없음", "shell: bash", "shell: sh", "pipefail"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if !strings.Contains(workflow, c.old) {
				t.Fatalf("%q가 없음", c.old)
			}
			problems, err := checkWorkflow([]byte(strings.Replace(workflow, c.old, c.new, 1)))
			if err != nil || !strings.Contains(strings.Join(problems, "\n"), c.want) {
				t.Errorf("%q, %v", problems, err)
			}
		})
	}
}
