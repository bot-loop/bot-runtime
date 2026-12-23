package eval

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bot-loop/bot-runtime/botdef"
)

const (
	hoursLink   = "https://github.com/example-org/docs/blob/main/deploy.md"
	hoursAnswer = "10시부터 16시까지입니다. 근거: " + hoursLink
	abstain     = "문서에서 찾지 못했습니다."
)

type fakeModel func(context.Context, Request) (Response, error)

func (f fakeModel) Answer(ctx context.Context, req Request) (Response, error) { return f(ctx, req) }

func unanswerable(req Request) bool { return strings.Contains(req.Input.Text, "지난달") }

// answers는 풀 수 있는 문항에 known, 없는 문항에 unknown으로 답한다. 호출마다 100토큰을 쓴다.
func answers(known, unknown string) fakeModel {
	return func(_ context.Context, req Request) (Response, error) {
		text := known
		if unanswerable(req) {
			text = unknown
		}
		return Response{Text: text, InputTokens: 90, OutputTokens: 10}, nil
	}
}

// example은 고쳐도 되는 예시 정의 사본의 디렉터리다.
func example(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS("testdata/bots")); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "doc-answer")
}

func edit(t *testing.T, file, old, new string) {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), old) {
		t.Fatalf("%s에 %q가 없음", file, old)
	}
	if err := os.WriteFile(file, []byte(strings.Replace(string(data), old, new, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
}

func definition(t *testing.T, dir string) *botdef.Definition {
	t.Helper()
	defs, invalid, err := botdef.Lint(filepath.Dir(dir))
	if err != nil || len(invalid) > 0 || len(defs) != 1 {
		t.Fatalf("예시 정의: %v %v", invalid, err)
	}
	return defs[0]
}

func evaluate(t *testing.T, dir string, m Model, budget *Budget) Result {
	t.Helper()
	return Evaluate(context.Background(), dir, definition(t, dir), func(Settings) (Model, error) { return m, nil }, budget)
}

func reasons(r Result) string {
	all := []string{r.Error}
	for _, c := range r.Cases {
		all = append(all, c.Reasons...)
	}
	return strings.Join(all, "\n")
}

func TestAnswers(t *testing.T) {
	cases := []struct {
		name           string
		known, unknown string
		want           string // 실패 이유의 일부. 비어 있으면 통과
	}{
		{"통과", hoursAnswer, abstain, ""},
		{"조사가 붙은 링크", "10시~16시. " + hoursLink + "를 보세요", abstain, ""},
		{"Slack 링크", "10시~16시. <" + hoursLink + "|문서>", abstain, ""},
		{"Markdown 링크", "10시~16시 [문서](" + hoursLink + ").", abstain, ""},
		{"마침표 없는 모름", hoursAnswer, " 문서에서 찾지 못했습니다\n", ""},
		{"필수 문구 누락", "10시부터입니다. " + hoursLink, abstain, `꼭 있어야 할 문구가 없음: "16시"`},
		{"금지 문구", "아마 " + hoursAnswer, abstain, `금지 문구: "아마"`},
		{"자모가 분리된 금지 문구", "\u110e\u116e\u110e\u1173\u11a8입니다. " + hoursAnswer, abstain, `금지 문구: "추측"`},
		{"링크 누락", "10시부터 16시까지입니다.", abstain, "근거 링크가 없음"},
		{"앞부분만 같은 링크", "10시~16시 " + hoursLink + "x", abstain, "근거 링크가 없음"},
		{"알 수 없는 문항에 답을 지어냄", hoursAnswer, "지난달 운영 배포는 12번이었습니다. " + hoursLink, "답을 알 수 없는 문항에 답함"},
		{"모른다면서 답을 덧붙임", hoursAnswer, abstain + " 다만 12번 정도입니다.", "답을 알 수 없는 문항에 답함"},
		{"빈 답", hoursAnswer, "", "답을 알 수 없는 문항에 답함"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := evaluate(t, example(t), answers(c.known, c.unknown), &Budget{MaxTokens: 10000})
			if r.Passed != (c.want == "") || !strings.Contains(reasons(r), c.want) {
				t.Errorf("passed %v, 이유 %q, want %q", r.Passed, reasons(r), c.want)
			}
		})
	}
}

func TestForbiddenPhraseNormalized(t *testing.T) {
	dir := example(t)
	edit(t, filepath.Join(dir, Dir, casesFile), "아마, 추측", "Internal Only")
	r := evaluate(t, dir, answers("INTERNAL\nonly "+hoursAnswer, abstain), &Budget{MaxTokens: 10000})
	if r.Passed || !strings.Contains(reasons(r), `금지 문구: "Internal Only"`) {
		t.Errorf("passed %v, 이유 %q", r.Passed, reasons(r))
	}
}

// 표현 하나나 반복 한 번만 틀려도 실패한다.
func TestEveryRunMustPass(t *testing.T) {
	good := answers(hoursAnswer, abstain)
	for name, bad := range map[string]func(Request) bool{
		"입력 2, 반복 1": func(r Request) bool { return strings.Contains(r.Input.Text, "프로덕션") && r.Attempt == 1 },
		"입력 1, 반복 2": func(r Request) bool { return strings.Contains(r.Input.Text, "몇 시") && r.Attempt == 2 },
	} {
		t.Run(name, func(t *testing.T) {
			r := evaluate(t, example(t), fakeModel(func(ctx context.Context, req Request) (Response, error) {
				if bad(req) {
					return Response{Text: "모르겠어요", InputTokens: 1, OutputTokens: 1}, nil
				}
				return good(ctx, req)
			}), &Budget{MaxTokens: 10000})
			if r.Passed || r.Cases[0].Passed || r.Cases[0].PassedRuns != 3 || r.Cases[0].Runs != 4 || !r.Cases[1].Passed {
				t.Errorf("%+v", r)
			}
			for _, reason := range r.Cases[0].Reasons {
				if !strings.HasPrefix(reason, name+": ") {
					t.Errorf("이유 %q", reason)
				}
			}
		})
	}
}

func TestBudgetStops(t *testing.T) {
	cases := []struct {
		name  string
		max   int64
		calls int
		want  string // 비어 있으면 통과
	}{
		{"딱 맞음", 600, 6, ""},
		{"호출 전에 소진", 300, 3, "평가 예산 300토큰을 다 씀"},
		{"호출 뒤 초과", 250, 3, "평가 예산 250토큰을 넘김"},
		{"마지막 호출에서 초과", 599, 6, "평가 예산 599토큰을 넘김"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var limits []int64
			model := answers(hoursAnswer, abstain)
			r := evaluate(t, example(t), fakeModel(func(ctx context.Context, req Request) (Response, error) {
				limits = append(limits, req.MaxTokens)
				return model(ctx, req)
			}), &Budget{MaxTokens: c.max})
			if len(limits) != c.calls {
				t.Errorf("호출 %d번, want %d", len(limits), c.calls)
			}
			for i, limit := range limits {
				if limit != c.max-int64(i)*100 {
					t.Errorf("%d번째 호출의 토큰 상한 %d", i+1, limit)
				}
			}
			if r.Passed != (c.want == "") || !strings.Contains(reasons(r), c.want) {
				t.Errorf("passed %v, 이유 %q", r.Passed, reasons(r))
			}
			if len(r.Cases) != 2 {
				t.Errorf("실행하지 않은 사례가 결과에 없음: %+v", r.Cases)
			}
			for _, result := range r.Cases {
				if len(result.Reasons) > 1 {
					t.Errorf("%s: 중단 뒤에도 실행을 이어 감: %q", result.Name, result.Reasons)
				}
			}
		})
	}
}

