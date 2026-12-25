package eval

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

const (
	workflowDir  = "../.github/workflows"
	workflowFile = workflowDir + "/eval.yml"
)

type section struct{ name, condition, text string }

// sections는 워크플로를 job별 본문과 나머지 「(공통)」으로 나눈다.
// GitHub 식은 이름의 대소문자를 가리지 않으므로 본문을 소문자로 바꾼다.
func sections(w map[string]any) ([]section, error) {
	jobs, ok := w["jobs"].(map[string]any)
	if !ok {
		return nil, errors.New("jobs가 없음")
	}
	parts := map[string]any{"(공통)": map[string]any{}}
	for key, value := range w {
		if key != "jobs" {
			parts["(공통)"].(map[string]any)[key] = value
		}
	}
	for name, job := range jobs {
		parts[name] = job
	}
	var out []section
	for name, part := range parts {
		text, err := yaml.Marshal(part)
		if err != nil {
			return nil, err
		}
		body, _ := part.(map[string]any)
		condition, _ := body["if"].(string)
		out = append(out, section{name, condition, strings.ToLower(string(text))})
	}
	return out, nil
}

// checkWorkflow는 PR에서 온 코드나 live가 아닌 job이 모델 키를 볼 수 있거나 평가 실패가 가려지는 구성을 찾는다.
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
	parts, err := sections(w)
	if err != nil {
		return nil, err
	}
	for _, part := range parts {
		if strings.Contains(part.text, "secrets") && part.condition != "github.event_name != 'pull_request'" {
			problems = append(problems, "PR에서 실행되는 "+part.name+"에 비밀값이 있음")
		}
		if part.name != "live" && readsKey(part.text) {
			problems = append(problems, "live가 아닌 "+part.name+"가 모델 키를 읽을 수 있음")
		}
		// 값이 식일 수 있어 false를 포함해 키 자체를 받지 않는다.
		if strings.Contains(part.text, "continue-on-error") {
			problems = append(problems, part.name+"의 continue-on-error로 평가 실패가 가려짐")
		}
	}
	defaults, _ := w["defaults"].(map[string]any)
	if run, _ := defaults["run"].(map[string]any); run["shell"] != "bash" {
		problems = append(problems, "pipefail이 꺼져 평가 실패가 가려짐")
	}
	return problems, nil
}

var secretName = regexp.MustCompile(`secrets\s*\.\s*([a-z0-9_-]+)`)

// readsKey는 section의 본문이 모델 키를 읽을 수 있는지 본다.
// secrets.이름이 아닌 참조(대괄호, toJSON(secrets), secrets: inherit)는 어떤 비밀값인지 알 수 없어 읽는 것으로 본다.
func readsKey(text string) bool {
	rest := secretName.ReplaceAllStringFunc(text, func(ref string) string {
		if secretName.FindStringSubmatch(ref)[1] == "eval_model_api_key" {
			return ref
		}
		return ""
	})
	return strings.Contains(rest, "eval_model_api_key") || strings.Contains(rest, "secrets")
}

// checkOtherWorkflows는 eval.yml 밖에서 모델 키를 읽을 수 있는 job을 찾는다.
func checkOtherWorkflows(dir string) (problems []string, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		file := entry.Name()
		if ext := filepath.Ext(file); file == filepath.Base(workflowFile) || ext != ".yml" && ext != ".yaml" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			return nil, err
		}
		var w map[string]any
		if err := yaml.Load(data, &w); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		parts, err := sections(w)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		for _, part := range parts {
			if readsKey(part.text) {
				problems = append(problems, file+"의 "+part.name+"가 모델 키를 읽을 수 있음")
			}
		}
	}
	slices.Sort(problems)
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
		{"PR job에 대문자 SECRETS", "      - name: example\n", "      - name: example\n        env: {KEY: \"${{ SECRETS.EVAL_MODEL_API_KEY }}\"}\n", "eval에 비밀값"},
		{"live의 조건 삭제", "    if: github.event_name != 'pull_request'\n", "", "live에 비밀값"},
		{"모든 job에 키", "jobs:\n", "env: {KEY: \"${{ secrets.EVAL_MODEL_API_KEY }}\"}\njobs:\n", "(공통)에 비밀값"},
		{"pipefail 없음", "shell: bash", "shell: sh", "pipefail"},
		{"PR 단계의 continue-on-error", "      - name: example\n", "      - name: example\n        continue-on-error: true\n", "eval의 continue-on-error"},
		{"job의 continue-on-error", "    if: github.event_name == 'pull_request'\n", "    if: github.event_name == 'pull_request'\n    continue-on-error: true\n", "eval의 continue-on-error"},
		{"식으로 적은 continue-on-error", "      - name: changed definitions\n", "      - name: changed definitions\n        continue-on-error: ${{ github.actor != '' }}\n", "eval의 continue-on-error"},
		{"live의 continue-on-error", "      - name: all definitions\n", "      - name: all definitions\n        continue-on-error: true\n", "live의 continue-on-error"},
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

