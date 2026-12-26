package runrecord

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"testing"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/bot-loop/bot-record/record"
)

func TestMerge(t *testing.T) {
	first := jsontext.Value(`{"attrs":{"bot.a":9007199254740993,"bot.same":1},"steps":[{"name":"model"}]}`)
	second := jsontext.Value(`{"attrs":{"bot.b":"x","bot.same":1},"steps":[{"name":"tool"}]}`)
	got, err := Merge(nil, first, jsontext.Value{}, second)
	if err != nil {
		t.Fatal(err)
	}
	r, err := record.DecodeRun(bytes.NewReader(got))
	if err != nil {
		t.Fatal(err)
	}
	if r.Attrs["bot.a"] != int64(9007199254740993) || r.Attrs["bot.b"] != "x" || len(r.Attrs) != 3 ||
		len(r.Steps) != 2 || r.Steps[0].Name != "model" || r.Steps[1].Name != "tool" {
		t.Errorf("합친 기록 %s", got)
	}
	for name, parts := range map[string][]jsontext.Value{
		"다른 값":      {first, jsontext.Value(`{"attrs":{"bot.same":2}}`)},
		"다른 형":      {first, jsontext.Value(`{"attrs":{"bot.same":"1"}}`)},
		"읽을 수 없는 값": {jsontext.Value("runrecord: 오류")},
	} {
		if got, err := Merge(parts...); err == nil {
			t.Errorf("%s: 오류 없이 %s", name, got)
		}
	}
	if got, err := Merge(nil, nil); err != nil || got != nil {
		t.Errorf("합칠 것이 없을 때 %s, %v", got, err)
	}
}

func TestAttrs_Unserializable(t *testing.T) {
	if got, err := Merge(Attrs(record.Span{"bot.x": func() {}})); err == nil {
		t.Errorf("JSON으로 쓸 수 없는 속성이 말없이 빠짐: %s", got)
	}
}

// 앞 활동이 돌려준 기록과 실패한 활동의 오류에 든 기록이 함께 남고, 둘이 어긋나면 기록하지 않고 원래 오류를 원인으로 남긴다.
func TestExecute_MergesFailedRun(t *testing.T) {
	failed := temporal.NewNonRetryableApplicationError("게시 실패", "publish_unknown", nil,
		Partial{Run: Attrs(record.Span{"bot.after": 2})})
	for name, c := range map[string]struct {
		before record.Span
		kind   string
		spans  int
	}{
		"합침": {record.Span{"bot.before": 1}, "publish_unknown", 1},
		"충돌": {record.Span{"bot.after": 1}, ErrType, 0},
	} {
		t.Run(name, func(t *testing.T) {
			env, exporter := environment(t)
			// 실제 실행처럼 활동을 거쳐야 오류 details가 payload로 온다
			env.RegisterActivityWithOptions(func(context.Context) error { return failed }, activity.RegisterOptions{Name: "post"})
			env.ExecuteWorkflow(func(ctx workflow.Context) error {
				return Execute(ctx, sample(), func(ctx workflow.Context) (jsontext.Value, error) {
					ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute})
					return Attrs(c.before), workflow.ExecuteActivity(ctx, "post").Get(ctx, nil)
				})
			})
			err := env.GetWorkflowError()
			if errType(err) != c.kind {
				t.Errorf("워크플로 오류 %v, 기대값 %s", err, c.kind)
			}
			spans := exporter.GetSpans()
			if len(spans) != c.spans {
				t.Fatalf("span %d개, 기대값 %d", len(spans), c.spans)
			}
			if c.spans == 1 {
				got := values(spans[0].Attributes)
				if got["bot.before"] != int64(1) || got["bot.after"] != int64(2) || got[ErrorType] != "publish_unknown" {
					t.Errorf("기록 %v", got)
				}
			} else if !bytes.Contains([]byte(err.Error()), []byte("publish_unknown")) {
				t.Errorf("원래 오류가 남지 않음: %v", err)
			}
		})
	}
}
