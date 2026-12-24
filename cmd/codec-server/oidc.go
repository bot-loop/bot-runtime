package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/bot-loop/bot-runtime/codec"
	"github.com/coreos/go-oidc/v3/oidc"
)

// issuerTimeout은 발급자의 설정과 공개 키를 받는 요청 하나의 상한이다. 응답 제한 시간(10초)보다 짧다.
const issuerTimeout = 5 * time.Second

// newAuthenticator는 발급자의 설정을 읽고 토큰을 직접 확인하는 함수를 돌려준다. 프록시가 붙인 사용자 헤더는 보지 않는다.
func newAuthenticator(ctx context.Context, issuer, audience string, groups []string) (func(*http.Request) (string, error), error) {
	provider, err := oidc.NewProvider(oidc.ClientContext(ctx, &http.Client{Timeout: issuerTimeout}), issuer)
	if err != nil {
		return nil, fmt.Errorf("토큰 발급자 조회: %w", err)
	}
	verifier := provider.Verifier(&oidc.Config{ClientID: audience})
	return func(r *http.Request) (string, error) {
		scheme, raw, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		if !strings.EqualFold(scheme, "Bearer") || raw == "" {
			return "", errors.New("토큰 없음")
		}
		token, err := verifier.Verify(r.Context(), raw)
		if err != nil {
			return "", err
		}
		var claims struct {
			Groups []string `json:"groups"`
		}
		if err := token.Claims(&claims); err != nil {
			return token.Subject, fmt.Errorf("%w: groups 클레임이 문자열 목록이 아님", codec.ErrForbidden)
		}
		if !slices.ContainsFunc(claims.Groups, func(g string) bool { return slices.Contains(groups, g) }) {
			return token.Subject, fmt.Errorf("%w: 허용한 그룹이 없음", codec.ErrForbidden)
		}
		return token.Subject, nil
	}, nil
}
