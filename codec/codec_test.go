package codec

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"

	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/converter"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func plainPayload(text string) *commonpb.Payload {
	return &commonpb.Payload{Metadata: map[string][]byte{"encoding": []byte("json/plain")}, Data: []byte(text)}
}

func encode(t testing.TB, c *Codec, p *commonpb.Payload) *commonpb.Payload {
	t.Helper()
	out, err := c.Encode([]*commonpb.Payload{p})
	if err != nil {
		t.Fatal(err)
	}
	return out[0]
}

// wantDecodeError는 결과가 nil이고 워크플로 태스크를 실패시키는 오류인지 본 뒤 그 오류를 돌려준다.
func wantDecodeError(t testing.TB, c *Codec, payloads ...*commonpb.Payload) error {
	t.Helper()
	out, err := c.Decode(payloads)
	if err == nil || out != nil {
		t.Fatalf("결과 %v, 오류 %v. 기대값은 nil과 오류", out, err)
	}
	if _, ok := errors.AsType[*converter.WorkflowTaskFailureError](err); !ok {
		t.Errorf("워크플로 태스크 실패로 감싸지 않은 오류 %T", err)
	}
	return err
}

func isUnknownKey(err error) bool {
	_, ok := errors.AsType[*UnknownKeyError](err)
	return ok
}

type vectorFile struct {
	Keyring json.RawMessage `json:"keyring"`
	Decode  []struct {
		Name      string          `json:"name"`
		Payload   json.RawMessage `json:"payload"`
		Plaintext []byte          `json:"plaintext"`
	} `json:"decode"`
	Reject []struct {
		Name    string          `json:"name"`
		Payload json.RawMessage `json:"payload"`
		Error   string          `json:"error"`
	} `json:"reject"`
}

