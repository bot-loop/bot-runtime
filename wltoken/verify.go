package wltoken

import (
	"crypto/ecdsa"
	"errors"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Verifier는 토큰의 서명, 만료, 대상, 형식을 확인한다.
type Verifier struct {
	keys     map[string]*ecdsa.PublicKey // kid가 키
	audience string
}

// NewVerifier의 publicKeys는 PUBLIC KEY 블록을 이어 붙인 PEM이다.
func NewVerifier(publicKeys []byte, audience string) (*Verifier, error) {
	if audience == "" {
		return nil, &InvalidError{"대상이 비어 있음"}
	}
	keys, err := readPublicKeys(publicKeys)
	if err != nil {
		return nil, err
	}
	return &Verifier{keys: keys, audience: audience}, nil
}

// Verify는 오류면 빈 Claims를 돌려준다. 결함이 여럿이면 먼저 걸린 것 하나의 오류다.
func (v *Verifier) Verify(compact string, now time.Time) (Claims, error) {
	if len(compact) > MaxBytes {
		return Claims{}, &InvalidError{"토큰이 4096바이트를 넘음"}
	}
	parser := jwt.NewParser(
		jwt.WithValidMethods([]string{jwt.SigningMethodES256.Alg()}),
		jwt.WithAudience(v.audience),
		jwt.WithTimeFunc(func() time.Time { return now }),
		jwt.WithStrictDecoding(),
	)
	if _, err := parser.Parse(compact, v.key); err != nil {
		return Claims{}, verifyError(err)
	}
	data, err := parser.DecodeSegment(strings.Split(compact, ".")[1])
	if err != nil {
		return Claims{}, &InvalidError{"JWT로 읽을 수 없음"}
	}
	c, err := readClaims(data)
	if err != nil {
		return Claims{}, err
	}
	if time.Unix(c.IssuedAt, 0).After(now.Add(ClockSkew)) {
		return Claims{}, &InvalidError{"iat가 검증 시각보다 30초 넘게 늦음"}
	}
	return c, nil
}

// key는 헤더를 확인하고 kid의 공개 키를 준다. 여기의 오류는 모두 ErrUntrusted가 된다.
func (v *Verifier) key(t *jwt.Token) (any, error) {
	if t.Header[jwt.HeaderType] != Type {
		return nil, errors.New("typ이 다름")
	}
	if _, ok := t.Header[jwt.HeaderCritical]; ok { // 파서는 crit를 확인하지 않는다
		return nil, errors.New("crit가 있음")
	}
	kid, _ := t.Header[jwt.HeaderKeyID].(string)
	key, ok := v.keys[kid]
	if !ok {
		return nil, errors.New("모르는 kid")
	}
	return key, nil
}

func verifyError(err error) error {
	switch {
	case errors.Is(err, jwt.ErrTokenUnverifiable), errors.Is(err, jwt.ErrTokenSignatureInvalid):
		return ErrUntrusted
	case errors.Is(err, jwt.ErrTokenExpired):
		return ErrExpired
	case errors.Is(err, jwt.ErrTokenInvalidAudience):
		return ErrAudience
	case errors.Is(err, jwt.ErrTokenMalformed):
		return &InvalidError{"JWT로 읽을 수 없음"} // err에는 토큰의 글자가 들어 있을 수 있다
	default:
		return &InvalidError{"시각이나 대상 claim이 없거나 형식이 틀림"}
	}
}