// 새 job은 파일 끝, 곧 live 뒤에 붙인다. 위 사례의 치환이 첫 번째로 찾는 자리를 바꾸지 않는다.
func TestOnlyLiveReadsKey(t *testing.T) {
	data, err := os.ReadFile(workflowFile)
	if err != nil {
		t.Fatal(err)
	}
	const condition = "    if: github.event_name != 'pull_request'\n"
	step := func(value string) string {
		return condition + "    steps:\n      - run: go test ./...\n        env: {KEY: \"" + value + "\"}\n"
	}
	const want = "live가 아닌 extra가 모델 키를 읽을 수 있음"
	cases := []struct{ name, job, want string }{
		{"키", step("${{ secrets.EVAL_MODEL_API_KEY }}"), want},
		{"대소문자", step("${{ Secrets.Eval_Model_Api_Key }}"), want},
		{"대괄호", step("${{ secrets['EVAL_MODEL_API_KEY'] }}"), want},
		{"전체 비밀값", step("${{ toJSON(secrets) }}"), want},
		{"job env", condition + "    env: {KEY: \"${{ secrets.EVAL_MODEL_API_KEY }}\"}\n    steps: []\n", want},
		{"inherit", condition + "    uses: ./.github/workflows/y.yml\n    secrets: inherit\n", want},
		{"다른 비밀값", step("${{ secrets.OTHER }}"), ""},
		{"비밀값 없음", step("${{ github.token }}"), ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			problems, err := checkWorkflow([]byte(string(data) + "\n  extra:\n" + c.job))
			if got := strings.Join(problems, "\n"); err != nil || got != c.want {
				t.Errorf("%q, %v", got, err)
			}
		})
	}
}

func TestOtherWorkflowsDoNotReadKey(t *testing.T) {
	problems, err := checkOtherWorkflows(workflowDir)
	if err != nil || len(problems) > 0 {
		t.Fatal(problems, err)
	}
	const head = "on: pull_request\n"
	step := func(value string) string {
		return head + "jobs:\n  a:\n    steps:\n      - run: go test ./...\n        env: {KEY: \"" + value + "\"}\n"
	}
	const inA = "x.yml의 a가 모델 키를 읽을 수 있음"
	cases := []struct{ name, file, content, want string }{
		{"키", "x.yml", step("${{ secrets.EVAL_MODEL_API_KEY }}"), inA},
		{"yaml 확장자", "x.yaml", step("${{ secrets.EVAL_MODEL_API_KEY }}"), "x.yaml의 a가 모델 키를 읽을 수 있음"},
		{"대소문자", "x.yml", step("${{ Secrets.Eval_Model_Api_Key }}"), inA},
		{"점 앞뒤 공백", "x.yml", step("${{ secrets . EVAL_MODEL_API_KEY }}"), inA},
		{"대괄호", "x.yml", step("${{ secrets['EVAL_MODEL_API_KEY'] }}"), inA},
		{"조립한 이름", "x.yml", step("${{ secrets[format('EVAL_{0}', 'MODEL_API_KEY')] }}"), inA},
		{"전체 비밀값", "x.yml", step("${{ toJSON(secrets) }}"), inA},
		{"다른 비밀값과 함께", "x.yml", step("${{ secrets.OTHER }}${{ secrets.EVAL_MODEL_API_KEY }}"), inA},
		{"키 이름의 환경 변수", "x.yml", head + "jobs:\n  a:\n    env: {EVAL_MODEL_API_KEY: \"${{ secrets.COPY }}\"}\n", inA},
		{"inherit", "x.yml", head + "jobs:\n  a:\n    uses: ./.github/workflows/y.yml\n    secrets: inherit\n", inA},
		{"공통 env", "x.yml", head + "env: {KEY: \"${{ secrets.EVAL_MODEL_API_KEY }}\"}\njobs:\n  a:\n    steps: []\n", "x.yml의 (공통)가 모델 키를 읽을 수 있음"},
		{"다른 비밀값", "x.yml", step("${{ secrets.EVAL_MODEL_API_KEY_ID }}"), ""},
		{"비밀값 없음", "x.yml", step("${{ github.token }}"), ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, c.file), []byte(c.content), 0o600); err != nil {
				t.Fatal(err)
			}
			problems, err := checkOtherWorkflows(dir)
			if got := strings.Join(problems, "\n"); err != nil || got != c.want {
				t.Errorf("%q, %v", got, err)
			}
		})
	}
	for name, content := range map[string]string{"YAML 오류": "jobs: [", "jobs 없음": head} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "x.yml"), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if problems, err := checkOtherWorkflows(dir); err == nil {
				t.Errorf("읽지 못한 워크플로가 통과함: %q", problems)
			}
		})
	}
}
