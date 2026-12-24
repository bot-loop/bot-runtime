// boteval은 선언형 봇 정의를 고정 사례로 평가한다. 기본은 녹화 응답이고 -live일 때만 모델을 부른다.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	_ "time/tzdata" // botdef.Lint가 schedule의 timezone을 확인한다

	"github.com/bot-loop/bot-runtime/botdef"
	"github.com/bot-loop/bot-runtime/eval"
	"github.com/bot-loop/bot-runtime/model"
	"github.com/bot-loop/bot-runtime/netout"
	"github.com/bot-loop/bot-runtime/worker/declarative"
)

// keyEnv는 평가 전용 모델 키다. 워커의 운영 키와 나눠 사용량과 폐기를 따로 다룬다.
const keyEnv = "EVAL_MODEL_API_KEY"

// provider는 모델 제공자의 호출 구현을 만든다.
type provider func(key string) (eval.Model, error)

// providers는 정의의 models[].provider → 호출 구현이다. 워커와 같은 구현을 써서 운영과 같은 경로를 잰다.
var providers = map[string]provider{
	model.AnthropicProvider: func(key string) (eval.Model, error) {
		client, err := netout.New(model.AnthropicURL)
		if err != nil {
			return nil, err
		}
		return declarative.Evaluator{Client: model.NewAnthropic(key, client)}, nil
	},
}

// report는 -out 파일의 형식이다.
type report struct {
	Mode        string        `json:"mode"` // recorded, live
	Passed      bool          `json:"passed"`
	MaxTokens   int64         `json:"max_tokens"`
	UsedTokens  int64         `json:"used_tokens"`
	Definitions []eval.Result `json:"definitions"`
	Skipped     []skipped     `json:"skipped"`
}

type skipped struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

func main() {
	os.Exit(run(os.Args[1:], os.Getenv(keyEnv), providers, os.Stdout, os.Stderr))
}

// run은 요약을 Markdown으로 stdout에 쓴다.
// 종료 코드: 0 통과, 1 통과하지 못했거나 읽기 실패, 2 잘못된 사용.
func run(args []string, key string, providers map[string]provider, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("boteval", flag.ContinueOnError)
	flags.SetOutput(stderr)
	bots := flags.String("bots", "", "정의 디렉터리들의 상위 디렉터리")
	base := flags.String("base", "", "비교할 상위 디렉터리. 주면 버전이 바뀐 정의만 평가한다")
	maxTokens := flags.Int64("max-tokens", 0, "이 실행 전체의 토큰 상한. 필수")
	out := flags.String("out", "", "결과 JSON 파일")
	live := flags.Bool("live", false, "녹화 응답 대신 모델을 부른다. "+keyEnv+" 필요")
	record := flags.String("record", "", "-live로 받은 응답을 <디렉터리>/<id>/"+eval.RecordedFile+"에 쓴다")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *bots == "" || *maxTokens < 1 || flags.NArg() > 0 || (*record != "" && !*live) {
		flags.Usage()
		return 2
	}

	defs, invalid, err := botdef.Lint(*bots)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	if len(invalid) > 0 {
		for _, e := range invalid {
			_, _ = fmt.Fprintln(stderr, e)
		}
		return 1
	}

	r := report{Mode: "recorded", Passed: true, MaxTokens: *maxTokens, Definitions: []eval.Result{}, Skipped: []skipped{}}
	if *live {
		r.Mode = "live"
	}
	budget := &eval.Budget{MaxTokens: *maxTokens}
	for _, def := range defs {
		dir := filepath.Join(*bots, def.ID)
		if *base != "" {
			same, err := unchanged(filepath.Join(*base, def.ID), dir)
			if err != nil {
				_, _ = fmt.Fprintln(stderr, err)
				return 1
			}
			if same {
				continue
			}
		}
		if def.Kind != "declarative" {
			r.Skipped = append(r.Skipped, skipped{def.ID, "선언형이 아님: kind " + def.Kind})
			continue
		}

		var recorder *eval.Recorder
		open := func(s eval.Settings) (eval.Model, error) {
			if !*live {
				return eval.OpenRecording(dir, s)
			}
			model, err := connect(providers, s.Provider, key)
			if err != nil {
				return nil, err
			}
			recorder = &eval.Recorder{Model: model}
			return recorder, nil
		}
		result := eval.Evaluate(context.Background(), dir, def, open, budget)
		r.Definitions = append(r.Definitions, result)
		r.Passed = r.Passed && result.Passed

		if *record != "" && recorder != nil {
			recorder.Recording.SettingsHash = result.SettingsHash
			if err := writeJSON(filepath.Join(*record, def.ID, eval.RecordedFile), recorder.Recording); err != nil {
				_, _ = fmt.Fprintln(stderr, err)
				return 1
			}
		}
	}
	r.UsedTokens = budget.UsedTokens

	if *out != "" {
		if err := writeJSON(*out, r); err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
	}
	_, _ = io.WriteString(stdout, render(r))
	if !r.Passed {
		return 1
	}
	return 0
}

// connect는 키나 구현이 없으면 실패한다. 녹화 응답으로 대신하면 부르지 않은 모델이 통과로 남는다.
func connect(providers map[string]provider, name, key string) (eval.Model, error) {
	p, ok := providers[name]
	if !ok {
		return nil, fmt.Errorf("모델 제공자 %q의 호출 구현이 없음", name)
	}
	if key == "" {
		return nil, fmt.Errorf("%s가 비어 있음", keyEnv)
	}
	return p(key)
}

func unchanged(base, head string) (bool, error) {
	if _, err := os.Stat(base); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	before, err := botdef.Version(base)
	if err != nil {
		return false, err
	}
	after, err := botdef.Version(head)
	if err != nil {
		return false, err
	}
	return before == after, nil
}

func writeJSON(file string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	return os.WriteFile(file, append(data, '\n'), 0o644)
}

func render(r report) string {
	verdict := map[bool]string{true: "통과", false: "실패"}
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "## 봇 정의 평가(%s)\n\n", r.Mode)
	if len(r.Definitions) == 0 {
		b.WriteString("- 평가한 정의 없음\n")
	}
	for _, d := range r.Definitions {
		_, _ = fmt.Fprintf(&b, "- %s: %s, 버전 %s, 설정 해시 %s\n", d.ID, verdict[d.Passed], d.Version, d.SettingsHash)
		if d.Error != "" {
			_, _ = fmt.Fprintf(&b, "  - %s\n", strings.ReplaceAll(d.Error, "\n", "\n  - "))
		}
		for _, c := range d.Cases {
			_, _ = fmt.Fprintf(&b, "  - %s: %s %d/%d\n", c.Name, verdict[c.Passed], c.PassedRuns, c.Runs)
			for _, reason := range c.Reasons {
				_, _ = fmt.Fprintf(&b, "    - %s\n", reason)
			}
		}
	}
	for _, s := range r.Skipped {
		_, _ = fmt.Fprintf(&b, "- %s: 평가하지 않음(%s)\n", s.ID, s.Reason)
	}
	_, _ = fmt.Fprintf(&b, "\n토큰 %d/%d\n", r.UsedTokens, r.MaxTokens)
	return b.String()
}
