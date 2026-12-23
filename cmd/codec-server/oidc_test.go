package main

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bot-loop/bot-runtime/codec"
	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/coreos/go-oidc/v3/oidc/oidctest"
)

const audience = "codec-server"

// issuer는 테스트용 토큰 발급자다.
type issuer struct {
	url string
	key *rsa.PrivateKey
}

func newIssuer(t testing.TB) issuer {
	t.Helper()
	key := newKey(t)
	s := &oidctest.Server{PublicKeys: []oidctest.PublicKey{{PublicKey: key.Public(), KeyID: "k1", Algorithm: oidc.RS256}}}
	server := httptest.NewServer(s)
	t.Cleanup(server.Close)
	s.SetIssuer(server.URL)
	return issuer{server.URL, key}
}

func newKey(t testing.TB) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// claims는 통과하는 클레임에 edit을 적용한 JSON이다.
func (i issuer) claims(t testing.TB, edit map[string]any) string {
	t.Helper()
	claims := map[string]any{
		"iss": i.url, "aud": audience, "sub": "user-1", "groups": []string{"staff", "bot-operators"},
		"exp": time.Now().Add(time.Hour).Unix(),
	}
	for key, value := range edit {
		claims[key] = value
	}
	b, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func (i issuer) token(t testing.TB, edit map[string]any) string {
	t.Helper()
	return oidctest.SignIDToken(i.key, "k1", oidc.RS256, i.claims(t, edit))
}

func TestAuthenticator(t *testing.T) {
	i := newIssuer(t)
	authenticate, err := newAuthenticator(t.Context(), i.url, audience, []string{"admins", "bot-operators"})
	if err != nil {
		t.Fatal(err)
	}
	good := i.token(t, nil)
	raw := base64.RawURLEncoding.EncodeToString
	unsigned := raw([]byte(`{"alg":"none"}`)) + "." + raw([]byte(i.claims(t, nil))) + "."
	parts := strings.Split(good, ".")
	swapped := parts[0] + "." + raw([]byte(i.claims(t, map[string]any{"sub": "admin"}))) + "." + parts[2]

	for name, c := range map[string]struct {
		header, subject string
		ok, forbidden   bool
	}{
		"정상":            {"Bearer " + good, "user-1", true, false},
		"소문자 bearer":    {"bearer " + good, "user-1", true, false},
		"대상이 여럿":        {"Bearer " + i.token(t, map[string]any{"aud": []string{"other", audience}}), "user-1", true, false},
		"헤더 없음":         {"", "", false, false},
		"토큰 없음":         {"Bearer ", "", false, false},
		"다른 인증 방식":      {"Basic " + good, "", false, false},
		"JWT가 아님":       {"Bearer opaque", "", false, false},
		"다른 키의 서명":      {"Bearer " + oidctest.SignIDToken(newKey(t), "k1", oidc.RS256, i.claims(t, nil)), "", false, false},
		"본문을 바꿈":        {"Bearer " + swapped, "", false, false},
		"alg none":      {"Bearer " + unsigned, "", false, false},
		"다른 발급자":        {"Bearer " + i.token(t, map[string]any{"iss": "https://other.example.com"}), "", false, false},
		"다른 대상":         {"Bearer " + i.token(t, map[string]any{"aud": "other"}), "", false, false},
		"만료":            {"Bearer " + i.token(t, map[string]any{"exp": time.Now().Add(-time.Minute).Unix()}), "", false, false},
		"만료 시각 없음":      {"Bearer " + i.token(t, map[string]any{"exp": nil}), "", false, false},
		"다른 그룹":         {"Bearer " + i.token(t, map[string]any{"groups": []string{"staff"}}), "user-1", false, true},
		"groups 없음":     {"Bearer " + i.token(t, map[string]any{"groups": nil}), "user-1", false, true},
		"목록이 아닌 groups": {"Bearer " + i.token(t, map[string]any{"groups": "bot-operators"}), "user-1", false, true},
	} {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequest("POST", "/decode", nil)
			if c.header != "" {
				r.Header.Set("Authorization", c.header)
			}
			// 프록시가 붙이는 헤더가 있어도 결과가 같다.
			r.Header.Set("X-Forwarded-User", "admin")
			r.Header.Set("X-Forwarded-Groups", "admins")
			subject, err := authenticate(r)
			if subject != c.subject || (err == nil) != c.ok || errors.Is(err, codec.ErrForbidden) != c.forbidden {
				t.Errorf("sub %q, 오류 %v", subject, err)
			}
		})
	}
}

func TestAuthenticator_UnreachableIssuer(t *testing.T) {
	server := httptest.NewServer(nil)
	server.Close()
	if a, err := newAuthenticator(t.Context(), server.URL, audience, []string{"admins"}); err == nil || a != nil {
		t.Errorf("오류 %v, 기대값은 발급자 조회 실패", err)
	}
}
