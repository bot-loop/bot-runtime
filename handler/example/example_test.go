package example

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/bot-loop/bot-runtime/task"
)

func TestPRSize(t *testing.T) {
	job := task.Task{
		TaskID: "pr-size:github:d-1", BotID: "pr-size", BotVersion: "0123456789abcdef",
		Input: &task.Input{BodyRole: "data", BodyOrigin: "github_webhook",
			Body: jsontext.Value(`{"pull_request":{"changed_files":3,"additions":120,"deletions":4}}`)},
	}
	out, proposals, err := PRSize{}.Handle(t.Context(), job)
	if err != nil || proposals != nil {
		t.Fatalf("제안 %v, 오류 %v", proposals, err)
	}
	if want := "바뀐 파일 3개, 추가 120줄, 삭제 4줄"; out.Body != want {
		t.Errorf("%q, 기대값 %q", out.Body, want)
	}

	job.Input.Body = jsontext.Value(`{"issue":{"number":1}}`)
	if out, _, err := (PRSize{}).Handle(t.Context(), job); err == nil {
		t.Errorf("PR이 없는 이벤트로 %q를 냄", out.Body)
	}
	job.Input = nil
	if out, _, err := (PRSize{}).Handle(t.Context(), job); err == nil {
		t.Errorf("이벤트 없이 %q를 냄", out.Body)
	}
}
