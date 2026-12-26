package codec

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"strings"
)

// Temporal mTLS 설정. 이름은 Temporal CLI와 같다. 경로 셋과 서버 이름을 모두 주거나 모두 비운다.
const (
	TLSCAEnv         = "TEMPORAL_TLS_SERVER_CA_CERT_PATH"
	TLSCertEnv       = "TEMPORAL_TLS_CLIENT_CERT_PATH"
	TLSKeyEnv        = "TEMPORAL_TLS_CLIENT_KEY_PATH"
	TLSServerNameEnv = "TEMPORAL_TLS_SERVER_NAME"
)

// tlsConfig는 환경 변수로 받은 mTLS 설정을 만든다. 모두 비면 nil이고 평문으로 연결한다.
// CA 파일은 여기서 한 번만 읽어 바꾸면 재시작해야 한다. 클라이언트 인증서와 키는 TLS 악수마다 다시 읽는다.
func tlsConfig(getenv func(string) string) (*tls.Config, error) {
	names := []string{TLSCAEnv, TLSCertEnv, TLSKeyEnv, TLSServerNameEnv}
	var missing []string
	for _, name := range names {
		if getenv(name) == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) == len(names) {
		return nil, nil
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("temporal TLS 설정은 모두 주거나 모두 비워야 함. 없는 환경 변수: %s", strings.Join(missing, ", "))
	}

	ca, err := os.ReadFile(getenv(TLSCAEnv))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", TLSCAEnv, err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("%s: %s에 읽을 수 있는 인증서가 없음", TLSCAEnv, getenv(TLSCAEnv))
	}
	certFile, keyFile := getenv(TLSCertEnv), getenv(TLSKeyEnv)
	load := func() (*tls.Certificate, error) {
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("temporal 클라이언트 인증서(%s, %s): %w", TLSCertEnv, TLSKeyEnv, err)
		}
		return &cert, nil
	}
	if _, err := load(); err != nil { // 첫 연결까지 미루지 않고 시작할 때 거부한다
		return nil, err
	}
	return &tls.Config{
		MinVersion:           tls.VersionTLS12,
		RootCAs:              roots,
		ServerName:           getenv(TLSServerNameEnv),
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return load() },
	}, nil
}
