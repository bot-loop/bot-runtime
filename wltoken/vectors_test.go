package wltoken

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"maps"
	"math/big"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bot-loop/bot-runtime/schema"
)

var update = flag.Bool("update", false, "testdata/wltoken/vectors.json을 다시 만든다")

const vectorsFile = "../testdata/wltoken/vectors.json"

// issued는 벡터의 iat다. 2026-12-23T04:33:20Z.
const issued = 1798000400

type vectorFile struct {
	Audience string      `json:"audience"`
	Keys     []vectorKey `json:"keys"`
	Vectors  []vector    `json:"vectors"`
}

type vectorKey struct {
	Name       string `json:"name"`
	KID        string `json:"kid"`
	PublicKey  string `json:"public_key"`  // NewVerifier에 넘기는 PEM
	PrivateKey string `json:"private_key"` // NewSigner에 넘기는 한 줄 base64
}

type vector struct {
	Name    string         `json:"name"`
	Token   string         `json:"token"`
	Now     int64          `json:"now"`
	Trusted []string       `json:"trusted"`
	Bot     string         `json:"bot,omitempty"`
	Expect  string         `json:"expect"`
	Claims  map[string]any `json:"claims,omitempty"`
}

type testKey struct {
	vectorKey
	private *ecdsa.PrivateKey
}

// newTestKey의 x, y, d는 RFC에 적힌 JWK 값이다.
func newTestKey(t *testing.T, name, x, y, d string) testKey {
	t.Helper()
	raw := func(s string) []byte {
		data, err := base64.RawURLEncoding.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	private, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), raw(d))
	if err != nil {
		t.Fatal(err)
	}
	point, err := private.PublicKey.Bytes()
	if err != nil || !bytes.Equal(point, slices.Concat([]byte{4}, raw(x), raw(y))) {
		t.Fatalf("%s: d와 x, y가 한 쌍이 아님 (%v)", name, err)
	}
	thumbprint := sha256.Sum256([]byte(`{"crv":"P-256","kty":"EC","x":"` + x + `","y":"` + y + `"}`))
	return testKey{vectorKey{
		Name: name, KID: encode(thumbprint[:]),
		PublicKey: publicPEM(t, &private.PublicKey), PrivateKey: privateLine(t, private),
	}, private}
}

func publicPEM(t *testing.T, key any) string {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

func privateLine(t *testing.T, key any) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(der)
}

// rfcKeys는 공개 시험 키다. RFC 7515 A.3과 RFC 7517 A.2.
func rfcKeys(t *testing.T) (a, b testKey) {
	t.Helper()
	return newTestKey(t, "rfc7515-a3", "f83OJ3D2xF1Bg8vub9tLe1gHMzV76e8Tus9uPHvRVEU",
			"x_FEzRu9m36HLN_tue659LNpXW6pCyStikYjKIWI5a0", "jpsQnnGQmL-YBIffH1136cspYG6-0iY7X1fCE9-E9LI"),
		newTestKey(t, "rfc7517-a2", "MKBCTNIcKUSDii11ySs3526iDZ8AiTo7Tu6KPAqv7D4",
			"4Etl6SRW2YiLUrN5vfvVHuhp7x8PxltmWWlbbM4IFyM", "870MB6gfuTJ4HtUnUvYMyJpr5eUZNP4Bk43bVdj3eAE")
}

func encode(data []byte) string { return base64.RawURLEncoding.EncodeToString(data) }

