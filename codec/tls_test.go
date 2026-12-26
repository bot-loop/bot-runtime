package codec

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
)

const serverName = "temporal-frontend"

type authority struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newAuthority(t *testing.T) authority {
	t.Helper()
	certPEM, _, cert, key := issue(t, &x509.Certificate{
		Subject: pkix.Name{CommonName: "ca"}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}, nil)
	return authority{cert, key, certPEM}
}

// issue는 ca가 서명한 인증서를 만든다. ca가 nil이면 자체 서명한다.
func issue(t *testing.T, template *x509.Certificate, ca *authority) (certPEM, keyPEM []byte, cert *x509.Certificate, key *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template.SerialNumber = big.NewInt(1)
	template.NotBefore, template.NotAfter = time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	parent, signer := template, key
	if ca != nil {
		parent, signer = ca.cert, ca.key
	}
	der, err := x509.CreateCertificate(rand.Reader, template, parent, &key.PublicKey, signer)
	if err != nil {
		t.Fatal(err)
	}
	if cert, err = x509.ParseCertificate(der); err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), cert, key
}

func (a authority) client(t *testing.T, name string) (certPEM, keyPEM []byte) {
	t.Helper()
	certPEM, keyPEM, _, _ = issue(t, &x509.Certificate{
		Subject: pkix.Name{CommonName: name}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}, &a)
	return certPEM, keyPEM
}

// frontend는 클라이언트 인증서를 요구하는 gRPC 서버다. 접속에 필요한 GetSystemInfo만 답한다.
type frontend struct {
	workflowservice.UnimplementedWorkflowServiceServer
	credentials.TransportCredentials
	net.Listener

	mu         sync.Mutex
	conns      []net.Conn
	handshakes []error
	clients    []string
}

func (f *frontend) GetSystemInfo(ctx context.Context, _ *workflowservice.GetSystemInfoRequest) (*workflowservice.GetSystemInfoResponse, error) {
	if p, ok := peer.FromContext(ctx); ok {
		if info, ok := p.AuthInfo.(credentials.TLSInfo); ok {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.clients = append(f.clients, info.State.PeerCertificates[0].Subject.CommonName)
		}
	}
	return &workflowservice.GetSystemInfoResponse{}, nil
}

func (f *frontend) ServerHandshake(c net.Conn) (net.Conn, credentials.AuthInfo, error) {
	conn, info, err := f.TransportCredentials.ServerHandshake(c)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handshakes = append(f.handshakes, err)
	return conn, info, err
}

func (f *frontend) Accept() (net.Conn, error) {
	c, err := f.Listener.Accept()
	if err == nil {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.conns = append(f.conns, c)
	}
	return c, err
}

// drop은 맺은 접속을 모두 끊어 클라이언트가 새로 접속하게 한다.
func (f *frontend) drop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.conns {
		_ = c.Close()
	}
}

func (f *frontend) seen() (clients []string, handshakes []error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.clients), slices.Clone(f.handshakes)
}

func startFrontend(t *testing.T, ca authority) *frontend {
	t.Helper()
	certPEM, keyPEM, _, _ := issue(t, &x509.Certificate{
		Subject: pkix.Name{CommonName: serverName}, DNSNames: []string{serverName},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, &ca)
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	clients := x509.NewCertPool()
	clients.AddCert(ca.cert)
	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &frontend{Listener: listener, TransportCredentials: credentials.NewTLS(&tls.Config{
		MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert},
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: clients,
	})}
	s := grpc.NewServer(grpc.Creds(f))
	workflowservice.RegisterWorkflowServiceServer(s, f)
	go func() { _ = s.Serve(f) }()
	t.Cleanup(s.Stop)
	return f
}

