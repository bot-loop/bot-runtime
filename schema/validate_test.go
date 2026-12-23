package schema

import (
	"errors"
	"testing"
)

func TestCompile_BrokenSchema(t *testing.T) {
	for name, text := range map[string]string{
		"깨진 JSON": EventV1[:100], "잘못된 스키마": `{"type": 1}`,
	} {
		var violation *ViolationError
		if _, err := Compile(text); err == nil || errors.As(err, &violation) {
			t.Errorf("%s: 오류 %v, 기대값은 *ViolationError가 아닌 오류", name, err)
		}
	}
}