func marshal(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// ecdsaSign은 RFC 6979로 서명한다. 난수를 쓰지 않아 벡터를 다시 만들어도 같다.
func ecdsaSign(t *testing.T, key *ecdsa.PrivateKey, hash crypto.Hash, size int, text string) []byte {
	t.Helper()
	h := hash.New()
	h.Write([]byte(text))
	der, err := key.Sign(nil, h.Sum(nil), hash)
	if err != nil {
		t.Fatal(err)
	}
	var rs struct{ R, S *big.Int }
	if _, err := asn1.Unmarshal(der, &rs); err != nil {
		t.Fatal(err)
	}
	return slices.Concat(rs.R.FillBytes(make([]byte, size)), rs.S.FillBytes(make([]byte, size)))
}

type object = map[string]any

// edited는 base에 change를 덮어쓴 사본이다. 값이 nil이면 그 키를 지운다.
func edited(base, change object) object {
	out := maps.Clone(base)
	for key, value := range change {
		if value == nil {
			delete(out, key)
		} else {
			out[key] = value
		}
	}
	return out
}

func signES256(t *testing.T, key testKey, header, claims object) string {
	t.Helper()
	return signText(t, key, encode(marshal(t, header))+"."+encode(marshal(t, claims)))
}

// signText는 헤더와 claim을 이미 인코딩한 text에 서명을 붙인다.
func signText(t *testing.T, key testKey, text string) string {
	t.Helper()
	return text + "." + encode(ecdsaSign(t, key.private, crypto.SHA256, 32, text))
}

// spareBits는 끝 글자의 남는 비트만 1로 바꾼다. 비트를 무시하는 디코더는 같은 바이트로 읽는다.
func spareBits(t *testing.T, segment string) string {
	t.Helper()
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	if len(segment)%4 == 0 {
		t.Fatal("남는 비트가 없는 조각")
	}
	end := len(segment) - 1
	out := segment[:end] + string(alphabet[strings.IndexByte(alphabet, segment[end])+1])
	want, err := base64.RawURLEncoding.DecodeString(segment)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := base64.RawURLEncoding.DecodeString(out); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("남는 비트만 바뀌지 않음 (%v)", err)
	}
	return out
}

// spaced는 끝에 남는 비트가 생길 때까지 JSON 뒤에 빈칸을 붙여 인코딩한다.
func spaced(data []byte) string {
	for len(data)%3 == 0 {
		data = append(data, ' ')
	}
	return encode(data)
}

func numbered(prefix string, n, length int) []string {
	names := make([]string, n)
	for i := range names {
		name := fmt.Sprintf("%s%02d_", prefix, i)
		names[i] = name + strings.Repeat("x", length-len(name))
	}
	return names
}

