package claim

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"google.golang.org/protobuf/proto"

	"github.com/bot-loop/bot-runtime/codec"
)

const (
	testBucket = "claims"
	testURI    = "s3://claims/claim/ABCDEFGHIJKLMNOPQRSTUVWXYZ"
)

// loadCodec은 write로 쓰고 ids를 모두 읽는 코덱이다. 키는 id로 정해진다.
func loadCodec(t *testing.T, write string, ids ...string) *codec.Codec {
	t.Helper()
	keys := map[string]string{}
	for _, id := range append(ids, write) {
		keys[id] = base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("%-32s", id)))
	}
	ring, err := json.Marshal(map[string]any{"write": write, "keys": keys})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "keyring.json")
	if err := os.WriteFile(path, ring, 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := codec.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// inActivity는 run을 활동의 ctx로 부른다.
func inActivity(t *testing.T, run func(ctx context.Context)) {
	t.Helper()
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestActivityEnvironment()
	f := func(ctx context.Context) error { run(ctx); return nil }
	env.RegisterActivityWithOptions(f, activity.RegisterOptions{Name: "run"})
	if _, err := env.ExecuteActivity("run"); err != nil {
		t.Fatal(err)
	}
}

func get(t *testing.T, s *Store, v Value) (data []byte, err error) {
	t.Helper()
	inActivity(t, func(ctx context.Context) { data, err = s.Get(ctx, v) })
	return data, err
}

// serve는 어느 경로로 물어도 object를 주는 저장소와 받은 요청의 경로다.
func serve(t *testing.T, c *codec.Codec, object []byte) (*Store, *[]string) {
	t.Helper()
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		_, _ = w.Write(object)
	}))
	t.Cleanup(server.Close)
	return &Store{codec: c, bucket: testBucket, s3: newClient(Bucket{
		Endpoint: server.URL, Region: "us-east-1", Name: testBucket, AccessKey: "a", SecretKey: "s",
	})}, &paths
}

func seal(t *testing.T, c *codec.Codec, data []byte) []byte {
	t.Helper()
	sealed, err := (&Store{codec: c}).seal(data)
	if err != nil {
		t.Fatal(err)
	}
	return sealed
}

func refTo(data []byte) *Ref { return &Ref{URI: testURI, SHA256: digest(data), Size: int64(len(data))} }

func wantType(t *testing.T, err error, want string) {
	t.Helper()
	app, ok := errors.AsType[*temporal.ApplicationError](err)
	if !ok || app.Type() != want || !app.NonRetryable() {
		t.Errorf("오류 %v, 기대값은 다시 시도하지 않는 %s", err, want)
	}
}

func TestGet_ReadsObject(t *testing.T) {
	c := loadCodec(t, "new", "old")
	data := bytes.Repeat([]byte{0, 0xff}, 1<<20)
	for name, writer := range map[string]*codec.Codec{"쓰는 키": c, "옛 키": loadCodec(t, "old")} {
		t.Run(name, func(t *testing.T) {
			s, paths := serve(t, c, seal(t, writer, data))
			got, err := get(t, s, Value{Ref: refTo(data)})
			if err != nil || !bytes.Equal(got, data) {
				t.Errorf("%d바이트, 오류 %v", len(got), err)
			}
			if want := "/claims/claim/ABCDEFGHIJKLMNOPQRSTUVWXYZ"; len(*paths) != 1 || (*paths)[0] != want {
				t.Errorf("요청 %v, 기대값 %s", *paths, want)
			}
		})
	}
}

func TestGet_RejectsMismatch(t *testing.T) {
	c := loadCodec(t, "k")
	data := []byte("저장한 값")
	plain := seal(t, c, data)
	flipped := bytes.Clone(plain)
	flipped[len(flipped)-1] ^= 1
	unencrypted, err := proto.Marshal(&commonpb.Payload{Data: data})
	if err != nil {
		t.Fatal(err)
	}
	wrongSize := refTo(data)
	wrongSize.Size++
	for name, tc := range map[string]struct {
		object []byte
		ref    *Ref
	}{
		"같은 키로 쓴 다른 값":     {seal(t, c, []byte("바꿔 놓은 값")), refTo(data)},
		"크기가 같은 다른 값":      {seal(t, c, []byte("저장한 갑")), refTo(data)},
		"참조의 크기가 다름":       {plain, wrongSize},
		"암호문 변조":           {flipped, refTo(data)},
		"Payload가 아님":      {data, refTo(data)},
		"암호화하지 않은 Payload": {unencrypted, refTo(data)},
		"빈 객체":             {nil, refTo(data)},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := serve(t, c, tc.object)
			got, err := get(t, s, Value{Ref: tc.ref})
			wantType(t, err, ErrTypeMismatch)
			if got != nil {
				t.Errorf("오류와 함께 %d바이트를 돌려줌", len(got))
			}
		})
	}
}

