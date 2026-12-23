package agent

import "testing"

func TestParse(t *testing.T) {
	const reconnect = `{"type":"error","message":"Reconnecting... 1/5"}` + "\n"
	const answer = `{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"중간"}}` + "\n" +
		`{"type":"item.completed","item":{"id":"item_2","type":"command_execution","command":"ls","text":"파일"}}` + "\n" +
		`{"type":"item.completed","item":{"id":"item_3","type":"agent_message","text":"마지막"}}` + "\n"
	const done = `{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}` + "\n"
	for name, c := range map[string]struct {
		cli, stdout, want string
		ok                bool
	}{
		"claude 성공":          {"claude-code", `{"type":"result","subtype":"success","is_error":false,"result":"답","usage":{}}`, "답", true},
		"claude 빈 답":         {"claude-code", `{"type":"result","is_error":false,"result":""}`, "", true},
		"claude 오류":          {"claude-code", `{"type":"result","subtype":"success","is_error":true,"result":"Not logged in"}`, "", false},
		"claude result 없음":   {"claude-code", `{"type":"result","subtype":"error_max_turns","is_error":false}`, "", false},
		"claude is_error 없음": {"claude-code", `{"type":"result","result":"답"}`, "", false},
		"claude 다른 종류":       {"claude-code", `{"type":"system","is_error":false,"result":"답"}`, "", false},
		"claude 빈 출력":        {"claude-code", ``, "", false},
		"claude JSON 아님":     {"claude-code", `답`, "", false},
		"codex 성공":           {"codex", reconnect + answer + done, "마지막", true},
		"codex 실패":           {"codex", answer + `{"type":"turn.failed","error":{"message":"x"}}`, "", false},
		"codex 끝난 뒤 실패":      {"codex", answer + done + `{"type":"turn.failed","error":{"message":"x"}}`, "", false},
		"codex 끝나지 않음":       {"codex", answer, "", false},
		"codex 답 없음":         {"codex", done, "", false},
		"codex JSON 아님":      {"codex", answer + "잘린 줄\n" + done, "", false},
	} {
		got, err := clis[c.cli].parse([]byte(c.stdout))
		if got != c.want || (err == nil) != c.ok {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
}
