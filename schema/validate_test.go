package schema

import (
	"errors"
	"slices"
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

func TestValidate_PlacesWithoutValues(t *testing.T) {
	s, err := Compile(`{"required": ["b"], "properties": {"a": {"items": {"pattern": "^x$"}}, "c": false}}`)
	if err != nil {
		t.Fatal(err)
	}
	var violation *ViolationError
	if err := Validate(s, []byte(`{"a": ["x", "secret"], "c": 1}`)); !errors.As(err, &violation) {
		t.Fatalf("오류 %v, 기대값은 *ViolationError", err)
	}
	slices.Sort(violation.Places)
	if want := []string{"/ required", "/a/1 pattern", "/c"}; !slices.Equal(violation.Places, want) {
		t.Errorf("Places %q, 기대값 %q", violation.Places, want)
	}
}