func TestVectors(t *testing.T) {
	b, err := os.ReadFile("../testdata/codec/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var file vectorFile
	if err := json.Unmarshal(b, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Decode) == 0 || len(file.Reject) == 0 {
		t.Fatalf("사례가 비어 있음: decode %d, reject %d", len(file.Decode), len(file.Reject))
	}
	c, err := Load(writeFile(t, string(file.Keyring)))
	if err != nil {
		t.Fatal(err)
	}
	var ring struct{ Keys map[string][]byte }
	if err := json.Unmarshal(file.Keyring, &ring); err != nil {
		t.Fatal(err)
	}
	payload := func(t *testing.T, raw json.RawMessage) *commonpb.Payload {
		t.Helper()
		p := &commonpb.Payload{}
		if err := protojson.Unmarshal(raw, p); err != nil {
			t.Fatal(err)
		}
		return p
	}

	for _, v := range file.Decode {
		t.Run(v.Name, func(t *testing.T) {
			p := payload(t, v.Payload)
			want := &commonpb.Payload{}
			if err := proto.Unmarshal(v.Plaintext, want); err != nil {
				t.Fatal(err)
			}
			got, err := c.Decode([]*commonpb.Payload{p})
			if err != nil {
				t.Fatal(err)
			}
			if !proto.Equal(got[0], want) {
				t.Errorf("복호화한 값 %v, 기대값 %v", got[0], want)
			}
			// 구현을 거치지 않고 문서의 형식대로 다시 암호화한다.
			id := string(p.Metadata["encryption-key-id"])
			block, err := aes.NewCipher(ring.Keys[id])
			if err != nil {
				t.Fatal(err)
			}
			gcm, err := cipher.NewGCM(block)
			if err != nil {
				t.Fatal(err)
			}
			nonce := p.Data[:12]
			sealed := gcm.Seal(bytes.Clone(nonce), nonce, v.Plaintext, []byte("bot-loop/temporal-payload/v1\x00"+id))
			if !bytes.Equal(sealed, p.Data) {
				t.Errorf("다시 암호화한 값이 벡터와 다름\n%x\n%x", sealed, p.Data)
			}
		})
	}
	kinds := map[string]func(error) bool{
		"not_encrypted":  func(err error) bool { return errors.Is(err, ErrNotEncrypted) },
		"authentication": func(err error) bool { return errors.Is(err, ErrAuthentication) },
		"unknown_key":    isUnknownKey,
	}
	for _, v := range file.Reject {
		t.Run(v.Name, func(t *testing.T) {
			is, ok := kinds[v.Error]
			if !ok {
				t.Fatalf("모르는 판정 %q", v.Error)
			}
			if err := wantDecodeError(t, c, payload(t, v.Payload)); !is(err) {
				t.Errorf("오류 %v, 기대값 %s", err, v.Error)
			}
		})
	}
}

func TestEncode_RoundTrip(t *testing.T) {
	c := load(t, "a")
	in := []*commonpb.Payload{
		plainPayload(`{"body":"배포 확인"}`),
		{Metadata: map[string][]byte{"encoding": []byte("binary/null"), "추가": {0xff, 0x00}}},
		{Metadata: map[string][]byte{"encoding": []byte("binary/plain")}, Data: []byte{0x00, 0xff, 0x80}},
		{},
	}
	var before []proto.Message
	for _, p := range in {
		before = append(before, proto.Clone(p))
	}
	sealed, err := c.Encode(in)
	if err != nil {
		t.Fatal(err)
	}
	sealedBefore := proto.Clone(&commonpb.Payloads{Payloads: sealed})
	got, err := c.Decode(sealed)
	if err != nil {
		t.Fatal(err)
	}
	if len(sealed) != len(in) || len(got) != len(in) {
		t.Fatalf("길이 %d와 %d, 기대값 %d", len(sealed), len(got), len(in))
	}
	for i := range in {
		if !proto.Equal(in[i], before[i]) {
			t.Errorf("%d: Encode가 받은 페이로드를 고침", i)
		}
		if !proto.Equal(got[i], before[i]) {
			t.Errorf("%d: %v, 기대값 %v", i, got[i], before[i])
		}
		meta := sealed[i].Metadata
		if len(meta) != 2 || string(meta["encoding"]) != "binary/aes256gcm-v1" || string(meta["encryption-key-id"]) != "a" {
			t.Errorf("%d: 바깥 메타데이터 %q", i, meta)
		}
		if size := proto.Size(in[i]); len(sealed[i].Data) != size+28 {
			t.Errorf("%d: 암호문 %d바이트, 원문 %d바이트", i, len(sealed[i].Data), size)
		}
	}
	if !proto.Equal(&commonpb.Payloads{Payloads: sealed}, sealedBefore) {
		t.Error("Decode가 받은 페이로드를 고침")
	}
}

func TestEncode_NonceNeverRepeats(t *testing.T) {
	const workers, each = 8, 100_000 / 8
	codecs := []*Codec{load(t, "a"), load(t, "a")}
	p := []*commonpb.Payload{plainPayload("같은 값")}
	nonces := make([][][12]byte, workers)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			for range each {
				out, err := codecs[w%len(codecs)].Encode(p)
				if err != nil {
					t.Error(err)
					return
				}
				nonces[w] = append(nonces[w], [12]byte(out[0].Data))
			}
		})
	}
	wg.Wait()
	seen := make(map[[12]byte]bool, workers*each)
	for _, list := range nonces {
		for _, n := range list {
			if seen[n] {
				t.Fatalf("nonce %x가 두 번 나옴", n)
			}
			seen[n] = true
		}
	}
	if len(seen) != workers*each {
		t.Errorf("nonce %d개, 기대값 %d", len(seen), workers*each)
	}
}

func TestDecode_RejectsTampering(t *testing.T) {
	c := load(t, "a")
	sealed := encode(t, c, plainPayload("값"))
	reject := func(name string, data []byte) {
		p := proto.CloneOf(sealed)
		p.Data = data
		if err := wantDecodeError(t, c, p); !errors.Is(err, ErrAuthentication) {
			t.Errorf("%s: 오류 %v", name, err)
		}
	}
	for i := range sealed.Data {
		data := bytes.Clone(sealed.Data)
		data[i] ^= 1
		reject(fmt.Sprintf("%d번째 바이트", i), data)
	}
	for n := range sealed.Data {
		reject(fmt.Sprintf("앞 %d바이트", n), sealed.Data[:n])
	}
	reject("뒤에 더함", append(bytes.Clone(sealed.Data), 0))
}

func TestDecode_RejectsUnknownKey(t *testing.T) {
	c := load(t, "a")
	good := encode(t, c, plainPayload("값"))
	for name, edit := range map[string]func(map[string][]byte){
		"모르는 id": func(m map[string][]byte) { m[MetadataKeyID] = []byte("b") },
		"빈 id":   func(m map[string][]byte) { m[MetadataKeyID] = nil },
		"id 없음":  func(m map[string][]byte) { delete(m, MetadataKeyID) },
	} {
		t.Run(name, func(t *testing.T) {
			p := proto.CloneOf(good)
			edit(p.Metadata)
			if err := wantDecodeError(t, c, good, p); !isUnknownKey(err) {
				t.Errorf("오류 %v", err)
			}
		})
	}
	t.Run("다른 키로 쓴 값", func(t *testing.T) {
		if err := wantDecodeError(t, c, encode(t, load(t, "b"), plainPayload("값"))); !isUnknownKey(err) {
			t.Errorf("오류 %v", err)
		}
	})
}

