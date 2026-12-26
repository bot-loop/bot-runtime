package main

import (
	"log/slog"
	"net"
	"net/http"
	"time"

	prom "github.com/prometheus/client_golang/prometheus"
	"github.com/uber-go/tally/v4"
	"github.com/uber-go/tally/v4/prometheus"
	"go.temporal.io/sdk/client"
	sdktally "go.temporal.io/sdk/contrib/tally"
)

const (
	// metricsAddress는 지표를 낼 주소를 바꾸는 환경 변수다.
	metricsAddress = "WORKER_METRICS_ADDRESS"
	// defaultMetricsAddress는 bot-deploy의 Prometheus가 모으는 포트다.
	defaultMetricsAddress = "0.0.0.0:9090"
)

// serveMetrics는 SDK 지표를 address의 /metrics에 낸다. 주소를 열지 못하면 오류다.
// 이름과 라벨은 bot-deploy docs/design/temporal.md 「워커가 맞출 것」을 따른다. 경보와 대시보드가 이 이름을 읽는다.
func serveMetrics(address string) (metrics client.MetricsHandler, stop func(), err error) {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return nil, nil, err
	}
	reporter := prometheus.NewReporter(prometheus.Options{
		Registerer:       prom.NewRegistry(),
		DefaultTimerType: prometheus.HistogramTimerType,
		// 기본 동작은 panic이다. 지표 하나 때문에 워커를 멈추지 않는다
		OnRegisterError: func(err error) { slog.Error("지표를 등록하지 못함", "err", err) },
	})
	// SDK의 기본값은 -를 _로 바꿔 큐 이름이 서버 지표와 달라진다
	sanitize := sdktally.PrometheusSanitizeOptions
	sanitize.ValueCharacters.Characters = []rune{'_', '-'}
	scope, closer := tally.NewRootScope(tally.ScopeOptions{
		CachedReporter: reporter, Separator: prometheus.DefaultSeparator, SanitizeOptions: &sanitize,
	}, time.Second)

	mux := http.NewServeMux()
	mux.Handle("GET /metrics", reporter.HTTPHandler())
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := server.Serve(listener); err != http.ErrServerClosed {
			slog.Error("지표 서버가 멈춤", "err", err)
		}
	}()
	return sdktally.NewMetricsHandler(sdktally.NewPrometheusNamingScope(scope)), func() {
		_ = server.Close()
		_ = closer.Close()
		<-done
	}, nil
}