func write(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// tlsFiles는 ca를 믿고 client가 서명한 인증서를 내는 설정과 그 파일을 만든다.
func tlsFiles(t *testing.T, ca, client authority) map[string]string {
	t.Helper()
	dir := t.TempDir()
	env := map[string]string{
		TLSCAEnv: filepath.Join(dir, "ca.crt"), TLSCertEnv: filepath.Join(dir, "tls.crt"),
		TLSKeyEnv: filepath.Join(dir, "tls.key"), TLSServerNameEnv: serverName,
	}
	certPEM, keyPEM := client.client(t, "first")
	write(t, env[TLSCAEnv], ca.pem)
	write(t, env[TLSCertEnv], certPEM)
	write(t, env[TLSKeyEnv], keyPEM)
	return env
}

func dialFrontend(t *testing.T, f *frontend, env map[string]string, o client.Options, timeout time.Duration) (client.Client, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	o.HostPort = f.Addr().String()
	return load(t, "a").Dial(ctx, func(name string) string { return env[name] }, o)
}

func TestDial_MutualTLS(t *testing.T) {
	ca, other := newAuthority(t), newAuthority(t)
	t.Run("올바른 인증서", func(t *testing.T) {
		f := startFrontend(t, ca)
		c, err := dialFrontend(t, f, tlsFiles(t, ca, ca), client.Options{}, 10*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		c.Close()
		if clients, _ := f.seen(); !slices.Equal(clients, []string{"first"}) {
			t.Errorf("서버가 본 클라이언트 %v", clients)
		}
	})

	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	wrongName := tlsFiles(t, ca, ca)
	wrongName[TLSServerNameEnv] = "temporal-internode"
	for name, c := range map[string]struct {
		env    map[string]string
		o      client.Options
		client string // 클라이언트 오류에 있어야 하는 말
		server string // 서버의 악수 오류에 있어야 하는 말
	}{
		"설정 없음은 평문": {server: "does not look like a TLS handshake"},
		"인증서 없음": {
			o:      client.Options{ConnectionOptions: client.ConnectionOptions{TLS: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: serverName}}},
			server: "didn't provide a certificate",
		},
		"다른 CA의 클라이언트 인증서": {env: tlsFiles(t, ca, other), server: "unknown authority"},
		"다른 CA의 서버 인증서":    {env: tlsFiles(t, other, ca), client: "unknown authority", server: "bad certificate"},
		"다른 서버 이름":         {env: wrongName, client: "not temporal-internode", server: "bad certificate"},
	} {
		t.Run(name, func(t *testing.T) {
			f := startFrontend(t, ca)
			got, err := dialFrontend(t, f, c.env, c.o, time.Second)
			if err == nil {
				got.Close()
				t.Fatal("접속함")
			}
			if !strings.Contains(err.Error(), c.client) {
				t.Errorf("클라이언트 오류 %v", err)
			}
			// 클라이언트가 먼저 끊으면 서버의 악수 결과는 Dial이 돌아온 뒤에 남는다.
			clients, handshakes := f.seen()
			for deadline := time.Now().Add(5 * time.Second); len(handshakes) == 0 && time.Now().Before(deadline); clients, handshakes = f.seen() {
				time.Sleep(10 * time.Millisecond)
			}
			if len(clients) != 0 || len(handshakes) == 0 || handshakes[0] == nil || !strings.Contains(handshakes[0].Error(), c.server) {
				t.Errorf("클라이언트 %v, 악수 오류 %v", clients, handshakes)
			}
		})
	}
}

func TestDial_ReloadsClientCertificate(t *testing.T) {
	ca := newAuthority(t)
	f := startFrontend(t, ca)
	env := tlsFiles(t, ca, ca)
	c, err := dialFrontend(t, f, env, client.Options{}, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	certPEM, keyPEM := ca.client(t, "second")
	write(t, env[TLSCertEnv], certPEM)
	write(t, env[TLSKeyEnv], keyPEM)
	write(t, env[TLSCAEnv], newAuthority(t).pem) // CA는 시작할 때 읽은 것을 계속 쓴다
	f.drop()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for {
		_, err = c.WorkflowService().GetSystemInfo(ctx, &workflowservice.GetSystemInfoRequest{})
		clients, _ := f.seen()
		if err == nil && clients[len(clients)-1] == "second" {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("새 접속이 새 인증서를 쓰지 않음: %v, %v", clients, err)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// 설정이 일부이거나 파일이 잘못되면 접속을 시도하지 않고 거부한다.
func TestDial_RejectsTLSSettings(t *testing.T) {
	ca := newAuthority(t)
	f := startFrontend(t, ca)
	reject := func(name, want string, change func(env map[string]string)) {
		t.Run(name, func(t *testing.T) {
			env := tlsFiles(t, ca, ca)
			change(env)
			c, err := dialFrontend(t, f, env, client.Options{}, time.Second)
			if err == nil {
				c.Close()
				t.Fatal("접속함")
			}
			if !strings.Contains(err.Error(), want) {
				t.Errorf("오류 %v, 기대값은 %q 포함", err, want)
			}
		})
	}
	names := []string{TLSCAEnv, TLSCertEnv, TLSKeyEnv, TLSServerNameEnv}
	for _, name := range names {
		reject(name+" 없음", "없는 환경 변수: "+name, func(env map[string]string) { delete(env, name) })
		reject(name+"만 있음", "모두 주거나 모두 비워야", func(env map[string]string) {
			for _, other := range names {
				if other != name {
					delete(env, other)
				}
			}
		})
	}
	reject("없는 CA 파일", TLSCAEnv, func(env map[string]string) { env[TLSCAEnv] += ".none" })
	reject("인증서가 없는 CA 파일", "읽을 수 있는 인증서가 없음", func(env map[string]string) { write(t, env[TLSCAEnv], []byte("x")) })
	reject("없는 인증서 파일", TLSCertEnv, func(env map[string]string) { env[TLSCertEnv] += ".none" })
	reject("없는 키 파일", TLSKeyEnv, func(env map[string]string) { env[TLSKeyEnv] += ".none" })
	reject("짝이 다른 키", "does not match", func(env map[string]string) {
		_, keyPEM := ca.client(t, "other")
		write(t, env[TLSKeyEnv], keyPEM)
	})
	if _, handshakes := f.seen(); len(handshakes) != 0 {
		t.Errorf("거부한 설정으로 접속을 시도함: %v", handshakes)
	}
}
