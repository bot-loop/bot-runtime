package netout

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// 외부로 나가지 않아 http 클라이언트를 직접 만들어도 되는 폴더
var internalOnly = map[string]string{
	"bench/dispatcher":                "같은 기계나 측정용 서버의 스파이크만 부름",
	"cmd/codec-server":                "사내 SSO(OIDC_ISSUER_URL)의 설정과 공개 키만 받음. 로컬 발급자는 http라 netout이 거부함",
	"gateway/slack/approvalgate":      "승인 게이트만 부름. 내부 서비스라 아웃바운드 프록시를 거치지 않음",
	"gateway/slack/slacktest":         "테스트용 가짜 Slack. 어느 주소든 net.Pipe로 자기 서버에 이음",
	"internal/sdkmetrics/metricstest": "테스트가 띄운 로컬 프로세스의 /metrics만 읽음",
	"tests/e2e/probe":                 "배포한 스택의 관문만 부름",
	"tools/replay":                    "사람이 로컬 관문으로 delivery를 재생하는 도구",
	"worker/declarative/guardproxy":   "같은 호스트의 유닉스 소켓이나 127.0.0.1에서 듣는 bot-guard 도구 프록시만 부름",
}

// directHTTP는 이 패키지를 거치지 않고 HTTP 요청을 보낼 수 있는 net/http 이름을 찾음.
// *http.Client를 인자나 필드로 받는 것은 통과.
func directHTTP(f *ast.File) []string {
	name := ""
	for _, im := range f.Imports {
		if im.Path.Value == `"net/http"` {
			name = "http"
			if im.Name != nil {
				name = im.Name.Name
			}
		}
	}
	if name == "" {
		return nil
	}
	var found []string
	ast.Inspect(f, func(n ast.Node) bool {
		if star, ok := n.(*ast.StarExpr); ok {
			if sel, ok := star.X.(*ast.SelectorExpr); ok && sel.Sel.Name == "Client" {
				return false
			}
		}
		if sel, ok := n.(*ast.SelectorExpr); ok {
			if x, ok := sel.X.(*ast.Ident); ok && x.Name == name && slices.Contains([]string{
				"Client", "Transport", "DefaultClient", "DefaultTransport", "Get", "Head", "Post", "PostForm"}, sel.Sel.Name) {
				found = append(found, sel.Sel.Name)
			}
		}
		return true
	})
	return found
}

func TestDirectHTTPDetection(t *testing.T) {
	for src, want := range map[string]string{
		`import "net/http"; var c = &http.Client{}`:                         "Client",
		`import "net/http"; var c = new(http.Client)`:                       "Client",
		`import "net/http"; var c = http.DefaultClient`:                     "DefaultClient",
		`import h "net/http"; func f() { h.Get("https://api.github.com") }`: "Get",
		`import "net/http"; var t = http.Transport{}`:                       "Transport",
		`import "net/http"; func f(c *http.Client) { c.Get("") }`:           "",
		`import "net/http"; var s = http.Server{}`:                          "",
		`import http "example.com/other"; var c = http.Client{}`:            "",
	} {
		f, err := parser.ParseFile(token.NewFileSet(), "", "package p;"+src, 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(directHTTP(f), " "); got != want {
			t.Errorf("%s: %q, 기대 %q", src, got, want)
		}
	}
}

func TestExternalClientsComeFromThisPackage(t *testing.T) {
	files := 0
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(strings.TrimPrefix(path, ".."+string(filepath.Separator)))
		if d.IsDir() {
			if internalOnly[rel] != "" || rel == "netout" || rel == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
			return nil
		}
		files++
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		if names := directHTTP(f); names != nil {
			t.Errorf("%s: http.%s를 직접 씀. netout.New가 만든 클라이언트를 받거나, 외부로 나가지 않으면 internalOnly에 이유와 함께 더함",
				rel, strings.Join(names, ", http."))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files == 0 {
		t.Error("검사한 파일이 없음")
	}
}
