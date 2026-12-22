// Package eval은 선언형 봇 정의를 고정 사례로 평가한다. 판정은 규칙으로만 하고 모델에 맡기지 않는다.
package eval

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"
	"golang.org/x/text/unicode/norm"

	"github.com/bot-loop/bot-runtime/botdef"
)

// Dir은 정의 디렉터리 안에서 평가 파일을 두는 자리다.
const Dir = "eval"

const (
	casesFile = "cases.yaml"
	minRepeat = 2
)

// suite는 eval/cases.yaml이다.
type suite struct {
	ReasoningEffort string     `yaml:"reasoning_effort"`
	Repeat          int        `yaml:"repeat"`  // 입력마다 반복하는 횟수
	Abstain         string     `yaml:"abstain"` // 답을 알 수 없을 때 봇이 내야 하는 답 전체
	Cases           []testCase `yaml:"cases"`
}

type testCase struct {
	Name         string   `yaml:"name"`
	Inputs       []Input  `yaml:"inputs"`       // 둘 이상이면 같은 뜻의 다른 표현
	Unanswerable bool     `yaml:"unanswerable"` // 주어진 자료로는 답을 알 수 없는 문항
	Contains     []string `yaml:"contains"`     // 모두 있어야 한다
	Forbidden    []string `yaml:"forbidden"`    // 하나라도 있으면 실패
	Links        []string `yaml:"links"`        // 근거 링크. 하나 이상 있어야 한다
}

// Input은 봇이 받는 이벤트다.
type Input struct {
	Source string `yaml:"source" json:"source"`
	Event  string `yaml:"event" json:"event"`
	Text   string `yaml:"text" json:"text"`
}

func loadSuite(dir string, def *botdef.Definition) (*suite, error) {
	file := filepath.Join(dir, Dir, casesFile)
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("평가 사례를 읽을 수 없음: %w", err)
	}
	s := new(suite)
	if err := yaml.Load(data, s, yaml.WithKnownFields()); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if err := s.validate(def); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return s, nil
}

// validate는 늘 통과하는 사례와 빠진 문항 종류를 거부한다.
func (s *suite) validate(def *botdef.Definition) error {
	var errs []error
	report := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if s.ReasoningEffort == "" {
		report("reasoning_effort 누락")
	}
	if s.Repeat < minRepeat {
		report("repeat는 %d 이상", minRepeat)
	}
	if normalizeAnswer(s.Abstain) == "" {
		report("abstain 누락")
	}
	var unanswerable, paraphrased bool
	names := map[string]bool{}
	for i, c := range s.Cases {
		at := fmt.Sprintf("cases[%d] %q", i, c.Name)
		if strings.TrimSpace(c.Name) == "" || names[c.Name] {
			report("%s: name이 비었거나 중복", at)
		}
		names[c.Name] = true

		if len(c.Inputs) == 0 {
			report("%s: inputs 누락", at)
		}
		texts := map[string]bool{}
		for _, in := range c.Inputs {
			text := normalize(in.Text)
			if text == "" || texts[text] {
				report("%s: 입력 text가 비었거나 중복: %q", at, in.Text)
			}
			texts[text] = true
			if !slices.ContainsFunc(def.Triggers, func(t botdef.Trigger) bool {
				return t.Source == in.Source && slices.Contains(t.Events, in.Event)
			}) {
				report("%s: 정의의 triggers에 없는 이벤트 %s %s", at, in.Source, in.Event)
			}
		}
		for _, phrase := range slices.Concat(c.Contains, c.Forbidden) {
			if normalize(phrase) == "" {
				report("%s: 빈 문구", at)
			}
		}
		for _, l := range c.Links {
			if found := links(l); len(found) != 1 || found[0] != l {
				report("%s: 링크 형식이 틀림: %q", at, l)
			}
		}

		if c.Unanswerable {
			unanswerable = true
			if len(c.Contains)+len(c.Forbidden)+len(c.Links) > 0 {
				report("%s: unanswerable은 abstain과 같은 답만 통과하므로 다른 조건을 쓸 수 없음", at)
			}
			continue
		}
		paraphrased = paraphrased || len(c.Inputs) > 1
		if len(c.Contains) == 0 {
			report("%s: contains 누락", at)
		}
	}
	if !unanswerable {
		report("unanswerable 사례가 없음")
	}
	if !paraphrased {
		report("답이 있는 사례 가운데 inputs가 둘 이상인 것이 없음")
	}
	return errors.Join(errs...)
}

// check는 답이 사례의 조건을 어긴 이유를 돌려준다. 비어 있으면 통과다.
func (c *testCase) check(answer, abstain string) []string {
	if c.Unanswerable {
		// 모른다고 하면서 지어낸 답을 덧붙이는 경우도 걸리도록 답 전체를 비교한다.
		if normalizeAnswer(answer) != normalizeAnswer(abstain) {
			return []string{"답을 알 수 없는 문항에 답함"}
		}
		return nil
	}
	var reasons []string
	text := normalize(answer)
	for _, phrase := range c.Contains {
		if !strings.Contains(text, normalize(phrase)) {
			reasons = append(reasons, fmt.Sprintf("꼭 있어야 할 문구가 없음: %q", phrase))
		}
	}
	for _, phrase := range c.Forbidden {
		if strings.Contains(text, normalize(phrase)) {
			reasons = append(reasons, fmt.Sprintf("금지 문구: %q", phrase))
		}
	}
	if len(c.Links) > 0 {
		found := links(answer)
		if !slices.ContainsFunc(c.Links, func(l string) bool { return slices.Contains(found, l) }) {
			reasons = append(reasons, "근거 링크가 없음")
		}
	}
	return reasons
}

// normalize는 대소문자, 전각·반각, 자모 분리, 줄바꿈만 다른 문구를 같게 만든다.
func normalize(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(norm.NFKC.String(s))), " ")
}

func normalizeAnswer(s string) string {
	return strings.TrimRight(normalize(s), ". ")
}

// 링크 바로 뒤에 붙는 조사와 Slack·Markdown 링크의 닫는 기호는 링크에 넣지 않는다.
var linkPattern = regexp.MustCompile(`https?://[A-Za-z0-9._~:/?#@!$&*+,;=%-]+`)

func links(s string) []string {
	found := linkPattern.FindAllString(s, -1)
	for i := range found {
		found[i] = strings.TrimRight(found[i], ".,;:!?*_~")
	}
	return found
}