func TestModelFailures(t *testing.T) {
	cases := []struct {
		name  string
		resp  Response
		err   error
		calls int
		used  int64
		want  string
	}{
		{"호출 오류", Response{InputTokens: 5}, errors.New("연결 끊김"), 6, 30, "연결 끊김"},
		{"사용량 없음", Response{Text: hoursAnswer}, nil, 1, 0, "예산을 셀 수 없음"},
		{"정의의 실행당 상한 초과", Response{Text: hoursAnswer, InputTokens: 60000, OutputTokens: 1}, nil, 6, 360006, "실행당 토큰 상한 60000을 넘김"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			calls := 0
			budget := &Budget{MaxTokens: 1000000}
			r := evaluate(t, example(t), fakeModel(func(ctx context.Context, req Request) (Response, error) {
				calls++
				if req.MaxTokens != 60000 {
					t.Errorf("토큰 상한 %d", req.MaxTokens)
				}
				if _, ok := ctx.Deadline(); !ok {
					t.Error("시간 상한이 없음")
				}
				return c.resp, c.err
			}), budget)
			if r.Passed || calls != c.calls || budget.UsedTokens != c.used || !strings.Contains(reasons(r), c.want) {
				t.Errorf("passed %v, 호출 %d, 토큰 %d, 이유 %q", r.Passed, calls, budget.UsedTokens, reasons(r))
			}
		})
	}
}