func makeVectors(t *testing.T) vectorFile {
	t.Helper()
	a, b := rfcKeys(t)
	const (
		user  = "slack:T0EXAMPLE/U0EXAMPLE"
		other = "slack:T0EXAMPLE/U0OTHER"
		now   = issued + 10
	)
	header := object{"alg": "ES256", "typ": "wltoken.v1+jwt", "kid": a.KID}
	human := object{
		"iss": "bot-runtime", "aud": []string{"ontology"}, "sub": "bot:doc-answer",
		"iat": issued, "exp": issued + 120, "jti": "EXAMPLEEXAMPLEEXAMPLEEXAMP",
		"bot_version": "0123456789abcdef", "trace_id": "0af7651916cd43dd8448eb211c80319c",
		"trigger": "human", "on_behalf_of": user, "act_chain": []string{user, "bot:doc-answer"},
		"owner": "docs-team", "data_scope": "internal", "scope": "query", "queries": []string{"open_issues"},
	}
	propose := edited(human, object{"scope": "propose", "queries": nil, "actions": []string{"create_issue"}})
	schedule := edited(human, object{"trigger": "schedule", "on_behalf_of": nil, "act_chain": []string{"bot:doc-answer"}})
	call := edited(human, object{"sub": "bot:doc-search", "trigger": "bot", "act_chain": []string{user, "bot:doc-answer", "bot:doc-search"}})
	// chain은 요청자로 시작해 doc-answer로 끝나는 n개짜리 사슬이다.
	chain := func(n int) []string {
		actors := []string{user}
		for i := range n - 2 {
			actors = append(actors, fmt.Sprintf("bot:caller-%d", i+1))
		}
		return append(actors, "bot:doc-answer")
	}
	sign := func(claims object) string { return signES256(t, a, header, claims) }
	withHeader := func(change object) string { return signES256(t, a, edited(header, change), human) }
	// swapped는 서명을 그대로 두고 claim만 바꾼다.
	swapped := func(change object) string {
		parts := strings.Split(sign(human), ".")
		return parts[0] + "." + encode(marshal(t, edited(human, change))) + "." + parts[2]
	}

	var vectors []vector
	add := func(v vector) {
		if v.Now == 0 {
			v.Now = now
		}
		if v.Trusted == nil {
			v.Trusted = []string{a.Name}
		}
		vectors = append(vectors, v)
	}
	ok := func(v vector, claims object) {
		v.Token, v.Expect, v.Claims = sign(claims), "ok", claims
		add(v)
	}
	invalid := func(name string, base, change object) {
		add(vector{Name: name, Token: sign(edited(base, change)), Expect: "invalid"})
	}

	ok(vector{Name: "사람 요청 질의"}, human)
	ok(vector{Name: "예약"}, schedule)
	ok(vector{Name: "요청자 없는 끼어들기"}, edited(schedule, object{"trigger": "interject"}))
	ok(vector{Name: "봇이 봇을 부름"}, call)
	ok(vector{Name: "제안"}, propose)
	ok(vector{Name: "승인 뒤 실행"}, edited(propose, object{"approval_id": "proposal-0001"}))
	add(vector{Name: "모르는 claim", Token: sign(edited(human, object{"added_later": object{"a": 1}})), Expect: "ok", Claims: human})
	// 대소문자가 다르면 다른 이름이라 모르는 claim이다. 이름을 접어 비교하는 디코더는 뒤의 값으로 덮어쓴다.
	humanJSON := string(marshal(t, human))
	add(vector{Name: "대소문자만 다른 claim", Token: signText(t, a, encode(marshal(t, header))+"."+
		encode([]byte(humanJSON[:len(humanJSON)-1]+`,"Owner":"ops-team"}`))), Expect: "ok", Claims: human})
	ok(vector{Name: "사슬이 9개"}, edited(human, object{"act_chain": chain(9)}))
	ok(vector{Name: "만료 1초 전", Now: issued + 119}, human)
	ok(vector{Name: "iat가 30초 뒤", Now: issued - 30}, human)
	ok(vector{Name: "유효 시간 정확히 24시간"}, edited(human, object{"exp": issued + 86400}))
	ok(vector{Name: "교체 중 옛 키", Trusted: []string{b.Name, a.Name}}, human)
	ok(vector{Name: "같은 봇", Bot: "doc-answer"}, human)

	add(vector{Name: "now와 exp가 같음", Token: sign(human), Now: issued + 120, Expect: "expired"})
	add(vector{Name: "만료 한 시간 뒤", Token: sign(human), Now: issued + 3720, Expect: "expired"})
	add(vector{Name: "다른 대상", Token: sign(edited(human, object{"aud": []string{"approval"}})), Expect: "audience"})
	add(vector{Name: "다른 봇", Token: sign(human), Bot: "doc-search", Expect: "other_bot"})
	add(vector{Name: "사슬에만 있는 봇", Token: sign(call), Bot: "doc-answer", Expect: "other_bot"})

	none := encode(marshal(t, edited(header, object{"alg": "none"}))) + "." + encode(marshal(t, human))
	add(vector{Name: "alg none", Token: none + ".", Expect: "untrusted"})
	hs256 := encode(marshal(t, edited(header, object{"alg": "HS256"}))) + "." + encode(marshal(t, human))
	mac := hmac.New(sha256.New, []byte(a.PublicKey))
	mac.Write([]byte(hs256))
	add(vector{Name: "공개 키를 비밀값으로 쓴 HS256", Token: hs256 + "." + encode(mac.Sum(nil)), Expect: "untrusted"})
	es384 := encode(marshal(t, edited(header, object{"alg": "ES384"}))) + "." + encode(marshal(t, human))
	add(vector{Name: "P-256 키로 만든 ES384", Token: es384 + "." + encode(ecdsaSign(t, a.private, crypto.SHA384, 48, es384)), Expect: "untrusted"})
	add(vector{Name: "다른 typ", Token: withHeader(object{"typ": "JWT"}), Expect: "untrusted"})
	add(vector{Name: "typ 없음", Token: withHeader(object{"typ": nil}), Expect: "untrusted"})
	add(vector{Name: "crit", Token: withHeader(object{"crit": []string{"exp"}}), Expect: "untrusted"})
	add(vector{Name: "모르는 kid", Token: withHeader(object{"kid": "unknown"}), Expect: "untrusted"})
	add(vector{Name: "kid 없음", Token: withHeader(object{"kid": nil}), Expect: "untrusted"})
	add(vector{Name: "다른 키의 서명", Token: signES256(t, b, header, human), Trusted: []string{a.Name, b.Name}, Expect: "untrusted"})
	add(vector{Name: "교체 뒤 지운 키", Token: sign(human), Trusted: []string{b.Name}, Expect: "untrusted"})
	add(vector{Name: "사슬을 바꿈", Token: swapped(object{"act_chain": []string{user, "bot:ops-board", "bot:doc-answer"}}), Expect: "untrusted"})
	add(vector{Name: "요청자를 바꿈", Token: swapped(object{"on_behalf_of": other, "act_chain": []string{other, "bot:doc-answer"}}), Expect: "untrusted"})

	valid := sign(human)
	add(vector{Name: "조각이 둘", Token: valid[:strings.LastIndex(valid, ".")], Expect: "invalid"})
	text, signature := valid[:strings.LastIndex(valid, ".")+1], valid[strings.LastIndex(valid, ".")+1:]
	add(vector{Name: "서명 끝 글자의 남는 비트", Token: text + spareBits(t, signature), Expect: "invalid"})
	// 두 조각은 바꾼 글자에 서명해 서명 확인으로는 걸리지 않는다.
	headerPart, humanPart := spaced(marshal(t, header)), spaced(marshal(t, human))
	add(vector{Name: "헤더 끝 글자의 남는 비트", Token: signText(t, a, spareBits(t, headerPart)+"."+humanPart), Expect: "invalid"})
	add(vector{Name: "claim 끝 글자의 남는 비트", Token: signText(t, a, headerPart+"."+spareBits(t, humanPart)), Expect: "invalid"})
	add(vector{Name: "서명 뒤의 줄바꿈", Token: valid + "\n", Expect: "invalid"})
	add(vector{Name: "서명 가운데의 줄바꿈", Token: text + signature[:43] + "\r\n" + signature[43:], Expect: "invalid"})
	add(vector{Name: "서명 뒤의 채움 문자", Token: valid + "==", Expect: "invalid"})
	invalid("4096바이트 초과", human, object{"queries": numbered("q", 50, 64)})
	invalid("다른 발급자", human, object{"iss": "bot-approval"})
	invalid("대상이 둘", human, object{"aud": []string{"ontology", "approval"}})
	invalid("문자열 aud", human, object{"aud": "ontology"})
	invalid("nbf가 1초 뒤", human, object{"nbf": now + 1})
	// 앞이나 뒤 어느 값을 써도 나머지 검사를 통과하므로 중복 확인만 걸러 낸다.
	repeated := func(name, extra string) {
		claims := "{" + extra + "," + humanJSON[1:]
		add(vector{Name: name, Token: signText(t, a, encode(marshal(t, header))+"."+encode([]byte(claims))), Expect: "invalid"})
	}
	repeated("중복 claim", `"owner":"ops-team"`)
	repeated("값이 같은 중복 claim", `"owner":"docs-team"`)
	repeated("모르는 claim 안의 중복 이름", `"added_later":{"a":1,"a":2}`)
	invalid("유효 시간 24시간 초과", human, object{"exp": issued + 86401})
	// iat가 앞서도 되는 30초 안이라 만료로는 걸리지 않는다.
	add(vector{Name: "exp와 iat가 같음", Token: sign(edited(human, object{"exp": issued})), Now: issued - 10, Expect: "invalid"})
	add(vector{Name: "iat가 31초 뒤", Token: valid, Now: issued - 31, Expect: "invalid"})
	invalid("소수 exp", human, object{"exp": issued + 120.5})
	invalid("사슬의 끝이 다른 봇", human, object{"act_chain": []string{user, "bot:doc-search"}})
	invalid("사슬의 처음이 다른 사람", human, object{"act_chain": []string{other, "bot:doc-answer"}})
	invalid("사슬에만 사람이 있음", schedule, object{"act_chain": []string{user, "bot:doc-answer"}})
	invalid("사슬의 중간에 사람이 있음", call, object{"act_chain": []string{user, other, "bot:doc-search"}})
	invalid("사슬이 10개", human, object{"act_chain": chain(10)})
	invalid("쉼표가 든 사슬", human, object{"on_behalf_of": user + ",bot:ops-board", "act_chain": []string{user + ",bot:ops-board", "bot:doc-answer"}})
	invalid("요청자 없는 human", schedule, object{"trigger": "human"})
	invalid("요청자 있는 schedule", human, object{"trigger": "schedule"})
	invalid("query에 actions", human, object{"actions": []string{"create_issue"}})
	invalid("propose에 actions 없음", propose, object{"actions": nil})
	invalid("모르는 scope", propose, object{"scope": "approve"})
	invalid("0뿐인 trace_id", human, object{"trace_id": strings.Repeat("0", 32)})
	for _, claim := range requiredClaims(t) {
		invalid(claim+" 없음", human, object{claim: nil})
	}
	return vectorFile{Audience: "ontology", Keys: []vectorKey{a.vectorKey, b.vectorKey}, Vectors: vectors}
}

