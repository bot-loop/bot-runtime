package approvalgate

import (
	"crypto/x509"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bot-loop/bot-approval/reqauth"
)

// 실제 TLS 연결로 확인한다. 서명한 요청은 정한 주소와 확인된 인증서로만 간다.
func TestInteractive_GateConnection(t *testing.T) {
	key, err := reqauth.ParseKey(strings.Repeat("0b", 32))
	if err != nil {
		t.Fatal(err)
	}
	const path = "/base/v1/interactions"
	paths := make(chan string, 4)
	redirect := false
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths <- r.URL.Path
		if redirect && r.URL.Path == path {
			http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
			return
		}
		_, _ = io.WriteString(w, `{"outcome":"recorded"}`)
	}))
	server.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError) // 일부러 실패시킨 TLS 연결
	server.StartTLS()
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	forward := func(roots *x509.CertPool) error {
		g, err := New(Config{URL: server.URL + "/base/", Key: key, Roots: roots})
		if err != nil {
			t.Fatal(err)
		}
		if g.client.Transport.(*http.Transport).Proxy != nil {
			t.Error("승인 게이트를 아웃바운드 프록시로 부름")
		}
		defer g.client.CloseIdleConnections()
		return g.Forward(t.Context(), slog.New(slog.DiscardHandler), []byte(`{}`))
	}
	if err := forward(roots); err != nil {
		t.Fatalf("전달 실패: %v", err)
	}
	if got := <-paths; got != path {
		t.Errorf("경로 %s, 기대값 %s", got, path)
	}
	if err := forward(nil); err == nil || len(paths) != 0 {
		t.Errorf("모르는 인증서의 서버에 보냄: 오류 %v", err)
	}
	redirect = true
	if err := forward(roots); err == nil {
		t.Error("리다이렉트를 성공으로 봄")
	}
	if <-paths; len(paths) != 0 {
		t.Error("리다이렉트를 따라감")
	}
}