// 바뀐 객체가 워커의 메모리를 다 쓰지 못한다.
func TestGet_StopsAtRefSize(t *testing.T) {
	const limit = 64 << 20
	sent := make(chan int, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := 0
		for chunk := make([]byte, 1<<20); n < limit; {
			wrote, err := w.Write(chunk)
			n += wrote
			if err != nil {
				break
			}
		}
		sent <- n
	}))
	t.Cleanup(server.Close)
	s := &Store{codec: loadCodec(t, "k"), bucket: testBucket, s3: newClient(Bucket{
		Endpoint: server.URL, Region: "us-east-1", Name: testBucket, AccessKey: "a", SecretKey: "s",
	})}
	_, err := get(t, s, Value{Ref: refTo([]byte("값"))})
	wantType(t, err, ErrTypeMismatch)
	if n := <-sent; n >= limit {
		t.Errorf("%d바이트를 모두 읽음", n)
	}
}

func TestGet_RejectsForeignURI(t *testing.T) {
	c := loadCodec(t, "k")
	data := []byte("값")
	const key = "/claim/ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	for _, uri := range []string{
		"s3://other" + key, "s3://claims-2" + key, "s3://claims@other" + key, "http://claims" + key, "claims" + key,
		"s3://claims/../other" + key, "s3://claims/claim/../../other" + key, "s3://claims/langfuse/ABCDEFGHIJKLMNOPQRSTUVWXYZ",
		testURI + "?versionId=1", testURI + "/x", testURI + "\n", "s3://claims/claim/", "",
	} {
		t.Run(uri, func(t *testing.T) {
			s, paths := serve(t, c, seal(t, c, data))
			ref := refTo(data)
			ref.URI = uri
			_, err := get(t, s, Value{Ref: ref})
			wantType(t, err, ErrTypeURI)
			if len(*paths) != 0 {
				t.Errorf("저장소에 요청을 보냄: %v", *paths)
			}
		})
	}
}

// 키 교체 순서가 어긋난 경우다. 키를 바로잡으면 같은 활동이 다시 시도해 읽는다.
func TestGet_UnknownKeyIsRetryable(t *testing.T) {
	data := []byte("값")
	s, _ := serve(t, loadCodec(t, "old"), seal(t, loadCodec(t, "new"), data))
	_, err := get(t, s, Value{Ref: refTo(data)})
	if _, ok := errors.AsType[*codec.UnknownKeyError](err); !ok {
		t.Errorf("오류 %v, 기대값 *codec.UnknownKeyError", err)
	}
	if _, ok := errors.AsType[*temporal.ApplicationError](err); ok {
		t.Errorf("다시 시도할 수 없는 오류: %v", err)
	}
}

func TestInline(t *testing.T) {
	s := &Store{} // 저장소를 쓰면 패닉이 난다
	for name, data := range map[string][]byte{"nil": nil, "빈 값": {}, "기준 크기": bytes.Repeat([]byte("a"), MaxInline)} {
		t.Run(name, func(t *testing.T) {
			var v Value
			var err error
			inActivity(t, func(ctx context.Context) { v, err = s.Put(ctx, data) })
			if err != nil || v.Ref != nil {
				t.Fatalf("참조 %v, 오류 %v", v.Ref, err)
			}
			text, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			var read Value
			if err := json.Unmarshal(text, &read); err != nil {
				t.Fatal(err)
			}
			if got, err := get(t, s, read); err != nil || !bytes.Equal(got, data) {
				t.Errorf("%d바이트, 오류 %v", len(got), err)
			}
		})
	}
}

func TestGet_RejectsAmbiguousValue(t *testing.T) {
	for name, v := range map[string]Value{"빈 Value": {}, "둘 다 있음": {Inline: []byte("값"), Ref: refTo([]byte("값"))}} {
		t.Run(name, func(t *testing.T) {
			_, err := get(t, &Store{}, v)
			wantType(t, err, ErrTypeMismatch)
		})
	}
}

// 워크플로 코드가 저장소를 부르면 재생할 때마다 결과가 달라질 수 있다.
func TestOutsideActivity(t *testing.T) {
	s := &Store{}
	for name, call := range map[string]func() error{
		"Put":         func() error { _, err := s.Put(t.Context(), make([]byte, MaxInline+1)); return err },
		"Put 작은 값":    func() error { _, err := s.Put(t.Context(), nil); return err },
		"Get":         func() error { _, err := s.Get(t.Context(), Value{Ref: refTo(nil)}); return err },
		"Get 그대로 둔 값": func() error { _, err := s.Get(t.Context(), Value{Inline: []byte("값")}); return err },
	} {
		if err := call(); !errors.Is(err, ErrOutsideActivity) {
			t.Errorf("%s: 오류 %v, 기대값 %v", name, err, ErrOutsideActivity)
		}
	}
}

// 오류는 히스토리와 로그에 남는다. 값이 들어가면 안 된다.
func TestErrorsHideValue(t *testing.T) {
	c := loadCodec(t, "k")
	secret := "표시본문"
	s, _ := serve(t, c, []byte(secret))
	ref := refTo([]byte(secret))
	_, mismatched := get(t, s, Value{Ref: ref})
	ref.URI = "s3://other/" + secret
	_, foreign := get(t, s, Value{Ref: ref})
	for _, err := range []error{mismatched, foreign} {
		if err == nil || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), ref.SHA256) {
			t.Errorf("오류 %v", err)
		}
	}
}