func TestUnknownKeyError_LimitsKeyID(t *testing.T) {
	text := (&UnknownKeyError{strings.Repeat("a", 100) + "\n"}).Error()
	if strings.Count(text, "a") != 64 || strings.Contains(text, "\n") {
		t.Errorf("오류 문구 %q", text)
	}
}

func TestDecode_RejectsPlaintext(t *testing.T) {
	c := load(t, "a")
	for name, p := range map[string]*commonpb.Payload{
		"json/plain":  plainPayload("값"),
		"encoding 없음": {Data: []byte("값")},
		"nil":         nil,
	} {
		t.Run(name, func(t *testing.T) {
			if err := wantDecodeError(t, c, p); !errors.Is(err, ErrNotEncrypted) {
				t.Errorf("오류 %v", err)
			}
		})
	}
}

func TestDecode_RejectsNonPayload(t *testing.T) {
	c := load(t, "a")
	p := encode(t, c, plainPayload("값"))
	p.Data = c.keys["a"].Seal(nil, nil, []byte{0xff}, additionalData("a"))
	if err := wantDecodeError(t, c, p); errors.Is(err, ErrAuthentication) || errors.Is(err, ErrNotEncrypted) || isUnknownKey(err) {
		t.Errorf("오류 %v", err)
	}
}

func TestZeroCodec_Fails(t *testing.T) {
	var c Codec
	if out, err := c.Encode([]*commonpb.Payload{plainPayload("값")}); out != nil || !isUnknownKey(err) {
		t.Errorf("Encode: 결과 %v, 오류 %v", out, err)
	}
	if err := wantDecodeError(t, &c, encode(t, load(t, "a"), plainPayload("값"))); !isUnknownKey(err) {
		t.Errorf("Decode: 오류 %v", err)
	}
	if err := wantDecodeError(t, &c, plainPayload("값")); !errors.Is(err, ErrNotEncrypted) {
		t.Errorf("평문 Decode: 오류 %v", err)
	}
}

func TestFormat_HidesKeys(t *testing.T) {
	c := load(t, "a", "b")
	const want = `codec(write="a" keys=["a" "b"])`
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%d", "%x"} {
		if got := fmt.Sprintf(verb, c); got != want {
			t.Errorf("%s 포인터: %s", verb, got)
		}
		if got := fmt.Sprintf(verb, *c); got != want {
			t.Errorf("%s 값: %s", verb, got)
		}
	}
	var b bytes.Buffer
	for _, h := range []slog.Handler{slog.NewTextHandler(&b, nil), slog.NewJSONHandler(&b, nil)} {
		slog.New(h).Info("코덱", "포인터", c, "값", *c)
	}
	for _, id := range []string{"a", "b"} {
		key := testKey(id)
		for _, secret := range []string{string(key), base64.StdEncoding.EncodeToString(key), hex.EncodeToString(key)} {
			if strings.Contains(b.String(), secret) {
				t.Errorf("slog 출력에 키가 있음: %s", b.String())
			}
		}
	}
}

func TestRotation_AdjacentStages(t *testing.T) {
	stages := []*Codec{load(t, "old"), load(t, "old", "new"), load(t, "new", "old"), load(t, "new")}
	reads := func(writer, reader *Codec) error {
		_, err := reader.Decode([]*commonpb.Payload{encode(t, writer, plainPayload("값"))})
		return err
	}
	for i := range len(stages) - 1 {
		if err := reads(stages[i], stages[i+1]); err != nil {
			t.Errorf("%d단계가 쓴 값을 %d단계가 읽지 못함: %v", i, i+1, err)
		}
		if err := reads(stages[i+1], stages[i]); err != nil {
			t.Errorf("%d단계가 쓴 값을 %d단계가 읽지 못함: %v", i+1, i, err)
		}
	}
	if err := reads(stages[2], stages[0]); !isUnknownKey(err) {
		t.Errorf("1단계를 건너뛴 0단계의 오류 %v", err)
	}
}
