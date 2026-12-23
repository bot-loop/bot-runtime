package wltoken

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/pem"
	"strings"
	"testing"
)

func TestKeys_Rejects(t *testing.T) {
	a, b := rfcKeys(t)
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edPublic, edPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := base64.StdEncoding.DecodeString(a.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	reject := func(name, input string, err error) {
		t.Helper()
		if code(err) != "invalid" {
			t.Errorf("%s: 오류 %v, 기대값은 *InvalidError", name, err)
			return
		}
		for _, word := range strings.Fields(input) {
			if len(word) > 6 && word != "PRIVATE" && word != "PUBLIC" && strings.Contains(err.Error(), word) {
				t.Errorf("%s: 오류 문구 %q에 입력 %q가 있음", name, err, word)
			}
		}
	}

	for name, key := range map[string]string{
		"빈 파일":         "",
		"줄바꿈만 있음":      "\n",
		"base64가 아님":   "secret-value",
		"PKCS#8이 아님":   base64.StdEncoding.EncodeToString([]byte("secret-value")),
		"PEM":          string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"두 줄로 나눔":      a.PrivateKey[:64] + "\n" + a.PrivateKey[64:],
		"줄바꿈이 둘":       a.PrivateKey + "\n\n",
		"P-384":        privateLine(t, p384),
		"Ed25519":      privateLine(t, edPrivate),
		"공개 키를 넣음":     strings.Join(strings.Split(a.PublicKey, "\n")[1:3], ""),
		"base64 앞의 빈칸": " " + a.PrivateKey,
	} {
		_, err := NewSigner([]byte(key), nil)
		reject("서명 키 "+name, key, err)
	}

	broken := strings.Replace(a.PublicKey, "\n", "\n!", 1)
	for name, keys := range map[string]string{
		"빈 파일":         "",
		"PEM이 아님":      "secret-value",
		"P-384":        publicPEM(t, &p384.PublicKey),
		"Ed25519":      publicPEM(t, edPublic),
		"둘째가 P-384":    a.PublicKey + publicPEM(t, &p384.PublicKey),
		"개인 키 블록":      string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"둘째가 개인 키 블록":  a.PublicKey + string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"종류가 다른 블록":    strings.ReplaceAll(a.PublicKey, "PUBLIC KEY", "CERTIFICATE"),
		"DER이 아닌 블록":   string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: []byte("secret-value")})),
		"뒤에 글자":        a.PublicKey + "secret-value\n",
		"앞에 글자":        "secret-value\n" + a.PublicKey,
		"사이에 글자":       a.PublicKey + "secret-value\n" + b.PublicKey,
		"첫 블록이 깨짐":     broken + b.PublicKey,
		"끝 블록이 깨짐":     a.PublicKey + broken,
		"끝 블록의 끝줄이 없음": a.PublicKey + strings.Split(b.PublicKey, "-----END")[0],
	} {
		_, err := NewVerifier([]byte(keys), Audience)
		reject("공개 키 "+name, keys, err)
	}
	_, err = NewVerifier([]byte(a.PublicKey), "")
	reject("빈 대상", "", err)
}
