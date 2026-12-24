// codec-server는 Web UI와 CLI가 Temporal 페이로드를 복호화할 때 부르는 서버다.
// 설정은 환경 변수로 받는다(docs/design/tasks/rt-codec.md 「cmd/codec-server」).
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/bot-loop/bot-runtime/codec"
)

const (
	headerTimeout   = 5 * time.Second
	requestTimeout  = 10 * time.Second
	shutdownTimeout = 10 * time.Second
)

func main() { os.Exit(run(os.Stderr)) }

// run은 SIGINT나 SIGTERM을 받을 때까지 요청을 처리하고 종료 코드를 돌려준다.
func run(stderr io.Writer) int {
	log := slog.New(slog.NewJSONHandler(stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	s, missing := loadSettings()
	if len(missing) > 0 {
		log.Error("필수 환경 변수가 비어 있음", "missing", missing)
		return 2
	}
	if err := serve(ctx, log, s); err != nil {
		log.Error("codec-server 종료", "err", err.Error())
		return 1
	}
	return 0
}

type settings struct {
	keyring, listen, namespace, webOrigin, issuer, audience string
	groups                                                  []string
}

func loadSettings() (s settings, missing []string) {
	required := func(key string) string {
		value := strings.TrimSpace(os.Getenv(key))
		if value == "" {
			missing = append(missing, key)
		}
		return value
	}
	s = settings{
		keyring:   required(codec.KeyringFileEnv),
		listen:    required("CODEC_LISTEN_ADDRESS"),
		namespace: required("CODEC_NAMESPACE"),
		webOrigin: os.Getenv("CODEC_WEB_ORIGIN"),
		issuer:    required("OIDC_ISSUER_URL"),
		audience:  required("CODEC_OIDC_AUDIENCE"),
	}
	const groups = "CODEC_OIDC_GROUPS"
	for g := range strings.SplitSeq(os.Getenv(groups), ",") {
		if g = strings.TrimSpace(g); g != "" {
			s.groups = append(s.groups, g)
		}
	}
	if len(s.groups) == 0 {
		missing = append(missing, groups)
	}
	return s, missing
}

func serve(ctx context.Context, log *slog.Logger, s settings) error {
	c, err := codec.Load(s.keyring)
	if err != nil {
		return err
	}
	authenticate, err := newAuthenticator(ctx, s.issuer, s.audience, s.groups)
	if err != nil {
		return err
	}
	handler, err := c.Handler(codec.HandlerOptions{
		Authenticate: authenticate,
		Namespace:    s.namespace,
		WebOrigin:    s.webOrigin,
		Logger:       log,
	})
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.Handle("/", handler)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
	})
	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: headerTimeout,
		ReadTimeout:       requestTimeout,
		WriteTimeout:      requestTimeout,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelError),
	}
	listener, err := net.Listen("tcp", s.listen)
	if err != nil {
		return err
	}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	log.Info("수신 시작", "address", listener.Addr().String(), "codec", fmt.Sprint(c))

	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Warn("처리 중인 요청을 끝까지 기다리지 못함", "err", err.Error())
	}
	return nil
}
