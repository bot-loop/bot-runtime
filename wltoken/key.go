package wltoken

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
)

// readPrivateKey는 PKCS#8 DER을 한 줄 base64로 적은 P-256 키를 읽는다.
func readPrivateKey(data []byte) (*ecdsa.PrivateKey, error) {
	data = bytes.TrimSuffix(data, []byte("\n"))
	if bytes.ContainsAny(data, "\r\n") { // base64 패키지는 줄바꿈을 무시한다
		return nil, &InvalidError{"서명 키가 한 줄이 아님"}
	}
	der, err := base64.StdEncoding.Strict().DecodeString(string(data))
	if err != nil {
		return nil, &InvalidError{"서명 키가 base64가 아님"}
	}
	parsed, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, &InvalidError{"서명 키가 PKCS#8이 아님"}
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, &InvalidError{"서명 키가 P-256이 아님"}
	}
	return key, nil
}

// readPublicKeys는 PUBLIC KEY 블록을 이어 붙인 PEM을 kid별 키로 읽는다.
func readPublicKeys(data []byte) (map[string]*ecdsa.PublicKey, error) {
	const begin = "-----BEGIN "
	blocks := bytes.Count(data, []byte(begin))
	if blocks == 0 {
		return nil, &InvalidError{"공개 키가 없음"}
	}
	keys := map[string]*ecdsa.PublicKey{}
	rest := bytes.TrimSpace(data)
	for ; len(rest) > 0; blocks-- {
		// pem.Decode는 블록 밖의 글자와 깨진 블록을 말없이 건너뛴다.
		block, after := pem.Decode(rest)
		if block == nil || !bytes.HasPrefix(rest, []byte(begin)) {
			return nil, &InvalidError{"공개 키 파일에 PEM 블록이 아닌 글자가 있음"}
		}
		if block.Type != "PUBLIC KEY" {
			return nil, &InvalidError{"PUBLIC KEY가 아닌 PEM 블록이 있음"}
		}
		parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return nil, &InvalidError{"공개 키를 읽을 수 없음"}
		}
		key, ok := parsed.(*ecdsa.PublicKey)
		if !ok || key.Curve != elliptic.P256() {
			return nil, &InvalidError{"공개 키가 P-256이 아님"}
		}
		kid, err := keyID(key)
		if err != nil {
			return nil, err
		}
		keys[kid] = key
		rest = bytes.TrimSpace(after)
	}
	if blocks != 0 {
		return nil, &InvalidError{"깨진 PEM 블록이 있음"}
	}
	return keys, nil
}

// keyID는 P-256 공개 키의 RFC 7638 지문이다.
func keyID(key *ecdsa.PublicKey) (string, error) {
	point, err := key.Bytes() // 0x04, x 32바이트, y 32바이트
	if err != nil {
		return "", &InvalidError{"공개 키가 곡선 위의 점이 아님"}
	}
	encode := base64.RawURLEncoding.EncodeToString
	sum := sha256.Sum256([]byte(`{"crv":"P-256","kty":"EC","x":"` + encode(point[1:33]) + `","y":"` + encode(point[33:]) + `"}`))
	return encode(sum[:]), nil
}
