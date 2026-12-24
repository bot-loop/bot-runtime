package task

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	failurepb "go.temporal.io/api/failure/v1"
	"go.temporal.io/sdk/temporal"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/bot-loop/bot-record/record"

	"github.com/bot-loop/bot-runtime/botdef"
	"github.com/bot-loop/bot-runtime/codec"
)

// 전용 task queue 워커의 계약(docs/design/tasks/rt-uiqa.md)을 두 언어가 쓴 골든 벡터로 확인한다.
// 활동 인자는 Go가, 결과와 실패는 TypeScript가 암호화한 값이다.

const externalDir = "../testdata/external/"

type externalVectors struct {
	Queue    string `json:"queue"`
	Activity string `json:"activity"`
	Calls    []struct {
		Name   string            `json:"name"`
		Holder string            `json:"holder"`
		Task   string            `json:"task"`
		Output string            `json:"output"`
		Run    string            `json:"run"`
		Args   []json.RawMessage `json:"args"`
		Result json.RawMessage   `json:"result"`
	} `json:"calls"`
	Failures []struct {
		Name      string          `json:"name"`
		Type      string          `json:"type"`
		Message   string          `json:"message"`
		Retryable bool            `json:"retryable"`
		Failure   json.RawMessage `json:"failure"`
	} `json:"failures"`
	Runs []struct {
		Name  string      `json:"name"`
		Base  string      `json:"base"`
		Patch []operation `json:"patch"`
		Valid bool        `json:"valid"`
	} `json:"runs"`
}

func readExternal(t *testing.T) externalVectors {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(readFile(t, externalDir+"vectors.json")))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	var v externalVectors
	if err := dec.Decode(&v); err != nil {
		t.Fatal(err)
	}
	if len(v.Calls) == 0 || len(v.Failures) == 0 || len(v.Runs) == 0 {
		t.Fatal("vectors.json에 빈 목록이 있음")
	}
	return v
}

