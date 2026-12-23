package schema

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
)

// ViolationError는 문서가 스키마에 맞지 않을 때의 오류다.
type ViolationError struct {
	Reason string   // 위반한 값의 일부가 들어갈 수 있다
	Places []string // 어긴 자리와 키워드. 값은 없다. 예: "/act_chain/1 pattern"
}

func (e *ViolationError) Error() string { return "schema: 위반: " + e.Reason }

// Compile은 내장 스키마 하나를 컴파일한다.
func Compile(text string) (*jsonschema.Schema, error) {
	const url = "https://github.com/bot-loop/bot-runtime/schema/embedded.json"
	doc, err := jsonschema.UnmarshalJSON(strings.NewReader(text))
	if err != nil {
		return nil, fmt.Errorf("schema: 내장 스키마 읽기: %w", err)
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource(url, doc); err != nil {
		return nil, fmt.Errorf("schema: 내장 스키마 등록: %w", err)
	}
	s, err := c.Compile(url)
	if err != nil {
		return nil, fmt.Errorf("schema: 내장 스키마 컴파일: %w", err)
	}
	return s, nil
}

// Validate는 JSON 문서를 검사한다. 위반이면 *ViolationError다.
func Validate(s *jsonschema.Schema, data []byte) error {
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("schema: 검사할 문서 읽기: %w", err)
	}
	if err := s.Validate(doc); err != nil {
		var verr *jsonschema.ValidationError
		if !errors.As(err, &verr) {
			return fmt.Errorf("schema: 스키마 검사: %w", err)
		}
		reasons, places := violations(verr)
		return &ViolationError{Reason: strings.Join(reasons, ", "), Places: places}
	}
	return nil
}

func violations(e *jsonschema.ValidationError) (reasons, places []string) {
	if len(e.Causes) == 0 {
		path := "/" + strings.Join(e.InstanceLocation, "/")
		reason := e.ErrorKind.LocalizedString(message.NewPrinter(language.English))
		return []string{path + " " + reason}, []string{strings.Join(append([]string{path}, e.ErrorKind.KeywordPath()...), " ")}
	}
	for _, cause := range e.Causes {
		r, p := violations(cause)
		reasons, places = append(reasons, r...), append(places, p...)
	}
	return reasons, places
}
