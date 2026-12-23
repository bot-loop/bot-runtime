package eval

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bot-loop/bot-record/record"
	"github.com/bot-loop/bot-runtime/botdef"
)

// 운영 실행은 평가 결과를 모른 채 정의에서 설정을 읽는다. 그 기록의 해시가 평가의 해시와 같아야 한다.
func TestRunConfigHashMatchesEvaluation(t *testing.T) {
	hashes := map[string]string{} // 해시 → 추론 강도
	for _, effort := range []string{"medium", "high"} {
		dir := example(t)
		edit(t, filepath.Join(dir, "bot.yaml"), "reasoning_effort: medium", "reasoning_effort: "+effort)
		evaluated := evaluate(t, dir, answers(hoursAnswer, abstain), &Budget{MaxTokens: 10000})
		if !evaluated.Passed {
			t.Fatalf("%s: %q", effort, reasons(evaluated))
		}

		def := definition(t, dir)
		settings, err := LoadSettings(dir, def)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
		run := record.Run{Start: start, End: start.Add(time.Second), Attrs: record.Span{
			record.BotID:           def.ID,
			record.BotVersion:      evaluated.Version,
			record.Trigger:         "human",
			record.TaskKey:         "task-1",
			record.ExecutionStatus: "success",
			record.DataScope:       def.DataScope,
		}}
		if err := settings.RecordHash(run.Attrs); err != nil {
			t.Fatal(err)
		}
		if err := run.Validate(nil); err != nil {
			t.Errorf("%s: %v", effort, err)
		}
		if got := run.Attrs[record.ConfigHash]; got != evaluated.SettingsHash {
			t.Errorf("%s: 실행 기록 %v, 평가 %s", effort, got, evaluated.SettingsHash)
		}
		if other, ok := hashes[evaluated.SettingsHash]; ok {
			t.Errorf("추론 강도 %s와 %s의 해시가 같음", other, effort)
		}
		hashes[evaluated.SettingsHash] = effort
	}
}

// 값은 bot-record docs/design/correction-and-config-hash.md의 검산 값이다.
func TestHashMatchesBotRecord(t *testing.T) {
	s := Settings{Provider: "p", Model: "m", ReasoningEffort: "low", Prompt: "<a>\n", Skills: map[string]string{}, Tools: []string{"t"}}
	if got, err := s.Hash(); err != nil || got != "0982088324baa39a" {
		t.Errorf("%s %v", got, err)
	}
}

func TestLoadSettingsRejectsOtherKinds(t *testing.T) {
	defs, invalid, err := botdef.Lint("../examples/bots")
	if err != nil || len(invalid) > 0 {
		t.Fatal(invalid, err)
	}
	rejected := 0
	for _, def := range defs {
		if def.Kind == "declarative" {
			continue
		}
		rejected++
		if s, err := LoadSettings(filepath.Join("../examples/bots", def.ID), def); err == nil || !strings.Contains(err.Error(), "선언형이 아닌 정의") {
			t.Errorf("%s: %+v, %v", def.ID, s, err)
		}
	}
	if rejected != 2 {
		t.Errorf("선언형이 아닌 예시 %d개, 2개여야 함", rejected)
	}
}
