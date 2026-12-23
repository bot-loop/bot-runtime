package task

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/converter"

	"github.com/bot-loop/bot-runtime/schema"
)

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// document는 숫자를 적힌 그대로 비교할 수 있게 json.Number로 읽는다.
func document(t *testing.T, data []byte) map[string]any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func marshal(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func sameDocument(t *testing.T, got, want []byte) {
	t.Helper()
	if !reflect.DeepEqual(document(t, got), document(t, want)) {
		t.Errorf("문서가 다름\n결과: %s\n기대: %s", got, want)
	}
}

// decode는 Temporal 기본 변환기로 읽는다. 변환기는 *InvalidError를 문구로만 남기므로 오류 종류는 json.Unmarshal로 본다.
func decode(data []byte, v any) error {
	return converter.GetDefaultDataConverter().FromPayload(&commonpb.Payload{
		Metadata: map[string][]byte{converter.MetadataEncoding: []byte(converter.MetadataEncodingJSON)},
		Data:     data,
	}, v)
}

// throughTemporal은 Temporal 기본 변환기로 쓴 페이로드를 다시 읽는다.
func throughTemporal[T any](t *testing.T, v T) T {
	t.Helper()
	payload, err := converter.GetDefaultDataConverter().ToPayload(v)
	if err != nil {
		t.Fatal(err)
	}
	var got T
	if err := converter.GetDefaultDataConverter().FromPayload(payload, &got); err != nil {
		t.Fatal(err)
	}
	return got
}

func readTask(t *testing.T, name string) Task {
	t.Helper()
	var v Task
	if err := decode(readFile(t, "testdata/"+name), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

type operation struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value"`
}

type caseFile struct {
	Required map[string][]string `json:"required"`
	Schema   []struct {
		Name  string      `json:"name"`
		Base  string      `json:"base"`
		Patch []operation `json:"patch"`
		Valid *bool       `json:"valid"`
	} `json:"schema"`
	Match []struct {
		Name     string      `json:"name"`
		Task     string      `json:"task"`
		Output   string      `json:"output"`
		Patch    []operation `json:"patch"`
		Mismatch *string     `json:"mismatch"`
	} `json:"match"`
	Approval []struct {
		Name              string   `json:"name"`
		Origins           []string `json:"origins"`
		Action            string   `json:"action"`
		ActionTypeVersion string   `json:"action_type_version"`
		Approvers         []string `json:"approvers"`
		Result            string   `json:"result"`
	} `json:"approval"`
}

func readCases(t *testing.T) caseFile {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(readFile(t, "testdata/cases.json")))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	var c caseFile
	if err := dec.Decode(&c); err != nil {
		t.Fatal(err)
	}
	if len(c.Required) == 0 || len(c.Schema) == 0 || len(c.Match) == 0 || len(c.Approval) == 0 {
		t.Fatal("cases.json에 빈 목록이 있음")
	}
	return c
}

// apply는 testdata의 파일에 RFC 6902의 add와 remove를 적용한다. 경로는 객체 필드만 가리킨다.
func apply(t *testing.T, file string, patch []operation) []byte {
	t.Helper()
	doc := document(t, readFile(t, "testdata/"+file))
	for _, op := range patch {
		tokens := strings.Split(op.Path, "/")[1:]
		parent := doc
		for _, token := range tokens[:len(tokens)-1] {
			next, ok := parent[token].(map[string]any)
			if !ok {
				t.Fatalf("%s: %s의 부모가 객체가 아님", file, op.Path)
			}
			parent = next
		}
		last := tokens[len(tokens)-1]
		switch op.Op {
		case "add":
			parent[last] = op.Value
		case "remove":
			if _, ok := parent[last]; !ok {
				t.Fatalf("%s: 지울 필드 %s가 없음", file, op.Path)
			}
			delete(parent, last)
		default:
			t.Fatalf("모르는 연산 %q", op.Op)
		}
	}
	return marshal(t, doc)
}

// check는 파일 이름에 맞는 스키마의 판정과 읽기의 판정이 같은지 보고 그 오류를 돌려준다.
func check(t *testing.T, file string, data []byte) error {
	t.Helper()
	c, name, v := taskV1, "task.v1", any(new(Task))
	if strings.HasSuffix(file, ".output.json") {
		c, name, v = outputV1, "output.v1", new(Output)
	}
	s, err := c.compiled()
	if err != nil {
		t.Fatal(err)
	}
	bySchema, byRead := schema.Validate(s, data), json.Unmarshal(data, v)
	if (bySchema == nil) != (byRead == nil) {
		t.Fatalf("스키마의 판정 %v, 읽기의 판정 %v", bySchema, byRead)
	}
	var violation *schema.ViolationError
	if bySchema != nil && !errors.As(bySchema, &violation) {
		t.Fatalf("스키마 검사 오류 %v, 기대값은 *schema.ViolationError", bySchema)
	}
	var invalid *InvalidError
	if byRead != nil && (!errors.As(byRead, &invalid) || invalid.Schema != name) {
		t.Fatalf("읽기 오류 %v, 기대값은 %s의 *InvalidError", byRead, name)
	}
	return byRead
}

func goldenFiles(t *testing.T) []string {
	t.Helper()
	var files []string
	for _, pattern := range []string{"*.task.json", "*.output.json"} {
		found, err := filepath.Glob("testdata/" + pattern)
		if err != nil || len(found) == 0 {
			t.Fatalf("%s: 골든 파일이 없음 (%v)", pattern, err)
		}
		for _, path := range found {
			files = append(files, filepath.Base(path))
		}
	}
	return files
}

// pointers는 문서의 객체 필드를 모두 JSON Pointer로 돌려준다.
func pointers(doc map[string]any, prefix string) []string {
	var all []string
	for key, value := range doc {
		path := prefix + "/" + key
		all = append(all, path)
		if child, ok := value.(map[string]any); ok {
			all = append(all, pointers(child, path)...)
		}
	}
	return all
}

func TestSchema_RequiredFields(t *testing.T) {
	required := readCases(t).Required
	files := goldenFiles(t)
	if got := slices.Sorted(maps.Keys(required)); !slices.Equal(got, slices.Sorted(slices.Values(files))) {
		t.Errorf("required의 파일 %q, 골든 파일 %q", got, files)
	}
	for _, file := range files {
		if err := check(t, file, readFile(t, "testdata/"+file)); err != nil {
			t.Errorf("%s: 골든 파일을 거부함: %v", file, err)
			continue
		}
		// 목록에 없는 필드는 빼도 통과해야 한다. 필수 필드가 목록에서 빠지면 여기서 드러난다.
		for _, path := range pointers(document(t, readFile(t, "testdata/"+file)), "") {
			t.Run(file+path, func(t *testing.T) {
				err := check(t, file, apply(t, file, []operation{{Op: "remove", Path: path}}))
				if want := slices.Contains(required[file], path); (err != nil) != want {
					t.Errorf("필드를 뺀 문서의 판정 %v, 필수 여부 %v", err, want)
				}
			})
		}
		for _, path := range required[file] {
			apply(t, file, []operation{{Op: "remove", Path: path}}) // 파일에 없는 경로면 실패
		}
	}
}

func TestSchema_Cases(t *testing.T) {
	for _, c := range readCases(t).Schema {
		t.Run(c.Name, func(t *testing.T) {
			if c.Valid == nil {
				t.Fatal("valid가 없음")
			}
			if err := check(t, c.Base, apply(t, c.Base, c.Patch)); (err == nil) != *c.Valid {
				t.Errorf("판정 %v, 기대값 valid=%v", err, *c.Valid)
			}
		})
	}
}

func TestSchema_TargetDefinitionMatches(t *testing.T) {
	target := func(text string) any {
		defs, _ := document(t, []byte(text))["$defs"].(map[string]any)
		if defs["target"] == nil {
			t.Fatal("$defs/target이 없음")
		}
		return defs["target"]
	}
	if !reflect.DeepEqual(target(schema.TaskV1), target(schema.OutputV1)) {
		t.Error("task.v1과 output.v1의 $defs/target이 다름")
	}
}

func TestCheckOutput_Cases(t *testing.T) {
	for _, c := range readCases(t).Match {
		t.Run(c.Name, func(t *testing.T) {
			if c.Mismatch == nil {
				t.Fatal("mismatch가 없음")
			}
			var o Output
			if err := decode(apply(t, c.Output, c.Patch), &o); err != nil {
				t.Fatal(err)
			}
			err := CheckOutput(readTask(t, c.Task), o)
			var mismatch *MismatchError
			switch {
			case *c.Mismatch == "":
				if err != nil {
					t.Error(err)
				}
			case !errors.As(err, &mismatch) || mismatch.Field != *c.Mismatch:
				t.Errorf("오류 %v, 기대값은 %s의 *MismatchError", err, *c.Mismatch)
			}
		})
	}
}

func TestCheckOutput_LargeUnknownInteger(t *testing.T) {
	target := func(id string) *Target {
		return &Target{Kind: "slack", App: "chat", Channel: "C0EXAMPLE", Unknown: []byte(`{"added_later":` + id + `}`)}
	}
	var mismatch *MismatchError
	err := CheckOutput(Task{ReplyTo: target("9007199254740992")}, Output{Target: target("9007199254740993")})
	if !errors.As(err, &mismatch) || mismatch.Field != "target" {
		t.Errorf("오류 %v, 기대값은 target의 *MismatchError", err)
	}
}

func TestCheckApprovers_Cases(t *testing.T) {
	results := map[string]error{"ok": nil, "not_approved": ErrNotApproved, "human_approval": ErrHumanApproval}
	for _, c := range readCases(t).Approval {
		t.Run(c.Name, func(t *testing.T) {
			want, ok := results[c.Result]
			if !ok {
				t.Fatalf("모르는 result %q", c.Result)
			}
			if err := CheckApprovers(c.Origins, c.Action, c.ActionTypeVersion, c.Approvers); !errors.Is(err, want) {
				t.Errorf("오류 %v, 기대값 %v", err, want)
			}
		})
	}
}

func TestUnknownFields_RoundTrip(t *testing.T) {
	for _, file := range goldenFiles(t) {
		t.Run(file, func(t *testing.T) {
			want := readFile(t, "testdata/"+file)
			v := any(new(Task))
			if strings.HasSuffix(file, ".output.json") {
				v = new(Output)
			}
			if err := decode(want, v); err != nil {
				t.Fatal(err)
			}
			payload, err := converter.GetDefaultDataConverter().ToPayload(v)
			if err != nil {
				t.Fatal(err)
			}
			sameDocument(t, payload.GetData(), want)
		})
	}
}

func TestUnmarshal_RejectsAmbiguousKeys(t *testing.T) {
	golden := string(readFile(t, "testdata/slack-mention.output.json"))
	insert := func(member string) []byte { return []byte("{" + member + "," + golden[1:]) }
	const other = `{"kind":"slack","app":"chat","channel":"C0OTHER"}`
	var invalid *InvalidError
	if err := json.Unmarshal(insert(`"target":`+other), new(Output)); !errors.As(err, &invalid) {
		t.Errorf("target이 둘인 문서의 오류 %v, 기대값은 *InvalidError", err)
	}
	if err := json.Unmarshal([]byte(strings.Replace(golden, "배포", "\xff", 1)), new(Output)); !errors.As(err, &invalid) {
		t.Errorf("UTF-8이 아닌 문서의 오류 %v, 기대값은 *InvalidError", err)
	}

	withUpper := []byte(strings.TrimSuffix(strings.TrimSpace(golden), "}") + `,"TARGET":` + other + `}`)
	var o Output
	if err := json.Unmarshal(withUpper, &o); err != nil {
		t.Fatal(err)
	}
	if o.Target == nil || o.Target.Channel != "C0EXAMPLE" {
		t.Errorf("target %+v, 기대값은 C0EXAMPLE", o.Target)
	}
	sameDocument(t, marshal(t, o), withUpper)
}

func TestZeroValue_Encodes(t *testing.T) {
	for _, v := range []any{Task{}, Output{}, &Task{}, &Output{}} {
		if _, err := converter.GetDefaultDataConverter().ToPayload(v); err != nil {
			t.Errorf("%T: %v", v, err)
		}
	}
}
