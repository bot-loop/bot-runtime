package codec

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
)

const keyBytes = 32

var keyID = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// KeyringError는 키 파일이 계약에 맞지 않을 때의 오류다. Reason에 키 값을 넣지 않는다.
type KeyringError struct{ Reason string }

func (e *KeyringError) Error() string { return "codec: 키 파일 오류: " + e.Reason }

// Load는 키 파일을 읽는다. path가 비었으면 *KeyringError다.
func Load(path string) (*Codec, error) {
	if path == "" {
		return nil, &KeyringError{"경로가 비어 있음"}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("codec: 키 파일을 읽지 못함: %w", err)
	}
	return parseKeyring(b)
}

func parseKeyring(b []byte) (*Codec, error) {
	var ring struct {
		Write string            `json:"write"`
		Keys  map[string]string `json:"keys"`
	}
	if err := json.Unmarshal(b, &ring, json.RejectUnknownMembers(true)); err != nil {
		return nil, &KeyringError{jsonReason(err)}
	}
	if len(ring.Keys) == 0 {
		return nil, &KeyringError{"keys가 비어 있음"}
	}
	c := &Codec{write: ring.Write, keys: make(map[string]cipher.AEAD, len(ring.Keys))}
	owner := make(map[string]string, len(ring.Keys))
	for _, id := range slices.Sorted(maps.Keys(ring.Keys)) {
		if !keyID.MatchString(id) {
			// id와 값을 바꿔 적었을 수 있어 받은 id를 적지 않는다.
			return nil, &KeyringError{"키 id가 " + keyID.String() + " 형식이 아님"}
		}
		value := ring.Keys[id]
		key, err := base64.StdEncoding.DecodeString(value)
		if err != nil || len(key) != keyBytes || base64.StdEncoding.EncodeToString(key) != value {
			return nil, &KeyringError{fmt.Sprintf("%q의 값이 base64로 적은 %d바이트가 아님", id, keyBytes)}
		}
		if other, ok := owner[value]; ok {
			return nil, &KeyringError{fmt.Sprintf("%q와 %q의 키가 같음", other, id)}
		}
		owner[value] = id
		block, err := aes.NewCipher(key)
		if err != nil {
			return nil, err
		}
		if c.keys[id], err = cipher.NewGCMWithRandomNonce(block); err != nil {
			return nil, err
		}
	}
	if _, ok := c.keys[ring.Write]; !ok {
		return nil, &KeyringError{"write가 keys에 없음"}
	}
	return c, nil
}

// jsonReason은 라이브러리의 오류 문구 대신 위치만 적는다. 문구에는 값의 일부가 들어갈 수 있다.
func jsonReason(err error) string {
	if e, ok := errors.AsType[*jsontext.SyntacticError](err); ok {
		return fmt.Sprintf("JSON 문법 오류나 중복 키(%d바이트 근처)", e.ByteOffset)
	}
	if e, ok := errors.AsType[*json.SemanticError](err); ok {
		return fmt.Sprintf("모르는 필드나 맞지 않는 형식(%d바이트 근처)", e.ByteOffset)
	}
	return "JSON을 읽지 못함"
}
