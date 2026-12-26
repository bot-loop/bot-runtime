package codec

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestDial_RejectsExistingConverter(t *testing.T) {
	c := load(t, "a")
	for name, o := range map[string]client.Options{
		"DataConverter":    {DataConverter: converter.GetDefaultDataConverter()},
		"FailureConverter": {FailureConverter: temporal.GetDefaultFailureConverter()},
	} {
		t.Run(name, func(t *testing.T) {
			o.HostPort = "127.0.0.1:1"
			if got, err := c.Dial(t.Context(), func(string) string { return "" }, o); !errors.Is(err, ErrConverterSet) || got != nil {
				t.Errorf("클라이언트 %v, 오류 %v", got, err)
			}
		})
	}
}

func TestDataConverter_Encrypts(t *testing.T) {
	dc := load(t, "a").DataConverter()
	p, err := dc.ToPayload("비밀 본문")
	if err != nil {
		t.Fatal(err)
	}
	if !encrypted(p) {
		t.Errorf("페이로드가 암호문이 아님: %v", p)
	}
	var got string
	if err := dc.FromPayload(p, &got); err != nil || got != "비밀 본문" {
		t.Errorf("값 %q, 오류 %v", got, err)
	}
	if err := dc.FromPayload(plainPayload(`"평문"`), &got); !errors.Is(err, ErrNotEncrypted) {
		t.Errorf("평문의 오류 %v", err)
	}
}

func inWorkflow(c *Codec) converter.DataConverter {
	return c.DataConverter().(workflow.ContextAware).WithWorkflowContext(nil)
}

// SDK는 이 메서드로 코덱을 찾아 추적 헤더에 쓴다.
func TestDataConverter_ProvidesCodec(t *testing.T) {
	c := load(t, "a")
	for name, dc := range map[string]converter.DataConverter{
		"클라이언트": c.DataConverter(),
		"워크플로":  inWorkflow(c),
	} {
		provider, ok := dc.(converter.PayloadCodecProvider)
		if !ok || provider.Codec() == nil {
			t.Errorf("%s: 코덱을 내주지 않음", name)
			continue
		}
		out, err := provider.Codec().Encode([]*commonpb.Payload{plainPayload("값")})
		if err != nil || !encrypted(out[0]) {
			t.Errorf("%s: 결과 %v, 오류 %v", name, out, err)
		}
	}
}

func TestWorkflowConverter_PanicsOnlyOnUnknownKey(t *testing.T) {
	old, other := load(t, "old"), load(t, "new")
	dc := inWorkflow(old)
	unknown := encode(t, other, plainPayload(`"값"`))
	tampered := encode(t, old, plainPayload(`"값"`))
	tampered.Data[20] ^= 1
	var got string
	for name, decode := range map[string]func(*commonpb.Payload) error{
		"FromPayload": func(p *commonpb.Payload) error { return dc.FromPayload(p, &got) },
		"FromPayloads": func(p *commonpb.Payload) error {
			return dc.FromPayloads(&commonpb.Payloads{Payloads: []*commonpb.Payload{p}}, &got)
		},
	} {
		t.Run(name, func(t *testing.T) {
			if err := decode(encode(t, old, plainPayload(`"값"`))); err != nil || got != "값" {
				t.Errorf("값 %q, 오류 %v", got, err)
			}
			if err := decode(tampered); !errors.Is(err, ErrAuthentication) {
				t.Errorf("변조의 오류 %v", err)
			}
			if err := decode(plainPayload(`"값"`)); !errors.Is(err, ErrNotEncrypted) {
				t.Errorf("평문의 오류 %v", err)
			}
			defer func() {
				if err, ok := recover().(error); !ok || !isUnknownKey(err) {
					t.Errorf("panic 값 %v, 기대값은 *UnknownKeyError", err)
				}
			}()
			t.Errorf("panic하지 않음: %v", decode(unknown))
		})
	}
	// 활동과 클라이언트에서는 panic하지 않는다.
	if err := old.DataConverter().FromPayload(unknown, &got); !isUnknownKey(err) {
		t.Errorf("워크플로 밖의 오류 %v", err)
	}
}

