// Package example은 새 처리기를 만들 때 보고 따라 하는 예제다. 정의는 bots/에 있다.
package example

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"

	"github.com/bot-loop/bot-runtime/handler"
	"github.com/bot-loop/bot-runtime/task"
)

// PRSize는 pull_request 이벤트를 받아 그 PR에 바뀐 파일과 줄 수를 적는다.
type PRSize struct{}

// Handle은 handler.Handler다.
func (PRSize) Handle(_ context.Context, t task.Task) (task.Output, []handler.ProposedAction, error) {
	if t.Input == nil {
		return task.Output{}, nil, errors.New("이벤트 없이 시작한 실행")
	}
	var event struct {
		PullRequest *struct {
			Files     int `json:"changed_files"`
			Additions int `json:"additions"`
			Deletions int `json:"deletions"`
		} `json:"pull_request"`
	}
	if err := json.Unmarshal(t.Input.Body, &event); err != nil {
		return task.Output{}, nil, err
	}
	pr := event.PullRequest
	if pr == nil {
		return task.Output{}, nil, errors.New("본문에 pull_request가 없음")
	}
	out, err := t.NewOutput(task.Result{
		Body: fmt.Sprintf("바뀐 파일 %d개, 추가 %d줄, 삭제 %d줄", pr.Files, pr.Additions, pr.Deletions),
	})
	return out, nil, err
}