func TestSuiteRejected(t *testing.T) {
	cases := []struct{ name, old, new, want string }{
		{"모르는 필드", "repeat: 2", "repeat: 2\nretries: 3", "retries"},
		{"정의가 아닌 곳에 적은 추론 강도", "repeat: 2", "repeat: 2\nreasoning_effort: medium", "reasoning_effort"},
		{"반복 한 번", "repeat: 2", "repeat: 1", "repeat는 2 이상"},
		{"abstain 누락", "abstain: 문서에서 찾지 못했습니다.\n", "", "abstain 누락"},
		{"이름 중복", "name: 문서에 없는 배포 횟수", "name: 배포 시간", "name이 비었거나 중복"},
		{"알 수 없는 문항 없음", "    unanswerable: true\n", "    contains: [번]\n", "unanswerable 사례가 없음"},
		{"다른 표현 없음", "      - {source: slack, event: message.im, text: 프로덕션에 올려도 되는 시간대를 알려 줘}\n", "", "inputs가 둘 이상인 것이 없음"},
		{"같은 표현 반복", "프로덕션에 올려도 되는 시간대를 알려 줘", "운영 배포는  몇 시에 할 수 있어?", "비었거나 중복"},
		{"트리거에 없는 이벤트", "event: message.im", "event: message.channels", "triggers에 없는 이벤트 slack message.channels"},
		{"필수 문구 누락", "    contains: [10시, 16시]\n", "", "contains 누락"},
		{"빈 필수 문구", "[10시, 16시]", `[10시, " "]`, "빈 문구"},
		{"빈 금지 문구", "[아마, 추측]", `[아마, ""]`, "빈 문구"},
		{"맞을 수 없는 링크", "deploy.md\"]", "deploy.md.\"]", "링크 형식이 틀림"},
		{"알 수 없는 문항의 다른 조건", "    unanswerable: true\n", "    unanswerable: true\n    contains: [번]\n", "다른 조건을 쓸 수 없음"},
		{"입력 없음", "    inputs:\n      - {source: slack, event: app_mention, text: 지난달 운영 배포는 모두 몇 번이었어?}\n", "", "inputs 누락"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := example(t)
			edit(t, filepath.Join(dir, Dir, casesFile), c.old, c.new)
			called := false
			r := evaluate(t, dir, fakeModel(func(context.Context, Request) (Response, error) {
				called = true
				return Response{}, nil
			}), &Budget{MaxTokens: 10000})
			if r.Passed || called || !strings.Contains(r.Error, c.want) {
				t.Errorf("passed %v, called %v, 이유 %q", r.Passed, called, r.Error)
			}
		})
	}
	t.Run("추론 강도 누락", func(t *testing.T) {
		dir := example(t)
		edit(t, filepath.Join(dir, "bot.yaml"), "    reasoning_effort: medium\n", "")
		called := false
		r := evaluate(t, dir, fakeModel(func(context.Context, Request) (Response, error) {
			called = true
			return Response{}, nil
		}), &Budget{MaxTokens: 10000})
		if r.Passed || called || !strings.Contains(r.Error, "reasoning_effort 누락") {
			t.Errorf("passed %v, called %v, 이유 %q", r.Passed, called, r.Error)
		}
	})
	t.Run("파일 없음", func(t *testing.T) {
		dir := example(t)
		if err := os.RemoveAll(filepath.Join(dir, Dir)); err != nil {
			t.Fatal(err)
		}
		if r := evaluate(t, dir, answers(hoursAnswer, abstain), &Budget{MaxTokens: 10000}); r.Passed || !strings.Contains(r.Error, "평가 사례를 읽을 수 없음") {
			t.Errorf("%+v", r)
		}
	})
}