func TestFailureConverter_Encrypts(t *testing.T) {
	fc := load(t, "a").FailureConverter()
	cause := temporal.NewApplicationError("원인 본문", "안쪽", "세부 본문")
	failure := fc.ErrorToFailure(temporal.NewApplicationErrorWithCause("오류 본문", "바깥", cause))
	b, err := protojson.Marshal(failure)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "본문") {
		t.Errorf("실패 정보에 평문이 있음: %s", b)
	}
	got := fc.FailureToError(failure)
	inner, ok := errors.AsType[*temporal.ApplicationError](errors.Unwrap(got))
	if !ok || !strings.Contains(got.Error(), "오류 본문") || !strings.Contains(inner.Error(), "원인 본문") {
		t.Fatalf("복호화한 오류 %v", got)
	}
	var detail string
	if err := inner.Details(&detail); err != nil || detail != "세부 본문" {
		t.Errorf("세부 %q, 오류 %v", detail, err)
	}
}

const temporalClient = "go.temporal.io/sdk/client"

var dialNames = []string{
	"Dial", "DialContext", "NewClient", "NewLazyClient", "NewClientFromExisting", "NewClientFromExistingWithContext",
}

// dials는 파일이 Temporal에 직접 연결하는 자리를 돌려준다.
func dials(file *ast.File) []*ast.Ident {
	var found []*ast.Ident
	for _, spec := range file.Imports {
		if path, err := strconv.Unquote(spec.Path.Value); err != nil || path != temporalClient {
			continue
		}
		name := "client"
		if spec.Name != nil {
			name = spec.Name.Name
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.SelectorExpr:
				if x, ok := n.X.(*ast.Ident); ok && x.Name == name && slices.Contains(dialNames, n.Sel.Name) {
					found = append(found, n.Sel)
				}
			case *ast.Ident:
				if name == "." && slices.Contains(dialNames, n.Name) {
					found = append(found, n)
				}
			}
			return true
		})
	}
	return found
}

func TestOnlyCodecDials(t *testing.T) {
	const root = ".."
	allowed := []string{filepath.Join(root, "codec"), filepath.Join(root, "internal", "testenv")}
	inAllowed, files := 0, 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		files++
		set := token.NewFileSet()
		file, err := parser.ParseFile(set, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		for _, id := range dials(file) {
			if slices.Contains(allowed, filepath.Dir(path)) {
				inAllowed++
				continue
			}
			t.Errorf("%s: %s 대신 codec.Codec의 Dial로 연결", set.Position(id.Pos()), id.Name)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// codec과 testenv의 호출을 찾지 못하면 검사가 아무것도 보지 않는 것이다.
	if inAllowed < 2 {
		t.Errorf("파일 %d개에서 허용한 연결 %d곳을 찾음, 기대값은 2곳 이상", files, inAllowed)
	}
}

func TestDialsFindsReferences(t *testing.T) {
	for name, c := range map[string]struct {
		text string
		want int
	}{
		"기본 이름":  {`import "go.temporal.io/sdk/client"; var _, _ = client.Dial(client.Options{})`, 1},
		"별칭":     {`import tc "go.temporal.io/sdk/client"; var f = tc.NewLazyClient`, 1},
		"점":      {`import . "go.temporal.io/sdk/client"; var f = DialContext`, 1},
		"옵션만":    {`import "go.temporal.io/sdk/client"; var o client.Options`, 0},
		"다른 패키지": {`import "example.com/client"; var f = client.Dial`, 0},
	} {
		t.Run(name, func(t *testing.T) {
			file, err := parser.ParseFile(token.NewFileSet(), "a.go", "package a; "+c.text, 0)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(dials(file)); got != c.want {
				t.Errorf("%d곳, 기대값 %d", got, c.want)
			}
		})
	}
}
