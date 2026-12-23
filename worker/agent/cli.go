package agent

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"

	"github.com/bot-loop/bot-runtime/botdef"
)

// cli는 비대화 실행 인자와 출력 해석이다. 프롬프트는 표준 입력으로 넘긴다. 인자는 프로세스 목록에 보이고 길이가 제한된다.
type cli struct {
	args  func(botdef.Model) []string
	parse func(stdout []byte) (string, error)
}

// clis의 키는 bot.v1의 agent.cli 값이다.
// 두 CLI 모두 자체 권한 확인을 끈다. 답할 사람이 없고, 읽기·쓰기·네트워크는 bot-guard 정책이 막는다.
var clis = map[string]cli{
	"claude-code": {claudeArgs, parseClaude},
	"codex":       {codexArgs, parseCodex},
}

func claudeArgs(m botdef.Model) []string {
	args := []string{
		"claude", "--print", "--output-format", "json",
		"--bare", // 작업 디렉터리와 홈의 훅, MCP 서버, CLAUDE.md를 읽지 않는다
		"--no-session-persistence", "--permission-mode", "bypassPermissions", "--model", m.Name,
	}
	if m.ReasoningEffort != "" {
		args = append(args, "--effort", m.ReasoningEffort)
	}
	return args
}

// parseClaude는 결과 JSON 하나를 읽는다. 인증 실패는 subtype이 success이고 is_error만 true다.
func parseClaude(stdout []byte) (string, error) {
	var res struct {
		Type    string  `json:"type"`
		IsError *bool   `json:"is_error"`
		Result  *string `json:"result"`
	}
	if err := json.Unmarshal(stdout, &res); err != nil {
		return "", err
	}
	if res.Type != "result" || res.IsError == nil || *res.IsError || res.Result == nil {
		return "", errors.New("성공한 result가 아님")
	}
	return *res.Result, nil
}

func codexArgs(m botdef.Model) []string {
	args := []string{
		"codex", "exec", "--json", "--ephemeral", "--skip-git-repo-check",
		"--dangerously-bypass-approvals-and-sandbox", "--model", m.Name,
	}
	if m.ReasoningEffort != "" {
		args = append(args, "--config", fmt.Sprintf("model_reasoning_effort=%q", m.ReasoningEffort))
	}
	return append(args, "-")
}

// parseCodex는 JSONL 이벤트에서 마지막 agent_message를 고른다. 재연결도 error 이벤트로 나오므로
// 성공 여부는 마지막 turn 이벤트로 정한다.
func parseCodex(stdout []byte) (string, error) {
	var message *string
	completed := false
	for line := range bytes.Lines(stdout) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var event struct {
			Type string `json:"type"`
			Item struct {
				Type string  `json:"type"`
				Text *string `json:"text"`
			} `json:"item"`
		}
		if err := json.Unmarshal(line, &event); err != nil {
			return "", err
		}
		switch event.Type {
		case "item.completed":
			if event.Item.Type == "agent_message" {
				message = event.Item.Text
			}
		case "turn.completed":
			completed = true
		case "turn.failed":
			completed = false
		}
	}
	if !completed || message == nil {
		return "", errors.New("끝난 turn의 답이 없음")
	}
	return *message, nil
}
