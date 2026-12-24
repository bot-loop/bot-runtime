# 외부 API 호출 클라이언트와 허용 목록

- 작업: `rt.egress`(#24). 구현은 `netout/`
- 근거: [ADR-0006](https://github.com/bot-loop/bot-deploy/blob/main/docs/decisions/0006-사내-로컬-동일-배포.md) 「네트워크」, [아웃바운드와 네트워크 정책](https://github.com/bot-loop/bot-deploy/blob/main/docs/design/egress.md)

## 결정

### 강제는 배포가 하고 `netout`은 보조

- 목록 밖 접속을 막는 것은 bot-deploy의 NetworkPolicy와 구성요소별 egress 프록시
- `netout`은 잘못된 설정을 기동할 때 드러내고, 목록 밖 요청을 프록시까지 보내기 전에 이름이 있는 오류로 돌려줌

### 설정은 환경 변수 셋

| 이름 | 값 | 잘못됐을 때 |
|---|---|---|
| `EGRESS_ALLOW` | 이 프로세스가 부를 외부 호스트. 쉼표로 구분. 같은 구성요소의 egress 프록시가 받는 `EGRESS_ALLOW`와 같은 값 | 비었거나 와일드카드, 포트, IP 주소, 공백이 있으면 기동 실패 |
| `HTTPS_PROXY` | `http://egress-<구성요소>:3128`. 없으면 직접 연결 | `http://<호스트>` 형식이 아니면 기동 실패. Go는 읽지 못한 값을 무시하고 직접 연결함 |
| `NO_PROXY` | 프록시를 거치지 않을 내부 이름 | 검사 없음 |

- 목록은 프로세스마다 다름. 코드에 기본 목록을 두지 않음. 원본은 bot-deploy의 `egress-allow.yaml` 하나

### 기동할 때 설정의 외부 주소를 모두 넘김

```go
client, err := netout.New(cfg.ModelBaseURL) // 목록 밖 주소가 있으면 오류. 프로세스를 끝냄
```

- `https`나 `wss`, 443 포트, 목록과 글자가 같은 호스트만 통과. 프록시의 규칙과 같음
- 주소를 하나도 넘기지 않으면 오류. 기동 검사를 빠뜨린 채 클라이언트를 얻을 수 없음
- 오류에는 스킴과 호스트만 적음. 웹훅 주소의 경로와 프록시 주소의 비밀번호가 로그에 남지 않음

### 요청 검사는 `RoundTrip`에서 함

- 리디렉션도 홉마다 `RoundTrip`을 거치므로 같은 검사를 받음. SDK가 `CheckRedirect`를 바꿔도 결과가 같음
- 실행 중에 받는 주소도 검사함. Slack `apps.connections.open`이 주는 WebSocket 주소가 여기 해당

### 오류는 둘로 나눔

| 오류 | 뜻 | 재시도 |
|---|---|---|
| `ErrNotAllowed` | 목록 밖 주소 | 안 함 |
| `*ProxyError` | 프록시 연결부터 CONNECT 응답까지의 실패. `StatusCode`는 프록시의 응답이고 응답이 없으면 0 | `Retryable()`이 0과 5xx에 참, 나머지에 거짓 |

- `ProxyError`는 외부 API로 요청을 보내기 전에 남. 게시 같은 POST를 다시 보내도 중복되지 않음
- 4xx는 프록시의 거부. egress 프록시는 목록 밖 호스트에 404, 연결하지 못한 호스트에 503을 돌려줌(Envoy v1.40.2 컨테이너로 확인)
- 요청의 기한이 프록시를 기다리다 지나면 `ProxyError`. 부른 쪽이 취소한 요청은 `context.Canceled` 그대로
- CONNECT 뒤의 실패(인증서, 응답 도중 끊김)는 바꾸지 않고 돌려줌. 요청이 처리됐을 수 있어 재시도는 부른 쪽이 정함
- Temporal 활동은 `ErrNotAllowed`와 `Retryable()`이 거짓인 `ProxyError`를 `temporal.NewNonRetryableApplicationError`로 감쌈

### 지표

| 이름 | 종류 | 속성 |
|---|---|---|
| `netout.proxy.failures` | OpenTelemetry 카운터 | `server.address`(부르려던 호스트), `error.type`(`connect` 또는 CONNECT 상태 코드) |

- `ProxyError` 하나에 1을 더함. SDK가 스스로 재시도하면 시도마다 셈
- 전역 `MeterProvider`에 기록함. 프로세스가 `otel.SetMeterProvider`를 부르지 않으면 아무 데도 남지 않음

### 외부 클라이언트는 `netout`에서만 만듦

- `go test ./netout/...`이 저장소의 Go 파일을 읽어 `http.Client{}`, `http.DefaultClient`, `http.Transport{}`, `http.Get` 같은 직접 사용을 거부함
- 내부 서비스만 부르는 클라이언트는 `netout/usage_test.go`의 `internalOnly`에 폴더와 이유를 적음
- `net/http`를 쓰지 않는 연결(`net.Dial`, gorilla/websocket의 `Dialer`)은 찾지 못함

## SDK에 넘기는 방법

2026-12-24에 저장소 밖 사본에서 한 번 확인함(Go 1.27.4, macOS). 테스트용 프록시가 받은 CONNECT 호스트, 목록 밖 호스트의 거부, `errors.As`로 꺼낸 `ProxyError`를 봄. CI에는 없음

| 대상 | 넘기는 자리 |
|---|---|
| anthropic-sdk-go v1.84.0, openai-go v3.111.0 | `option.WithHTTPClient(client)`. 워커는 anthropic-sdk-go v2.27.0을 씀([선언형](rt-decl.md#모델-제공자)) |
| google.golang.org/genai v1.85.0 | `ClientConfig.HTTPClient` |
| go-github v85.0.0 | `github.NewClient(client)` |
| slack-go/slack v0.36.0 Web API | `slack.OptionHTTPClient(client)` |
| coder/websocket v1.8.17 | `DialOptions.HTTPClient`. 메시지 왕복까지 확인 |

- slack-go의 `socketmode`는 gorilla/websocket을 써서 `*http.Client`를 받지 않음. `HTTPS_PROXY`는 따르지만 목록 검사, 오류 분류, 지표가 빠짐. 관문은 coder/websocket으로 엶([Slack Socket Mode 수신](rt-slack-socket.md))
- `client.Timeout`은 두지 않음. 모델 스트림과 WebSocket을 끊음. 기한은 요청의 `context`로 정함

## 남은 것

- 게시기에서 `netout.New` 호출(#28). 관문은 Slack 앱이 있으면, 워커는 켜진 선언형 정의가 있으면 기동할 때 부름
- `cmd/worker`가 실행하는 에이전트 CLI의 모델 호출은 Go 클라이언트를 거치지 않음. bot-guard 샌드박스와 egress 프록시가 막음
- 서비스 파드에 `EGRESS_ALLOW`를 넣는 차트와 Compose 설정. 서비스를 더하는 bot-deploy PR이 함
- 지표 수집. 관문은 `MeterProvider`를 두지 않고, bot-deploy의 Collector는 trace만 받음