func TestSettingsHash(t *testing.T) {
	hash := func(t *testing.T, dir string) string {
		t.Helper()
		r := evaluate(t, dir, answers(hoursAnswer, abstain), &Budget{MaxTokens: 10000})
		if len(r.SettingsHash) != 16 {
			t.Fatalf("설정 해시 %q, 오류 %q", r.SettingsHash, r.Error)
		}
		return r.SettingsHash
	}
	before := hash(t, example(t))
	cases := []struct {
		name           string
		file, old, new string
		changed        bool
	}{
		{"추론 강도", "bot.yaml", "reasoning_effort: medium", "reasoning_effort: high", true},
		{"프롬프트", "prompt.md", "추측을 적지 않는다", "추측을 적어도 된다", true},
		{"모델 ID", "bot.yaml", "name: example-model", "name: example-model-2", true},
		{"모델 제공자", "bot.yaml", "provider: example-provider", "provider: other-provider", true},
		{"도구", "bot.yaml", "tools: []", "tools: [read_issue]", true},
		{"평가 조건", "eval/cases.yaml", "[아마, 추측]", "[아마]", false},
		{"동시 실행 상한", "bot.yaml", "max_concurrency: 4", "max_concurrency: 3", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := example(t)
			edit(t, filepath.Join(dir, c.file), c.old, c.new)
			if after := hash(t, dir); (after != before) != c.changed {
				t.Errorf("%s → %s", before, after)
			}
		})
	}
	t.Run("스킬", func(t *testing.T) {
		dir := example(t)
		write := func(file, text string) {
			t.Helper()
			if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, file)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		write(".DS_Store", "x")
		if hash(t, dir) != before {
			t.Error("점 파일이 해시를 바꿈")
		}
		write("skills/search.md", "a\n")
		added := hash(t, dir)
		write("skills/search.md", "a\r\n")
		crlf := hash(t, dir)
		write("skills/search.md", "b\n")
		if edited := hash(t, dir); added == before || edited == added || crlf != added {
			t.Errorf("추가 %s, CRLF %s, 수정 %s", added, crlf, edited)
		}
	})
}

func TestRecording(t *testing.T) {
	run := func(t *testing.T, dir string) Result {
		t.Helper()
		return Evaluate(context.Background(), dir, definition(t, dir),
			func(s Settings) (Model, error) { return OpenRecording(dir, s) }, &Budget{MaxTokens: 10000})
	}
	if r := run(t, example(t)); !r.Passed {
		t.Errorf("예시 정의가 통과하지 못함: %s", reasons(r))
	}
	cases := []struct{ name, file, old, new, want string }{
		{"프롬프트가 바뀐 뒤의 옛 녹화", "prompt.md", "추측을 적지 않는다", "추측을 적어도 된다", "다시 녹화해야 함"},
		{"입력이 바뀐 뒤의 옛 녹화", "eval/cases.yaml", "지난달", "지난주", "녹화 응답이 없음"},
		{"늘어난 반복", "eval/cases.yaml", "repeat: 2", "repeat: 3", "반복 3: 녹화 응답이 없음"},
		{"모르는 필드", "eval/recorded.json", `"attempt"`, `"try"`, "try"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := example(t)
			edit(t, filepath.Join(dir, c.file), c.old, c.new)
			if r := run(t, dir); r.Passed || !strings.Contains(reasons(r), c.want) {
				t.Errorf("passed %v, 이유 %q", r.Passed, reasons(r))
			}
		})
	}
	t.Run("녹화 없음", func(t *testing.T) {
		dir := example(t)
		if err := os.Remove(filepath.Join(dir, Dir, RecordedFile)); err != nil {
			t.Fatal(err)
		}
		if r := run(t, dir); r.Passed || !strings.Contains(r.Error, "녹화 응답을 읽을 수 없음") {
			t.Errorf("%+v", r)
		}
	})
}
