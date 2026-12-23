package codec

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/converter"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const webOrigin = "https://temporal.example.com"

// fakeAuth는 토큰 문자열로 결과를 정한다.
func fakeAuth(r *http.Request) (string, error) {
	switch r.Header.Get("Authorization") {
	case "Bearer good-token":
		return "user-1", nil
	case "Bearer other-group-token":
		return "user-2", ErrForbidden
	}
	return "", errors.New("토큰이 맞지 않음")
}

func options(log io.Writer) HandlerOptions {
	return HandlerOptions{
		Authenticate: fakeAuth, Namespace: "bot-runtime", WebOrigin: webOrigin,
		Logger: slog.New(slog.NewJSONHandler(log, nil)),
	}
}

func newHandler(t testing.TB, c *Codec, o HandlerOptions) http.Handler {
	t.Helper()
	h, err := c.Handler(o)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func requestJSON(t testing.TB, payloads ...*commonpb.Payload) string {
	t.Helper()
	b, err := protojson.Marshal(&commonpb.Payloads{Payloads: payloads})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func send(h http.Handler, method, path, token, namespace, body string) *http.Response {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if namespace != "" {
		r.Header.Set("X-Namespace", namespace)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Result()
}

func TestHandler_Status(t *testing.T) {
	c := load(t, "a")
	sealed := encode(t, c, plainPayload("값"))
	tampered := proto.CloneOf(sealed)
	tampered.Data[20] ^= 1
	good := requestJSON(t, sealed)
	const empty = `{"payloads":[]}`
	padded := empty + strings.Repeat(" ", MaxRequestBytes-len(empty))
	h := newHandler(t, c, options(io.Discard))

	for name, v := range map[string]struct {
		method, path, token, namespace, body string
		want                                 int
	}{
		"복호화":             {"POST", "/decode", "good-token", "bot-runtime", good, 200},
		"암호화":             {"POST", "/encode", "good-token", "bot-runtime", requestJSON(t, plainPayload("값")), 200},
		"토큰 없음":           {"POST", "/decode", "", "bot-runtime", good, 401},
		"다른 토큰":           {"POST", "/decode", "bad-token", "bot-runtime", good, 401},
		"암호화의 토큰 없음":      {"POST", "/encode", "", "bot-runtime", good, 401},
		"그룹 없음":           {"POST", "/decode", "other-group-token", "bot-runtime", good, 403},
		"다른 네임스페이스":       {"POST", "/decode", "good-token", "ontology", good, 403},
		"네임스페이스 없음":       {"POST", "/decode", "good-token", "", good, 403},
		"암호화의 다른 네임스페이스":  {"POST", "/encode", "good-token", "ontology", good, 403},
		"8MiB":            {"POST", "/decode", "good-token", "bot-runtime", padded, 200},
		"8MiB 초과":         {"POST", "/decode", "good-token", "bot-runtime", padded + " ", 400},
		"JSON 오류":         {"POST", "/decode", "good-token", "bot-runtime", "{", 400},
		"복호화 오류":          {"POST", "/decode", "good-token", "bot-runtime", requestJSON(t, tampered), 400},
		"모르는 키":           {"POST", "/decode", "good-token", "bot-runtime", requestJSON(t, encode(t, load(t, "b"), plainPayload("값"))), 400},
		"GET":             {"GET", "/decode", "good-token", "bot-runtime", "", 405},
		"다른 경로":           {"POST", "/", "good-token", "bot-runtime", good, 404},
		"다른 경로 끝의 decode": {"POST", "/other/decode", "good-token", "bot-runtime", good, 404},
		"download":        {"POST", "/download", "good-token", "bot-runtime", good, 404},
		"OPTIONS":         {"OPTIONS", "/decode", "", "", "", 204},
		"encode의 OPTIONS": {"OPTIONS", "/encode", "", "", "", 204},
		"다른 경로의 OPTIONS":  {"OPTIONS", "/other", "", "", "", 404},
	} {
		t.Run(name, func(t *testing.T) {
			res := send(h, v.method, v.path, v.token, v.namespace, v.body)
			body, err := io.ReadAll(res.Body)
			if err != nil {
				t.Fatal(err)
			}
			if res.StatusCode != v.want {
				t.Errorf("상태 %d, 기대값 %d", res.StatusCode, v.want)
			}
			if (v.want == 401 || v.want == 403) && strings.Contains(string(body), "payloads") {
				t.Errorf("거부한 요청에 코덱의 결과가 있음: %s", body)
			}
			want := map[string]string{
				"Cache-Control":                "no-store",
				"Access-Control-Allow-Origin":  webOrigin,
				"Access-Control-Allow-Methods": "POST",
				"Access-Control-Allow-Headers": "Authorization, Authorization-Extras, Content-Type, X-Namespace",
				"WWW-Authenticate":             "",
			}
			if v.want == 401 {
				want["WWW-Authenticate"] = "Bearer"
			}
			for key, value := range want {
				if got := res.Header.Get(key); got != value {
					t.Errorf("%s: %q, 기대값 %q", key, got, value)
				}
			}
		})
	}
}

func TestHandler_WithoutOrigin(t *testing.T) {
	o := options(io.Discard)
	o.WebOrigin = ""
	h := newHandler(t, load(t, "a"), o)
	for method, want := range map[string]int{"OPTIONS": 405, "POST": 200} {
		res := send(h, method, "/decode", "good-token", "bot-runtime", `{"payloads":[]}`)
		if res.StatusCode != want {
			t.Errorf("%s: 상태 %d, 기대값 %d", method, res.StatusCode, want)
		}
		if got := res.Header.Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("%s: 출처 없이 CORS 헤더 %q", method, got)
		}
	}
}

func TestHandler_RequiresOptions(t *testing.T) {
	for name, edit := range map[string]func(*HandlerOptions){
		"Authenticate": func(o *HandlerOptions) { o.Authenticate = nil },
		"Namespace":    func(o *HandlerOptions) { o.Namespace = "" },
		"Logger":       func(o *HandlerOptions) { o.Logger = nil },
		"모든 출처":        func(o *HandlerOptions) { o.WebOrigin = "*" },
		"http 출처":      func(o *HandlerOptions) { o.WebOrigin = "http://temporal.example.com" },
		"경로가 있는 출처":    func(o *HandlerOptions) { o.WebOrigin = webOrigin + "/" },
		"호스트가 없는 출처":   func(o *HandlerOptions) { o.WebOrigin = "https://" },
		"해석하지 못하는 출처":  func(o *HandlerOptions) { o.WebOrigin = "https://[" },
	} {
		t.Run(name, func(t *testing.T) {
			o := options(io.Discard)
			edit(&o)
			if h, err := load(t, "a").Handler(o); err == nil || h != nil {
				t.Errorf("처리기 %v, 오류 %v", h, err)
			}
		})
	}
}

func TestHandler_RemoteCodec(t *testing.T) {
	c := load(t, "a")
	server := httptest.NewServer(newHandler(t, c, options(io.Discard)))
	defer server.Close()
	remote := converter.NewRemotePayloadCodec(converter.RemotePayloadCodecOptions{
		Endpoint: server.URL,
		ModifyRequest: func(r *http.Request) error {
			r.Header.Set("Authorization", "Bearer good-token")
			r.Header.Set("X-Namespace", "bot-runtime")
			return nil
		},
	})
	want := plainPayload(`"배포 확인"`)
	sealed, err := remote.Encode([]*commonpb.Payload{want})
	if err != nil {
		t.Fatal(err)
	}
	if !encrypted(sealed[0]) {
		t.Errorf("원격 Encode의 결과가 암호문이 아님: %v", sealed[0])
	}
	attribute := plainPayload(`"검색 속성"`)
	got, err := remote.Decode([]*commonpb.Payload{attribute, sealed[0]})
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(got[0], attribute) || !proto.Equal(got[1], want) {
		t.Errorf("원격 Decode의 결과 %v", got)
	}
}

func TestHandler_Logs(t *testing.T) {
	c := load(t, "a")
	const secret = "비밀 본문"
	sealed := requestJSON(t, encode(t, c, plainPayload(secret)))
	for name, v := range map[string]struct {
		path, token, namespace, body string
		sub, reason                  string
		status                       int
	}{
		"성공":        {"/decode", "good-token", "bot-runtime", sealed, "user-1", "", 200},
		"암호화":       {"/encode", "good-token", "bot-runtime", requestJSON(t, plainPayload(secret)), "user-1", "", 200},
		"401":       {"/decode", "bad-token", "bot-runtime", sealed, "", "토큰이 맞지 않음", 401},
		"그룹 없음":     {"/decode", "other-group-token", "bot-runtime", sealed, "user-2", ErrForbidden.Error(), 403},
		"다른 네임스페이스": {"/decode", "good-token", "ontology", sealed, "user-1", "", 403},
		"해석 오류":     {"/decode", "good-token", "bot-runtime", secret, "user-1", "", 400},
		"404":       {"/other", "good-token", "bot-runtime", sealed, "", "", 404},
	} {
		t.Run(name, func(t *testing.T) {
			var b bytes.Buffer
			send(newHandler(t, c, options(&b)), "POST", v.path, v.token, v.namespace, v.body)
			var line struct {
				Sub, Path, Namespace, Reason string
				Status                       int
			}
			if err := json.Unmarshal(b.Bytes(), &line); err != nil {
				t.Fatalf("한 줄이 아님: %v\n%s", err, b.String())
			}
			if line.Sub != v.sub || line.Path != v.path || line.Namespace != v.namespace || line.Reason != v.reason || line.Status != v.status {
				t.Errorf("기록 %+v", line)
			}
			for _, hidden := range []string{secret, base64.StdEncoding.EncodeToString([]byte(secret)), "payloads", "token"} {
				if strings.Contains(b.String(), hidden) {
					t.Errorf("기록에 %q가 있음: %s", hidden, b.String())
				}
			}
		})
	}
}
