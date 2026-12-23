// Package telemetry는 관문이 받은 요청과 envelope마다 span 하나를 남기고 daily로 센다.
// 계약: docs/design/tasks/rt-gw-record.md
package telemetry

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/bot-loop/bot-record/otelrecord"
	"github.com/bot-loop/bot-record/record"

	"github.com/bot-loop/bot-runtime/event"
	"github.com/bot-loop/bot-runtime/gateway/daily"
)

// span 속성 이름. 중복 키와 지연은 bot-record의 이름을 쓴다.
const (
	attrSource = "bot.gateway.source"
	attrApp    = "bot.gateway.app"
	attrType   = "bot.gateway.type"
	attrResult = "bot.gateway.result"

	// 대사의 trace 수는 이 이름으로 센다(bot-record langfuse.RootTraceCounts).
	attrTraceName = "langfuse.trace.name"
)

// queueSize는 내보내기를 기다리는 span 수의 상한이다. OTel 배치 대기열의 기본값과 같다.
const queueSize = 2048

// 앱, 종류, 중복 키는 본문이나 헤더에서 읽은 값이라 이름 형식일 때만 span에 넣는다. 글과 토큰은 맞지 않는다.
var (
	appID     = regexp.MustCompile(`^A[A-Z0-9]{1,31}$`)
	eventType = regexp.MustCompile(`^[a-z][a-z0-9_:.]{0,99}$`)
	eventKey  = regexp.MustCompile(`^[A-Za-z0-9:._-]{1,255}$`)
)

// Recorder는 받은 것마다 span과 수를 남긴다. nil이면 아무것도 남기지 않는다.
type Recorder struct {
	tracer  trace.Tracer
	counter *daily.Counter
	log     *slog.Logger
	queue   chan ended
	quit    chan struct{}
	done    chan struct{}
}

type ended struct {
	span trace.Span
	at   time.Time
}

// New는 Recorder를 만든다. 다 쓰면 Close를 부른다.
func New(tracer trace.Tracer, counter *daily.Counter, log *slog.Logger) *Recorder {
	r := &Recorder{tracer: tracer, counter: counter, log: log,
		queue: make(chan ended, queueSize), quit: make(chan struct{}), done: make(chan struct{})}
	go r.export()
	return r
}

// export는 span을 끝낸다. otelrecord.NewProvider의 End는 수신기가 멈추면 기다리므로 응답하는 쪽에서 부르지 않는다.
func (r *Recorder) export() {
	defer close(r.done)
	for {
		select {
		case e := <-r.queue:
			e.span.End(trace.WithTimestamp(e.at))
		case <-r.quit:
			for {
				select {
				case e := <-r.queue:
					e.span.End(trace.WithTimestamp(e.at))
				default:
					return
				}
			}
		}
	}
}

// Close는 쌓인 span을 모두 끝낼 때까지 기다린다. 수신을 멈춘 뒤 한 번만 부른다.
func (r *Recorder) Close(ctx context.Context) error {
	close(r.quit)
	select {
	case <-r.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Receipt는 받은 요청이나 envelope 하나다.
type Receipt struct {
	recorder *Recorder
	source   string
	at       time.Time
	span     trace.Span
}

// Begin은 at에 받은 것의 span을 새 trace로 시작한다.
func (r *Recorder) Begin(source string, at time.Time) *Receipt {
	if r == nil {
		return nil
	}
	_, span := r.tracer.Start(context.Background(), "gateway.receive "+source,
		trace.WithSpanKind(trace.SpanKindServer), trace.WithTimestamp(at),
		trace.WithAttributes(
			attribute.String(attrTraceName, daily.Name(source)),
			attribute.String(attrSource, source)))
	return &Receipt{recorder: r, source: source, at: at, span: span}
}

// Trace는 앱, 종류, 중복 키를 span에 적고 span의 traceparent를 e에 넣는다. 저장하거나 넘기기 전에 부른다.
func (x *Receipt) Trace(e *event.Received) {
	if x == nil {
		return
	}
	id := e.DedupeKey
	if id != "" && strings.HasPrefix(e.Type, "block_actions.") { // 버튼의 중복 키에는 누른 사람의 user.id가 있다
		id = fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(id)))
	}
	for _, a := range []struct {
		name, value string
		format      *regexp.Regexp
	}{{attrApp, e.App, appID}, {attrType, e.Type, eventType}, {record.EventID, id, eventKey}} {
		if a.format.MatchString(a.value) {
			x.span.SetAttributes(attribute.String(a.name, a.value))
		}
	}
	e.TraceParent = otelrecord.TraceParent(x.span.SpanContext())
}

// End는 결과를 세고 span을 끝낸다. 응답한 뒤에 한 번만 부른다.
func (x *Receipt) End(result daily.Result) {
	if x == nil {
		return
	}
	at := time.Now()
	x.recorder.counter.Add(x.at, x.source, result)
	x.span.SetAttributes(
		attribute.String(attrResult, string(result)),
		attribute.Int64(record.LatencyMs, at.Sub(x.at).Milliseconds()))
	if result == daily.Error {
		x.span.SetStatus(codes.Error, "")
	}
	select {
	case x.recorder.queue <- ended{x.span, at}:
	default:
		x.recorder.log.Warn("span 대기열이 차서 버림", "source", x.source, "result", string(result))
	}
}