func requiredClaims(t *testing.T) []string {
	t.Helper()
	var s struct {
		Required []string `json:"required"`
	}
	if err := json.Unmarshal([]byte(schema.WltokenV1), &s); err != nil || len(s.Required) == 0 {
		t.Fatalf("스키마의 required를 읽지 못함 (%v)", err)
	}
	return s.Required
}

// code는 오류를 벡터의 expect 값으로 바꾼다.
func code(err error) string {
	var invalid *InvalidError
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, ErrUntrusted):
		return "untrusted"
	case errors.Is(err, ErrExpired):
		return "expired"
	case errors.Is(err, ErrAudience):
		return "audience"
	case errors.Is(err, ErrOtherBot):
		return "other_bot"
	case errors.As(err, &invalid):
		return "invalid"
	default:
		return "모르는 오류: " + err.Error()
	}
}

func TestVectors(t *testing.T) {
	var made bytes.Buffer
	enc := json.NewEncoder(&made)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(makeVectors(t)); err != nil {
		t.Fatal(err)
	}
	if *update {
		if err := os.WriteFile(vectorsFile, made.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(vectorsFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, made.Bytes()) {
		t.Error("vectors.json이 생성 결과와 다름. go test ./wltoken -run TestVectors -update로 다시 만든다")
	}

	var file vectorFile
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Vectors) == 0 {
		t.Fatal("vectors가 비어 있음")
	}
	publicKeys := map[string]string{}
	for _, key := range file.Keys {
		publicKeys[key.Name] = key.PublicKey
		signer, err := NewSigner([]byte(key.PrivateKey), nil)
		if err != nil {
			t.Fatal(err)
		}
		if signer.kid != key.KID {
			t.Errorf("%s: kid %s, 기대값 %s", key.Name, signer.kid, key.KID)
		}
	}
	codes := []string{"ok", "untrusted", "expired", "audience", "other_bot", "invalid"}
	for _, v := range file.Vectors {
		t.Run(v.Name, func(t *testing.T) {
			if !slices.Contains(codes, v.Expect) {
				t.Fatalf("모르는 expect %q", v.Expect)
			}
			var trusted strings.Builder
			for _, name := range v.Trusted {
				trusted.WriteString(publicKeys[name])
			}
			verifier, err := NewVerifier([]byte(trusted.String()), file.Audience)
			if err != nil {
				t.Fatal(err)
			}
			c, err := verifier.Verify(v.Token, time.Unix(v.Now, 0))
			if err != nil && !reflect.DeepEqual(c, Claims{}) {
				t.Errorf("오류인데 claim이 있음: %+v", c)
			}
			if err == nil && v.Bot != "" {
				err = c.CheckBot(v.Bot)
			}
			if got := code(err); got != v.Expect {
				t.Fatalf("판정 %s(%v), 기대값 %s", got, err, v.Expect)
			}
			if v.Expect == "ok" {
				var got map[string]any
				if err := json.Unmarshal(marshal(t, c), &got); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got, v.Claims) {
					t.Errorf("claim %v, 기대값 %v", got, v.Claims)
				}
			}
		})
	}
}

// 오류 문구는 로그에 남으므로 토큰의 글자와 claim 값이 없어야 한다.
func TestVerify_ErrorHidesToken(t *testing.T) {
	a, _ := rfcKeys(t)
	verifier, err := NewVerifier([]byte(a.PublicKey), Audience)
	if err != nil {
		t.Fatal(err)
	}
	header := object{"alg": "ES256", "typ": Type, "kid": a.KID}
	for name, token := range map[string]string{
		"JWT가 아님":  "secret-value",
		"JSON이 아님": encode([]byte("secret-value")) + ".e30.AA",
		"claim 형식": signES256(t, a, header, object{"aud": Audience, "exp": issued, "sub": "secret-value"}),
		"claim 타입": signES256(t, a, header, object{"aud": Audience, "exp": issued, "act_chain": "secret-value"}),
	} {
		_, err := verifier.Verify(token, time.Unix(issued-10, 0))
		if code(err) != "invalid" || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "'s'") {
			t.Errorf("%s: 오류 %v", name, err)
		}
	}
}