// externalCodec은 testdata/codec/vectors.json의 공개된 테스트 키를 쓴다.
func externalCodec(t *testing.T) *codec.Codec {
	t.Helper()
	var v struct {
		Keyring json.RawMessage `json:"keyring"`
	}
	if err := json.Unmarshal(readFile(t, "../testdata/codec/vectors.json"), &v); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "keyring.json")
	if err := os.WriteFile(path, v.Keyring, 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := codec.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func payload(t *testing.T, data []byte) *commonpb.Payload {
	t.Helper()
	p := new(commonpb.Payload)
	if err := protojson.Unmarshal(data, p); err != nil {
		t.Fatal(err)
	}
	return p
}

// 제안한 정의가 디렉터리 검사를 통과하고, 그 정의로 만든 예약 작업이 골든 작업과 같다.
func TestExternalGolden_Definition(t *testing.T) {
	const file = "ui-qa.bot.yaml"
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "ui-qa"), 0o700); err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string][]byte{
		"ui-qa/bot.yaml": readFile(t, externalDir+file),
		"runtime.yaml":   readFile(t, "../bots/runtime.yaml"),
	} {
		if err := os.WriteFile(filepath.Join(dir, path), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	defs, invalid, err := botdef.Lint(dir)
	if err != nil || len(invalid) > 0 || len(defs) != 1 {
		t.Fatalf("정의 %d개, 문제 %v, %v", len(defs), invalid, err)
	}
	def := defs[0]
	if queue, err := def.Queue(); err != nil || queue != readExternal(t).Queue {
		t.Errorf("큐 %q, %v", queue, err)
	}

	at := time.Date(2026, 12, 23, 20, 0, 0, 0, time.UTC)
	run := Run{Bot: def, Version: version, TraceParent: traceParent, Deadline: at.Add(time.Hour + def.Budget.Timeout.Duration)}
	got, err := FromSchedule(run, def.Triggers[0].Name, at, def.Triggers[0].PostTo)
	if err != nil {
		t.Fatal(err)
	}
	sameDocument(t, marshal(t, got), readFile(t, externalDir+"schedule.task.json"))

	// 옮길 때 예산이나 게시 설정이 함께 바뀌지 않게 지금 정의와 나머지가 같은지 본다.
	now, err := botdef.Parse("bots/ui-qa/bot.yaml", readFile(t, "../bots/ui-qa/bot.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	next := *def
	next.External, next.Triggers = now.External, now.Triggers
	if !reflect.DeepEqual(&next, now) {
		t.Errorf("external과 triggers 말고도 다름\n제안: %+v\n지금: %+v", next, *now)
	}
}

func TestExternalGolden_Calls(t *testing.T) {
	c := externalCodec(t)
	converter := c.DataConverter()
	for _, v := range readExternal(t).Calls {
		t.Run(v.Name, func(t *testing.T) {
			if len(v.Args) != 2 {
				t.Fatalf("인자 %d개. holder와 작업 둘이어야 함", len(v.Args))
			}
			args := &commonpb.Payloads{Payloads: []*commonpb.Payload{payload(t, v.Args[0]), payload(t, v.Args[1])}}
			var holder string
			var given Task
			if err := converter.FromPayloads(args, &holder, &given); err != nil {
				t.Fatal(err)
			}
			if holder != v.Holder {
				t.Errorf("holder %q, 기대값 %q", holder, v.Holder)
			}
			sameDocument(t, marshal(t, given), readFile(t, externalDir+v.Task))

			// run을 record.Run으로 바로 읽으면 정수가 float64가 되어 Validate가 거부한다.
			var result struct {
				Output Output          `json:"output"`
				Run    json.RawMessage `json:"run"`
			}
			if err := converter.FromPayload(payload(t, v.Result), &result); err != nil {
				t.Fatal(err)
			}
			sameDocument(t, marshal(t, result.Output), readFile(t, externalDir+v.Output))
			sameDocument(t, result.Run, readFile(t, externalDir+v.Run))

			if err := CheckOutput(given, result.Output); err != nil {
				t.Error(err)
			}
			if !slices.Contains(result.Output.BodyOrigins, OriginExternalWorker) {
				t.Errorf("출처 %v에 %s가 없음", result.Output.BodyOrigins, OriginExternalWorker)
			}
			run, err := decodeRun(result.Run)
			if err != nil {
				t.Fatal(err)
			}
			for name, want := range map[string]string{
				record.BotID: given.BotID, record.BotVersion: given.BotVersion, record.Trigger: given.Trigger,
				record.TaskKey: given.TaskID, record.DataScope: given.DataScope,
			} {
				if run.Attrs[name] != want {
					t.Errorf("%s가 %v. 작업의 값 %q", name, run.Attrs[name], want)
				}
			}
			// 실패와 시간 초과는 결과가 아니라 활동 오류로 알린다.
			if status := run.Attrs[record.ExecutionStatus]; status != "success" && status != "undecidable" {
				t.Errorf("결과로 돌려줄 수 없는 상태 %v", status)
			}
		})
	}
}

func decodeRun(data []byte) (record.Run, error) {
	run, err := record.DecodeRun(bytes.NewReader(data))
	if err != nil {
		return record.Run{}, err
	}
	return run, run.Validate(nil)
}

// bot-record에는 record.Run의 JSON Schema가 없어 다른 언어 워커는 이 목록으로 자기 기록을 확인한다.
func TestExternalGolden_Runs(t *testing.T) {
	bases := map[string]bool{}
	for _, v := range readExternal(t).Runs {
		t.Run(v.Name, func(t *testing.T) {
			if !bases[v.Base] {
				if _, err := decodeRun(readFile(t, externalDir+v.Base)); err != nil {
					t.Fatalf("고치기 전의 기록: %v", err)
				}
				bases[v.Base] = true
			}
			if _, err := decodeRun(apply(t, "../"+externalDir+v.Base, v.Patch)); (err == nil) != v.Valid {
				t.Errorf("판정 %v, 기대값 valid=%v", err, v.Valid)
			}
		})
	}
}

func TestExternalGolden_Failures(t *testing.T) {
	c := externalCodec(t)
	for _, v := range readExternal(t).Failures {
		t.Run(v.Name, func(t *testing.T) {
			f := new(failurepb.Failure)
			if err := protojson.Unmarshal(v.Failure, f); err != nil {
				t.Fatal(err)
			}
			if f.GetMessage() == v.Message || f.GetStackTrace() != "" {
				t.Errorf("오류 문구나 스택이 평문으로 남음: %v", f)
			}
			err := c.FailureConverter().FailureToError(f)
			var app *temporal.ApplicationError
			if !errors.As(err, &app) {
				t.Fatalf("오류 %v", err)
			}
			if app.Type() != v.Type || app.NonRetryable() == v.Retryable || app.Message() != v.Message {
				t.Errorf("종류 %q, 재시도 %v, 문구 %q", app.Type(), !app.NonRetryable(), app.Message())
			}
		})
	}
}
