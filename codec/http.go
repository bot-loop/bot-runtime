package codec

import (
	"errors"
	"log/slog"
	"net/http"
	"net/url"

	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/converter"
)

// HandlerOptions는 WebOrigin 말고 모두 필수다.
type HandlerOptions struct {
	Authenticate func(*http.Request) (subject string, err error) // 그룹이 맞지 않으면 ErrForbidden
	Namespace    string
	WebOrigin    string // 비면 CORS 헤더를 보내지 않는다. https://<호스트>가 아니면 오류
	Logger       *slog.Logger
}

// Handler는 POST /encode와 POST /decode를 처리한다.
func (c *Codec) Handler(o HandlerOptions) (http.Handler, error) {
	if o.Authenticate == nil || o.Namespace == "" || o.Logger == nil {
		return nil, errors.New("codec: Authenticate, Namespace, Logger가 모두 있어야 함")
	}
	if u, err := url.Parse(o.WebOrigin); o.WebOrigin != "" && (err != nil || u.Host == "" || "https://"+u.Host != o.WebOrigin) {
		return nil, errors.New("codec: WebOrigin이 https://<호스트> 형식이 아님")
	}
	mux := http.NewServeMux()
	codec := o.authorize(converter.NewPayloadCodecHTTPHandler(viewer{c}))
	mux.Handle("POST /encode", codec)
	mux.Handle("POST /decode", codec)
	if o.WebOrigin != "" {
		preflight := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }
		mux.HandleFunc("OPTIONS /encode", preflight)
		mux.HandleFunc("OPTIONS /decode", preflight)
	}
	return o.record(mux), nil
}

// viewer의 Decode는 암호화되지 않은 페이로드를 그대로 돌려준다. Web UI가 검색 속성처럼 평문인 값도 함께 보낸다.
type viewer struct{ *Codec }

func (v viewer) Decode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	out := make([]*commonpb.Payload, len(payloads))
	for i, p := range payloads {
		if !encrypted(p) {
			out[i] = p
			continue
		}
		plain, err := v.open(p)
		if err != nil {
			return nil, err
		}
		out[i] = plain
	}
	return out, nil
}

// response는 기록할 값을 모은다.
type response struct {
	http.ResponseWriter
	status          int
	subject, reason string
}

func (r *response) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

func (r *response) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// record는 모든 응답에 공통 헤더를 넣고 요청마다 한 줄을 적는다. 페이로드와 토큰은 적지 않는다.
func (o HandlerOptions) record(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		if o.WebOrigin != "" {
			h.Set("Access-Control-Allow-Origin", o.WebOrigin)
			h.Set("Access-Control-Allow-Methods", "POST")
			h.Set("Access-Control-Allow-Headers", "Authorization, Authorization-Extras, Content-Type, X-Namespace")
		}
		res := &response{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(res, r)
		attrs := []slog.Attr{
			slog.String("sub", res.subject),
			slog.String("path", r.URL.Path),
			slog.String("namespace", r.Header.Get("X-Namespace")),
			slog.Int("status", res.status),
		}
		if res.reason != "" {
			attrs = append(attrs, slog.String("reason", res.reason))
		}
		o.Logger.LogAttrs(r.Context(), slog.LevelInfo, "코덱 요청", attrs...)
	})
}

// authorize는 토큰, 그룹, 네임스페이스가 맞는 요청만 넘긴다. SDK의 처리기에는 인증과 본문 상한이 없다.
func (o HandlerOptions) authorize(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		subject, err := o.Authenticate(r)
		res := w.(*response) // record가 만든 값
		res.subject = subject
		if err != nil {
			res.reason = err.Error()
		}
		switch {
		case errors.Is(err, ErrForbidden), err == nil && r.Header.Get("X-Namespace") != o.Namespace:
			http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		case err != nil:
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
		default:
			r.Body = http.MaxBytesReader(w, r.Body, MaxRequestBytes)
			next.ServeHTTP(w, r)
		}
	})
}
