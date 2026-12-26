# Temporal Payload Codec과 키 교체 계약

- 작업: `rt.codec`(#19). 구현은 `rt.codec.impl`
- 근거: ADR-0001(언어 중립 계약), [ADR-0005](https://github.com/bot-loop/bot-deploy/tree/main/docs/decisions)(Temporal 저장소에는 암호문만 둠), [작업 메시지 계약](rt-task.md)
- 확인 표시: 「시제품 확인」은 2026-12-24에 저장소 밖 사본에 이 계약대로 만들어 돌려 본 결과(Go 1.27.4, Temporal Go SDK 1.53.0, Temporal 개발 서버 1.32.3, go-oidc 3.22.0, Node 24.21.0, `@temporalio/common` 1.28.0, macOS). 시제품은 저장소에 넣지 않음

## 목표

- 워크플로 입력, 활동 결과, 신호, 메모, 실패 메시지를 Temporal에 암호문으로만 저장
- 키가 없거나 키 파일이 잘못되면 프로세스가 시작하지 않음. 평문으로 이어서 실행하는 경로가 없음
- 실행 중인 워크플로를 멈추지 않고 키를 교체
- 인증된 사람만 Web UI와 CLI에서 복호화된 값을 봄
- 형식과 테스트 벡터만으로 다른 언어 워커가 같은 페이로드를 읽고 씀

## 범위 밖

| 항목 | 맡는 이슈 |
|---|---|
| Codec Server 배포, Secret 이름, Web UI·CLI 설정, 사내 SSO 연결 | bot-loop/bot-deploy#35 |
| 큰 값을 객체 저장소에 두기 | #20 |
| ui-qa 저장소의 TypeScript 워커 | #40 |
| 디스패처와 워커의 Temporal 연결 | #17, #25, #27 |
| Temporal 서버의 API 권한 | bot-loop/bot-deploy#34 |

## 결정

### 형식

원래 페이로드 전체(메타데이터 포함)를 `temporal.api.common.v1.Payload`의 protobuf 바이트로 만들고 암호화

| 자리 | 값 |
|---|---|
| `metadata.encoding` | `binary/aes256gcm-v1` |
| `metadata.encryption-key-id` | 암호화한 키의 id |
| `data` | nonce 12바이트, 암호문, 인증 태그 16바이트를 차례로 이은 값 |
| 추가 인증 데이터 | ASCII `bot-loop/temporal-payload/v1`, 0바이트 하나, 키 id |

- 알고리즘은 AES-256-GCM. 늘어나는 크기는 28바이트와 메타데이터
- 추가 인증 데이터가 형식과 키 id를 암호문에 묶음. 같은 키로 다른 용도의 값을 암호화해도 페이로드로 읽히지 않음
- `encoding`에 버전을 넣음. 형식을 바꾸면 `-v2`를 더하고 `-v1`은 읽기만 함
- Temporal 예제의 `binary/encrypted`는 쓰지 않음. 예제 코덱은 추가 인증 데이터가 없고 암호화되지 않은 페이로드를 그대로 통과시켜([Go 예제](https://github.com/temporalio/samples-go/blob/main/encryption/data_converter.go)) 이름이 같으면 섞어 쓸 위험이 있음

### nonce는 표준 라이브러리가 만듦

- `cipher.NewGCMWithRandomNonce`([문서](https://pkg.go.dev/crypto/cipher#NewGCMWithRandomNonce)). `Seal`이 96비트 난수를 만들어 앞에 붙이고, 부르는 쪽이 nonce를 넘길 인자가 없음
- 키 하나로 암호화할 수 있는 횟수는 2^32번까지([NIST SP 800-38D](https://nvlpubs.nist.gov/nistpubs/Legacy/SP/nistspecialpublication800-38d.pdf) 8.3). 모든 프로세스를 합친 수
- 키 교체 주기는 90일. ADR-0005의 하루 180만 액션에 액션마다 페이로드 셋으로 잡으면 90일에 약 4억 9천만 번이고 상한의 약 11%
- 프로세스 하나가 센 횟수로는 합계를 알 수 없어 코덱에 횟수 검사를 두지 않음

### 복호화는 암호화된 페이로드만 받음

- `encoding`이 `binary/aes256gcm-v1`이 아니면 `ErrNotEncrypted`. 코덱 없이 연결한 프로세스와 DB에 평문을 끼워 넣은 경우가 드러남
- 아직 배포한 적이 없어 평문으로 저장된 실행이 없음
- 활동, 로컬 활동, 자식 워크플로, Continue-As-New, 신호, 질의, 업데이트, 버전 표시, 부수 효과, 메모, heartbeat를 모두 쓰는 워크플로가 이 규칙으로 끝까지 실행됨(시제품 확인)
- Codec Server의 `/decode`만 다른 `encoding`을 그대로 돌려줌. Web UI가 검색 속성처럼 암호화하지 않은 값도 함께 보냄([코드](https://github.com/temporalio/ui/blob/dc1bc0b538da544c2d2ccf30f09ef6bc9e10f5c1/src/lib/utilities/decode-payload.ts)의 `decodeEventAttributesInternal`)

### 실패 메시지도 암호화

- Go SDK는 오류 문구와 스택을 기본으로 평문 저장([문서](https://docs.temporal.io/production-deployment/data-encryption)). `*task.InvalidError`의 `Reason`처럼 본문 일부가 든 오류가 있음
- `EncodeCommonAttributes: true`인 `FailureConverter`를 함께 씀. 빼면 활동 오류 문구가 히스토리에 평문으로 남음(시제품 확인)

### 모르는 키는 실행을 실패시키지 않고 워크플로 태스크를 재시도

- 키 교체 순서가 어긋나 옛 워커가 새 키로 쓴 값을 받는 경우. 키를 바로잡으면 이어서 실행되어야 함
- 복호화 오류는 `converter.NewWorkflowTaskFailureError`로 감쌈. SDK가 실행 대신 워크플로 태스크를 실패로 처리하고 서버가 다시 보냄([코드](https://github.com/temporalio/sdk-go/blob/v1.53.0/converter/errors.go))
  - 시제품 확인: 활동 결과가 평문이면 실행이 `Running`으로 남음. 감싸지 않으면 `Failed`
- 신호는 이 오류로도 막지 못함. SDK가 해석하지 못한 신호를 기록만 하고 버림([코드](https://github.com/temporalio/sdk-go/blob/v1.53.0/internal/internal_workflow.go)의 `assignValue`). 승인 결과가 신호로 오면 승인이 사라짐
- 워크플로 안에서 쓰는 변환기는 `*UnknownKeyError`일 때 panic. SDK의 기본 정책(`BlockWorkflow`)이 워크플로 태스크를 실패로 처리해 신호가 남음
  - 시제품 확인: 옛 키만 가진 워커가 새 키로 쓴 신호를 받음. panic이 있으면 워커의 키를 바로잡은 뒤 그 신호로 끝까지 실행됨. panic을 빼면 신호가 사라져 실행이 멈춘 채 남음
- 인증 실패와 평문인 신호는 SDK 동작대로 버림. 보낸 쪽이 키를 가졌다고 볼 수 없는 값임. 지표 `temporal_corrupted_signals`로 드러남([지표 목록](https://docs.temporal.io/references/sdk-metrics))
- 워커의 `WorkflowPanicPolicy`는 기본값을 씀. 변환기가 감싼 오류 그대로 panic하면 `FailWorkflow`에서도 모르는 키가 실행을 끝내지 않음(구현에서 확인). 워크플로 코드의 다른 panic은 `FailWorkflow`에서 실행을 실패로 끝냄

### 키 파일 하나에 쓰는 키와 읽는 키를 함께 둠

```json
{"write": "2026-12", "keys": {"2026-09": "<base64 32바이트>", "2026-12": "<base64 32바이트>"}}
```

- 경로는 환경 변수 `TEMPORAL_CODEC_KEYRING_FILE`. 키 값 자체를 환경 변수로 받지 않음
- 파일이 하나라 쓰는 키와 읽는 키 목록이 따로 바뀌지 않음. 한 줄이라 bot-deploy의 `.env` 형식에도 맞음
- 시작할 때 한 번 읽음. 키를 바꾸면 프로세스를 다시 시작
- 키 id는 `^[a-z0-9][a-z0-9._-]{0,63}$`. DB를 읽는 사람에게 보이므로 만든 달만 적음
- 네임스페이스마다 다른 키 파일을 씀. `ontology` 네임스페이스는 이 키를 받지 않음

만들기

```sh
openssl rand -base64 32 | jq -Rc --arg id 2026-12 '{write: $id, keys: {($id): .}}'
```

### Temporal 연결은 `Codec.Dial`로만

- `client.Options`의 두 변환기를 채우는 곳을 하나로 둠. 코덱 없는 `client.Dial`이 들어오면 테스트가 실패
- 이미 변환기를 채운 옵션은 `ErrConverterSet`. 덮어쓰거나 조용히 무시하지 않음

### Codec Server는 토큰을 직접 검증

- `Authorization: Bearer <JWT>`의 서명, 발급자, 대상, 만료를 [go-oidc](https://pkg.go.dev/github.com/coreos/go-oidc/v3/oidc)로 확인하고 `groups` 클레임이 허용 목록에 있어야 함
- 발급자의 설정과 공개 키는 `netout`을 거치지 않고 받음. 요청 하나의 상한은 5초
  - 발급자는 사내 SSO([ADR-0005](https://github.com/bot-loop/bot-deploy/blob/main/docs/decisions/0005-temporal-자체-운영.md))이고 로컬은 `http://dev-oidc:5556`. `netout`은 외부 호스트의 443 포트 `https`만 받아 로컬 발급자를 거부함
  - `netout/usage_test.go`의 `internalOnly`에 `cmd/codec-server`를 이유와 함께 적음. 이 폴더는 직접 만든 HTTP 클라이언트 검사에서 빠지므로 외부 API를 부르는 코드를 더하지 않음
  - IdP가 사외에 있으면 이 전제가 깨짐. `netout.New`로 바꾸고 `EGRESS_ALLOW`에 발급자 호스트를 더해야 함
- 앞단 프록시가 붙이는 사용자 헤더는 믿지 않음. 프록시를 거치지 않은 요청이 헤더를 꾸밀 수 있음
- Web UI는 `passAccessToken`을 켜면 이 헤더를 보내고 주소가 `https`일 때만 보냄([코드](https://github.com/temporalio/ui/blob/dc1bc0b538da544c2d2ccf30f09ef6bc9e10f5c1/src/lib/services/data-encoder.ts)). CLI는 `--codec-auth`
- `X-Namespace`가 설정한 네임스페이스와 다르면 거부. Web UI와 CLI가 모두 보냄([CLI 코드](https://github.com/temporalio/cli/blob/b66227539afeded33859d710c5f7d91706a8eb00/cliext/client.go))
- 변환은 SDK의 `converter.NewPayloadCodecHTTPHandler`를 씀. 이 처리기에는 인증과 본문 상한이 없고 경로도 끝부분만 보므로 앞에서 검사

## Go 인터페이스

### 패키지 `codec`

```go
const (
	Encoding       = "binary/aes256gcm-v1"
	MetadataKeyID  = "encryption-key-id"
	KeyringFileEnv = "TEMPORAL_CODEC_KEYRING_FILE"

	// MaxRequestBytes는 Codec Server가 받는 요청 본문의 상한이다.
	MaxRequestBytes = 8 << 20
)

var (
	ErrNotEncrypted   = errors.New("codec: 암호화되지 않은 페이로드")
	ErrAuthentication = errors.New("codec: 페이로드 인증 실패")
	ErrConverterSet   = errors.New("codec: DataConverter나 FailureConverter가 이미 있음")
	ErrForbidden      = errors.New("codec: 권한 없음")
)

// UnknownKeyError는 키 파일에 없는 키로 암호화된 페이로드를 만났을 때의 오류다.
type UnknownKeyError struct{ KeyID string }

// KeyringError는 키 파일이 계약에 맞지 않을 때의 오류다. Reason에 키 값을 넣지 않는다.
type KeyringError struct{ Reason string }

// Codec은 converter.PayloadCodec이다. 여러 고루틴이 함께 쓸 수 있다. 빈 값은 암호화도 복호화도 하지 않고 오류를 돌려준다.
type Codec struct{ /* 비공개 */ }

// Load는 키 파일을 읽는다. path가 비었으면 *KeyringError다.
func Load(path string) (*Codec, error)

func (c *Codec) Encode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error)
func (c *Codec) Decode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error)

// Format은 모든 서식에서 키 id만 쓴다. 값과 포인터 모두에 적용되도록 값 리시버로 둔다.
func (c Codec) Format(f fmt.State, verb rune)

// DataConverter와 FailureConverter는 재생기처럼 client.Client를 거치지 않는 곳에서 쓴다.
func (c *Codec) DataConverter() converter.DataConverter
func (c *Codec) FailureConverter() converter.FailureConverter

// Dial은 두 변환기를 채워 Temporal에 연결한다. getenv에 TEMPORAL_TLS_* 설정이 있으면 mTLS를 쓴다(README 「Temporal 접속」).
func (c *Codec) Dial(ctx context.Context, getenv func(string) string, o client.Options) (client.Client, error)

// HandlerOptions는 WebOrigin 말고 모두 필수다.
type HandlerOptions struct {
	Authenticate func(*http.Request) (subject string, err error) // 그룹이 맞지 않으면 ErrForbidden
	Namespace    string
	WebOrigin    string // 비면 CORS 헤더를 보내지 않는다. https://<호스트>가 아니면 오류
	Logger       *slog.Logger
}

// Handler는 POST /encode와 POST /decode를 처리한다.
func (c *Codec) Handler(o HandlerOptions) (http.Handler, error)
```

- `Encode`와 `Decode`는 받은 페이로드를 고치지 않고 새 목록을 돌려줌. 하나라도 실패하면 목록 대신 nil과 오류
- `Decode`의 순서: `encoding` → 키 id → `Open` → protobuf 해석. 그 밖의 바깥 메타데이터는 무시
- `Decode`의 오류는 모두 `converter.NewWorkflowTaskFailureError`로 감쌈. `errors.Is`와 `errors.As`로 안쪽 오류를 꺼낼 수 있음
- `DataConverter`는 `converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), c)`를 감싼 비공개 타입
  - `Codec() converter.PayloadCodec`을 안쪽 변환기에 넘김. 빠뜨리면 SDK가 추적 헤더에 코덱을 쓰지 못함
  - `WithWorkflowContext`가 돌려주는 변환기의 `FromPayload`와 `FromPayloads`는 오류에 `*UnknownKeyError`가 있으면 변환기가 돌려준 오류 그대로 panic. 안쪽 `*UnknownKeyError`만 꺼내 panic하면 SDK가 워크플로 panic으로 다뤄 재생기의 오류에서 `errors.As`로 꺼낼 수 없음
  - `WithContext`는 자기 자신을 돌려줌
- `FailureConverter`는 `temporal.NewDefaultFailureConverter`에 위 `DataConverter`와 `EncodeCommonAttributes: true`
- 키 파일은 `encoding/json/v2`로 읽음. 모르는 필드와 중복 키를 거부. JSON 라이브러리의 오류 문구는 값의 일부가 들어갈 수 있어 `Reason`에 옮기지 않고 바이트 위치만 적음

### `cmd/codec-server`

| 환경 변수 | 필수 | 값 |
|---|---|---|
| `TEMPORAL_CODEC_KEYRING_FILE` | 예 | 키 파일 |
| `CODEC_LISTEN_ADDRESS` | 예 | `:8080` 같은 주소. 기본값 없음 |
| `CODEC_NAMESPACE` | 예 | `bot-runtime` |
| `CODEC_WEB_ORIGIN` | 아니오 | Web UI의 출처. `https://<호스트>` 하나 |
| `OIDC_ISSUER_URL` | 예 | 토큰 발급자. bot-deploy와 같은 이름 |
| `CODEC_OIDC_AUDIENCE` | 예 | 토큰의 `aud` |
| `CODEC_OIDC_GROUPS` | 예 | 허용할 그룹. 쉼표로 구분 |

- 필수 값이 없으면 빠진 이름을 모두 표준 오류에 쓰고 종료 코드 2. 키 파일 오류, 발급자 조회 실패, `CODEC_WEB_ORIGIN` 형식 오류, 수신 실패는 1
- `GET /healthz`는 인증 없이 200. 키나 설정을 보여 주지 않음
- 시작 로그에 받는 주소와 `write`, `keys`의 키 id를 적음. 키 교체 단계마다 다시 시작한 프로세스를 확인하는 데 씀
- `ReadHeaderTimeout` 5초, `ReadTimeout`과 `WriteTimeout` 10초. SIGTERM을 받으면 처리 중인 요청을 10초까지 기다리고 종료 코드 0
- 평문 HTTP로 받음. TLS는 앞단 프록시가 종료(bot-deploy의 관문과 같은 구성)
- `/encode`와 `/decode`에 같은 그룹을 씀. Web UI와 CLI에서 보내는 워크플로 시작과 신호는 Temporal의 Authorizer가 따로 막음

HTTP 응답

| 요청 | 응답 |
|---|---|
| 토큰 없음, 서명·발급자·대상·만료가 다름 | 401, `WWW-Authenticate: Bearer` |
| 그룹이 없음, `X-Namespace`가 다르거나 없음 | 403 |
| 8MiB 초과, JSON 오류, 복호화 오류 | 400. Web UI는 400번대면 받은 암호문을 그대로 보여 주고 다시 시도하지 않음 |
| `POST /encode`와 `POST /decode` 외 | 404나 405. 다른 경로 끝의 `/decode`와 `/download`도 404 |
| `OPTIONS`(출처를 설정했을 때) | 204. 인증하지 않음 |

- 모든 응답에 `Cache-Control: no-store`
- 출처를 설정하면 오류 응답까지 `Access-Control-Allow-Origin`(설정한 값 하나), `Access-Control-Allow-Methods: POST`, `Access-Control-Allow-Headers: Authorization, Authorization-Extras, Content-Type, X-Namespace`. Web UI는 `Authorization-Extras`에 ID 토큰도 보냄. 이 값은 읽지 않음
- 본문 상한의 근거: Temporal의 gRPC 메시지 상한은 4MB([문서](https://docs.temporal.io/self-hosted-guide/defaults))이고 base64로 약 5.4MB
- 요청마다 기록 한 줄: 토큰의 `sub`, 경로, 네임스페이스, 상태 코드, 401이면 거부 이유. 페이로드와 토큰은 적지 않음

## 오류 종류와 실패 때 동작

| 상황 | 돌려주는 값 | 동작 |
|---|---|---|
| 경로가 빔, JSON 오류, 모르는 필드, 중복 키 | `*KeyringError` | 프로세스가 시작하지 않음 |
| 키 id 형식 오류, base64로 적은 32바이트가 아님, 두 id의 키가 같음, `keys`가 빔, `write`가 `keys`에 없음 | `*KeyringError` | 위와 같음 |
| 파일이 없거나 읽을 수 없음 | `os.ReadFile`의 오류를 감싼 값 | 위와 같음 |
| 변환기를 이미 채운 옵션 | `ErrConverterSet` | 위와 같음 |
| 빈 `Codec{}`로 암호화·복호화 | `*UnknownKeyError` | 평문을 내보내지 않음 |
| 모르는 키 id, 키 id 없음 | `*UnknownKeyError` | 워크플로: 태스크 실패 뒤 재시도, 신호도 남음. 활동: 인자 해석 실패로 활동 실패, 재시도 정책을 따름. 클라이언트: 오류를 돌려받음 |
| 인증 태그·암호문·nonce·키 id 변조, 28바이트 미만 | `ErrAuthentication`을 감싼 값 | 위와 같음. 신호는 버려짐 |
| 암호화되지 않음 | `ErrNotEncrypted` | 위와 같음. 신호는 버려짐 |
| 복호화한 바이트가 `Payload`가 아님 | 그 밖의 오류 | 위와 같음 |
| 실패 정보를 복호화하지 못함 | 없음 | SDK가 오류를 무시하고 문구를 `Encoded failure`로 둠([코드](https://github.com/temporalio/sdk-go/blob/v1.53.0/converter/failure_converter.go)) |

- 고칠 수 없는 변조라면 워크플로 태스크가 실행 시간 상한까지 계속 재시도됨. 데이터를 잃지 않는 쪽을 고름. 운영자가 워크플로 태스크 실패 지표를 보고 종료
- 오류 문구에는 키 id까지만 들어감. DB에서 온 키 id는 64자까지만 따옴표로 감싸 적음

## 암호화하지 않는 값

- 워크플로 ID, 워크플로·활동·신호 이름, task queue, 검색 속성, 메모의 키 이름, 시각, 크기
- 코덱을 켜지 않은 추적 헤더. traceparent는 `task.v1` 안에 있음
- 워커 로그. Go SDK가 실패한 활동의 오류 문구를 로그에 평문으로 씀(시제품 확인). `customer` 실행의 활동 오류에는 본문을 넣지 않음
- 이벤트 본문, 요청자, 모델 출력은 위 자리에 넣지 않음. 워크플로 ID의 `dedupe_key`는 출처가 준 이벤트 id

## 키 교체

| 단계 | `write` | `keys` | 다음으로 넘어가는 조건 |
|---|---|---|---|
| 0 | 옛 키 | 옛 키 | 90일이 다가오거나 키가 샘 |
| 1 | 옛 키 | 옛 키, 새 키 | 코덱을 쓰는 모든 프로세스와 Codec Server, 전용 워커를 다시 시작함 |
| 2 | 새 키 | 옛 키, 새 키 | 모두 다시 시작한 시각을 S로 적음. 아래 확인을 마침 |
| 3 | 새 키 | 새 키 | 옛 키는 비밀값 저장소에 35일 더 보관한 뒤 폐기 |

- 1단계를 건너뛰면 먼저 바뀐 프로세스가 쓴 값을 나머지가 읽지 못함
- 3단계 전에 확인할 것
  - S 전에 시작한 실행이 없음: `temporal workflow count --query 'StartTime < "<S>"'`이 0. 닫힌 실행은 30일 뒤 지워지므로 빨라야 S에서 30일 뒤
  - 예약(Schedule)의 인자를 새 키로 다시 씀. 예약의 인자는 만들 때의 암호문으로 남고, 값을 바꾸지 않는 `Update`로도 옛 키 그대로. `Args`를 다시 채운 `Update` 뒤에 새 키가 됨(시제품 확인)
  - 객체 저장소에 옛 키로 쓴 값이 없음. [확인하는 질의](rt-claim.md#객체의-형식). 보관 기간이 워크플로보다 7일 김
- 다음 실행으로 암호문이 그대로 복사되는 경우. 새 실행의 시작 시각이 S 뒤여도 옛 키가 필요함
  - 워크플로 재시도 정책의 입력(시제품 확인)
  - Continue-As-New의 메모([코드](https://github.com/temporalio/sdk-go/blob/v1.53.0/internal/internal_task_handlers.go)의 `closeCommand`)
  - 이 런타임은 워크플로 재시도 정책과 cron 표현식을 쓰지 않고, Continue-As-New를 쓰는 워크플로에 메모를 두지 않음
- 35일은 `temporal-pg` 백업의 보관 기간. 옛 백업을 복구하면 그때의 히스토리를 읽는 데 옛 키가 필요함
- 키가 샌 경우에도 순서는 같음. 옛 키로 인증된 값은 더 이상 믿을 수 없으므로 3단계를 앞당기려면 남은 실행을 종료함
- 3단계가 일러 옛 키가 필요한 실행이 남았으면 옛 키를 `keys`에 되돌리고 다시 시작. 워크플로 태스크만 실패한 상태라 이어서 실행됨

## 다른 언어 구현

- 받을 것: 「형식」과 `testdata/codec/vectors.json`. 커밋 SHA를 고정해 받고 자기 CI에서 모든 사례를 실행
- 벡터의 키는 공개된 테스트 키. 운영 키 파일에 넣지 않음

| 키 | 형식 | 판정 |
|---|---|---|
| `keyring` | 키 파일과 같음 | 아래 사례에 쓰는 키 |
| `decode` | `{name, payload, plaintext}` | 복호화한 페이로드가 `plaintext`(protobuf 바이트의 base64)를 해석한 값과 같음 |
| `reject` | `{name, payload, error}` | `not_encrypted`, `unknown_key`, `authentication` |

- `payload`는 Codec Server가 주고받는 JSON과 같은 모양. 메타데이터의 값과 `data`가 base64
- protobuf의 map은 필드 순서가 정해지지 않아 암호문이나 `plaintext`의 바이트를 자기 인코더의 출력과 비교하지 않음
- 전용 워커가 지킬 것
  - 키 파일의 거부 조건은 위 「오류 종류와 실패 때 동작」과 같음. 키가 없으면 시작하지 않음
  - nonce는 페이로드마다 새로 뽑은 난수 12바이트
  - TypeScript SDK의 `DefaultFailureConverter`에 `encodeCommonAttributes: true`([코드](https://github.com/temporalio/sdk-typescript/blob/6f35fd2af33a8fa074c16d9cac686a65fea48791/packages/common/src/converter/failure-converter.ts))
  - 워크플로 워커는 Go가 맡고 전용 워커는 활동만 실행하므로 신호 처리는 필요 없음
- 부록 B의 TypeScript 구현이 벡터 16건에서 모두 같은 판정을 냄. 벡터의 `TypeScript가 쓴 페이로드`는 이 구현이 암호화한 값이고 Go가 읽음. 추가 인증 데이터를 빼면 벡터에서 실패(시제품 확인)

## 다른 작업과의 경계

| 작업 | 이 계약에서 가져갈 것 |
|---|---|
| #17 | `codec.Load(os.Getenv(codec.KeyringFileEnv))` 뒤 `Dial`. 워크플로 재시도 정책과 cron 표현식을 쓰지 않음 |
| #20 | 객체도 `Encode`로 암호화한 `Payload`의 protobuf 바이트로 저장. 다른 키나 형식을 만들지 않음. Web UI의 `/download`가 필요하면 #20이 추가 |
| #25, #26 | `Dial`로 연결하고 `WorkflowPanicPolicy`를 바꾸지 않음. 워크플로 ID와 `task_id`가 같은지 확인(아래 「남는 위험」) |
| #27 | 샌드박스 안 에이전트에 키 파일 경로와 `TEMPORAL_CODEC_KEYRING_FILE`을 넘기지 않음. 정책의 읽기 허용 목록에 비밀값 폴더를 넣지 않음 |
| #29 | 승인 결과를 신호로 보내는 프로세스도 `Dial`을 씀. 코덱 없이 보낸 신호는 버려짐 |
| #31 | 예약을 만들 때와 키 교체 2단계에서 `Args`를 다시 채워 `Update` |
| #40 | 위 「다른 언어 구현」과 부록 B. 코드는 ui-qa 저장소에 두고 활동의 계약은 [전용 워커 계약](rt-uiqa.md) |
| bot-loop/bot-deploy#35 | 키 파일을 읽기 전용 파일로 주입(제안: Secret `temporal-codec`, 키 `keyring.json`), `cmd/codec-server` 이미지, 환경 변수, Web UI의 `passAccessToken`, 앞단 프록시와 Codec Server 사이를 NetworkPolicy와 내부 네트워크로 제한. Codec Server에서 IdP로 나가는 경로. 어느 그룹이 볼 수 있는지 |

## 파일별 변경 목록

| 파일 | 변경 |
|---|---|
| `codec/keyring.go` | 새로 만듦. `Load`, 키 파일 검사, `KeyringError` |
| `codec/codec.go` | 새로 만듦. 형식, `Encode`, `Decode`, `Format`, 오류 |
| `codec/client.go` | 새로 만듦. 두 변환기, 워크플로 안의 변환기, `Dial` |
| `codec/http.go` | 새로 만듦. `Handler` |
| `codec/keyring_test.go`, `codec/codec_test.go`, `codec/client_test.go`, `codec/http_test.go` | 새로 만듦. 아래 「테스트」. 빌드 태그 없음 |
| `codec/integration_test.go` | 새로 만듦. `//go:build integration` |
| `cmd/codec-server/main.go`, `oidc.go`, `main_test.go`, `oidc_test.go` | 새로 만듦. 환경 변수, 서버 시작과 종료, 토큰 검증 |
| `testdata/codec/vectors.json` | 새로 만듦. 부록 A를 그대로 옮김 |
| `cmd/worker/main.go`, `main_test.go`, `integration_test.go`, `docs/design/tasks/rt-agent.md`, `rt-handler.md` | 먼저 병합된 공용 워커(#25, #27)의 연결을 `Dial`로 바꿈. `TEMPORAL_CODEC_KEYRING_FILE`이 필수가 됨 |
| `netout/usage_test.go` | `internalOnly`에 `cmd/codec-server` 추가(#24의 검사) |
| `internal/testenv/testenv.go` | `TemporalOptions(t) client.Options` 추가. 새 네임스페이스를 등록하고 주소와 이름을 돌려줌. `Temporal`은 이 함수를 쓰고 동작과 오류 문구는 그대로 |
| `README.md` | 폴더 표에 `codec/`, `cmd/codec-server/`, `testdata/codec/`. 「Temporal 페이로드 암호화」 절(환경 변수, 키 만들기, 키 교체 링크). 「통합 테스트」 표에 `TemporalOptions`. 「확인한 것과 못 한 것」 |
| `docs/design/tasks/rt-codec.md` | 구현하며 달라진 것 |
| `go.mod`, `go.sum` | `github.com/coreos/go-oidc/v3` v3.22.0(Apache-2.0). 테스트 토큰은 go-oidc의 `oidctest`로 만듦. `go mod tidy` |

- 기대값이 달라지는 기존 테스트는 없음. `TestMissingServerFails`와 `TestTemporalRunsWorkflow`가 그대로 통과해야 함
- CI 워크플로는 고치지 않음. `ci.yml`의 `go test -race ./...`와 `integration.yml`의 `make itest`가 새 패키지를 실행함
- `migrations/`, `task/`, `schema/`, `bots/`, `registry/`는 고치지 않음
- 함께 진행 중인 작업이 먼저 병합되면서 `client.Dial`을 직접 부르면 `TestOnlyCodecDials`가 실패함. 그 호출만 `Dial`로 바꾸고 PR의 「범위 밖 변경」에 적음
- `go.mod`, `go.sum`, `README.md`는 여러 작업이 고침. 충돌하면 양쪽 줄을 모두 두고 `go mod tidy`

구현 PR에서 고치지 않고 따로 올리는 것

- README 「권한 경계」 표. 사람 리뷰 두 명이 필요한 변경이라 구현과 나눔. 더할 내용
  - 행: `codec-server`, 모델 없음, Temporal 코덱 키, Web UI·CLI가 보낸 페이로드(토큰 검증 전까지)
  - 디스패처, 공용 워커, 게시기의 비밀값에 Temporal 코덱 키
- `.github/CODEOWNERS`의 `/codec/`과 `/cmd/codec-server/` 줄

## 테스트

### 안전장치별 테스트

| 안전장치 | 빼는 방법 | 실패해야 하는 테스트 |
|---|---|---|
| 인증 태그 변조 거부 | `Open`의 오류를 무시하고 받은 페이로드나 빈 페이로드를 돌려줌 | `TestDecode_RejectsTampering`, `TestVectors` |
| 키 id와 형식을 암호문에 묶음 | 추가 인증 데이터를 비움 | `TestVectors` |
| 모르는 키 id 거부 | 키가 없으면 쓰는 키로 시도하거나 페이로드를 그대로 돌려줌 | `TestDecode_RejectsUnknownKey`, `TestVectors` |
| nonce 재사용 검사 | 고정 nonce, 프로세스마다 0부터 세는 nonce로 바꿈 | `TestEncode_NonceNeverRepeats` |
| 평문 거부 | `encoding`이 다르면 그대로 통과 | `TestDecode_RejectsPlaintext`, `TestVectors` |
| 키가 없으면 시작 실패 | `Load`의 검사를 하나씩 삭제, 빈 경로면 코덱 없이 진행 | `TestLoad_Rejects`, `TestRun_MissingSettings` |
| 빈 `Codec`의 평문 방지 | `Encode`가 키가 없을 때 받은 목록을 돌려줌 | `TestZeroCodec_Fails` |
| 키 값 노출 방지 | `Format` 삭제, 포인터 리시버로 변경, JSON 오류 문구를 `Reason`에 넣음 | `TestFormat_HidesKeys`, `TestLoad_ErrorsHideKeys` |
| 코덱을 거친 연결 | `codec/`과 `internal/testenv/` 밖에서 `client.Dial`을 부름 | `TestOnlyCodecDials` |
| 변환기 덮어쓰기 거부 | 확인 삭제 | `TestDial_RejectsExistingConverter` |
| 실패 메시지 암호화 | `EncodeCommonAttributes` 삭제 | `TestFailureConverter_Encrypts`, `TestHistoryIsCiphertext` |
| 복호화 실패가 실행을 끝내지 않음 | `NewWorkflowTaskFailureError` 삭제 | `TestUndecodableResult_KeepsWorkflowOpen` |
| 모르는 키의 신호 보존 | 워크플로 안의 panic 삭제 | `TestUnknownKey_SignalSurvives` |
| 모르는 키 뒤의 이어서 실행 | 위 둘을 모두 삭제 | `TestUnknownKey_WorkflowResumes` |
| 교체 순서 | 읽는 키를 `write` 하나로 제한 | `TestRotation_AdjacentStages`, `TestRotation_ReplaysHistory` |
| Codec Server 인증 | `Authenticate` 호출 삭제, nil 허용 | `TestHandler_Status`, `TestHandler_RequiresOptions` |
| 토큰 검증 | 서명, 발급자, 대상, 만료, 그룹 확인을 하나씩 삭제 | `TestAuthenticator` |
| 네임스페이스 확인 | 비교 삭제 | `TestHandler_Status` |
| 본문 상한 | `MaxBytesReader` 삭제 | `TestHandler_Status` |

### 테스트가 확인하는 것

| 테스트 | 확인하는 것 |
|---|---|
| `TestVectors` | 부록 A의 모든 사례. `decode`와 `reject`가 비면 실패. `decode`는 `cipher.NewGCM`과 벡터의 nonce로 다시 암호화해 `data`와 같은지도 확인 |
| `TestDecode_RejectsTampering` | `data`의 모든 바이트를 하나씩 뒤집음, 끝을 자름, 0바이트. 모두 `ErrAuthentication`이고 결과는 nil |
| `TestDecode_RejectsUnknownKey` | 모르는 id, 빈 id, id 없음이 `*UnknownKeyError`. 목록의 첫 페이로드가 정상이어도 결과는 nil |
| `TestDecode_RejectsPlaintext` | `json/plain`, `encoding` 없음, nil 페이로드 |
| `TestEncode_NonceNeverRepeats` | 같은 키 파일로 만든 `Codec` 둘에서 고루틴 여덟이 같은 페이로드를 모두 10만 번 암호화. 앞 12바이트가 모두 다름 |
| `TestEncode_RoundTrip` | 메타데이터, 빈 데이터, UTF-8이 아닌 바이트. 받은 페이로드가 바뀌지 않음 |
| `TestLoad_Rejects` | 「오류 종류와 실패 때 동작」의 키 파일 조건마다 하나씩 |
| `TestLoad_ErrorsHideKeys` | 잘못된 키 파일마다 오류 문구에 키의 base64와 원래 바이트가 없음 |
| `TestFormat_HidesKeys` | `%v`, `%+v`, `%#v`, `%s`, `%d`, `%x`를 값과 포인터에. `slog`의 텍스트와 JSON 처리기 |
| `TestRotation_AdjacentStages` | 0~3단계에서 이웃한 두 단계가 서로 쓴 값을 읽음. 1단계를 건너뛴 0과 2는 `*UnknownKeyError` |
| `TestOnlyCodecDials` | 저장소의 `.go` 파일을 `go/parser`로 읽어 `go.temporal.io/sdk/client`의 `Dial`, `DialContext`, `NewClient`, `NewLazyClient`, `NewClientFromExisting`, `NewClientFromExistingWithContext` 참조를 찾음. import 별칭도 따라감. `_test.go`는 제외 |
| `TestHandler_Status` | 「HTTP 응답」 표의 행마다 하나씩. 8MiB는 상한에 걸리지 않고 1바이트 더하면 400. 401과 403에서 코덱을 부르지 않음. 401에도 CORS 헤더가 있음 |
| `TestHandler_RemoteCodec` | SDK의 `converter.NewRemotePayloadCodec`으로 왕복. 암호화된 값과 평문을 섞은 `/decode`에서 평문은 그대로 |
| `TestHandler_Logs` | 기록에 `sub`, 경로, 상태가 있고 페이로드와 토큰이 없음 |
| `TestAuthenticator` | 테스트용 발급자와 RSA 키. 정상, 토큰 없음, 다른 서명, `alg: none`, 다른 발급자, 다른 대상, 만료, 그룹 없음 |
| `TestRun_MissingSettings` | 필수 환경 변수를 하나씩 비우면 종료 코드 2와 그 이름. 키 파일이 없으면 1 |
| `TestRun_StopsOnSignal` | `/healthz`가 200을 준 뒤 종료 신호에 0으로 끝남 |

통합 테스트(`make itest`)

| 테스트 | 확인하는 것 |
|---|---|
| `TestHistoryIsCiphertext` | 이슈의 완료 조건. 활동 성공과 실패, 로컬 활동, 자식, 신호, 업데이트, 메모, 요약, Continue-As-New를 쓰는 워크플로의 히스토리를 코덱 없는 클라이언트로 읽음. 검색 속성을 뺀 페이로드가 하나 이상이고 모두 `binary/aes256gcm-v1`. protobuf JSON에 표시 문자열이 없음 |
| `TestRotation_ReplaysHistory` | 이슈의 완료 조건. 옛 키로 시작해 신호를 기다리는 실행을 1단계와 2단계 워커가 이어받아 끝냄. 히스토리에 두 키 id가 모두 있음. 2단계 키로 재생하면 통과하고 새 키만으로 재생하면 `*UnknownKeyError` |
| `TestUndecodableResult_KeepsWorkflowOpen` | 코덱 없는 클라이언트가 `CompleteActivityByID`로 넣은 평문 결과를 받은 실행이 `Running`으로 남고 `WorkflowTaskFailed`가 있음 |
| `TestUnknownKey_WorkflowResumes` | 새 키로 쓴 활동 결과를 옛 키만 가진 워커가 받으면 실행이 `Running`으로 남고, 키를 더한 워커가 끝냄. 활동 인자의 키를 모르는 활동 워커에서는 활동이 재시도됨 |
| `TestUnknownKey_SignalSurvives` | 신호의 키를 모르는 워커에서 신호가 남고, 키를 더한 워커가 그 신호로 끝냄 |

- 워커를 멈춘 뒤 `worker.PurgeStickyWorkflowCache`로 캐시를 비움. 캐시가 프로세스에 하나라 다음 워커가 멈춘 워커의 코덱을 이어 쓸 수 있음
- 워커를 멈췄다가 다른 키로 띄우는 테스트는 `StickyScheduleToStartTimeout`을 1초로 둠. 멈춘 워커의 고정 큐를 기다리는 시간을 줄임
- 재생은 `worker.NewWorkflowReplayerWithOptions`에 두 변환기를 넘김
- 페이로드를 모두 찾는 데는 `go.temporal.io/api/proxy`의 `VisitPayloads`를 씀

## 검증 명령

```sh
go mod tidy
test -z "$(gofmt -l .)" && go vet ./... && golangci-lint run ./...
golangci-lint run --build-tags integration ./...
go test -race ./codec/... ./cmd/codec-server/...
go test -race ./...
make itest
```

## 남는 위험

- Temporal DB에 쓸 수 있는 사람이 같은 키로 암호화된 페이로드를 다른 실행의 것과 맞바꾸는 경우. 인증 태그는 통과함
  - 워크플로 ID를 추가 인증 데이터에 넣지 않음. Codec Server의 요청에는 네임스페이스만 있고 워크플로 ID가 없어 사람이 볼 수 없게 됨
  - [task.v1 워크플로](rt-task-workflow.md)가 `task.v1`의 `task_id`와 워크플로 ID를 비교해 다른 실행의 입력을 거름. 승인 문서는 자체 서명이 있음
- 프로세스 메모리와 키 파일을 읽을 수 있는 사람은 모두 복호화할 수 있음
- 앞단 프록시와 Codec Server 사이의 평문 구간. 네트워크 제한은 bot-loop/bot-deploy#35

## 확인 못 하는 것

- 사내 IdP의 접근 토큰이 JWT인지, `aud`와 `groups`가 들어 있는지. Web UI는 접근 토큰을 `Authorization`에 넣음. 토큰이 JWT가 아니면 모든 요청이 401. bot-loop/bot-deploy#35에서 확인
- 실제 Web UI와 CLI를 붙인 복호화. 시제품은 SDK의 원격 코덱과 테스트용 발급자까지
- 통합 테스트가 쓰는 서버 1.33.0에서의 동작. 시제품은 1.32.3
- PostgreSQL에 저장된 바이트. 시제품은 개발 서버의 SQLite 파일에 표시 문자열이 없는 것까지 확인
- ui-qa 저장소의 실제 TypeScript 워커. 시제품 워커로는 [확인함](rt-uiqa.md#시제품-확인)
- 하루 암호화 횟수의 실제 값. 위 계산은 ADR-0005의 가정

## 부록 A. `testdata/codec/vectors.json`

```json
{
  "keyring": {"write": "test-2026-12", "keys": {"test-2026-09": "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=", "test-2026-12": "ICEiIyQlJicoKSorLC0uLzAxMjM0NTY3ODk6Ozw9Pj8="}},
  "decode": [
    {"name": "쓰는 키", "payload": {"metadata": {"encoding": "YmluYXJ5L2FlczI1NmdjbS12MQ==", "encryption-key-id": "dGVzdC0yMDI2LTEy"}, "data": "AAAAAAAAAAAAAAABAf1itxy0LMkkr/tGw0AuUG3cav6mA38cAkxMSiULguTnnpaDxSoFXz8JHQIJhXxn58ClMngSQjt6G9pi4Cn3gaNY"}, "plaintext": "ChYKCGVuY29kaW5nEgpqc29uL3BsYWluEhh7ImJvZHkiOiLrsLDtj6wg7ZmV7J24In0="},
    {"name": "읽기만 하는 키", "payload": {"metadata": {"encoding": "YmluYXJ5L2FlczI1NmdjbS12MQ==", "encryption-key-id": "dGVzdC0yMDI2LTA5"}, "data": "AAAAAAAAAAAAAAACw2ckddElub7dZFJ2ZUuB/+l5GqCCyGbBnGUpGBO0P/3GGdskltHFa7XrD6kHjwcaWHoCEFr+Wpx9zXaEt/XTGz9u"}, "plaintext": "ChYKCGVuY29kaW5nEgpqc29uL3BsYWluEhh7ImJvZHkiOiLrsLDtj6wg7ZmV7J24In0="},
    {"name": "빈 데이터", "payload": {"metadata": {"encoding": "YmluYXJ5L2FlczI1NmdjbS12MQ==", "encryption-key-id": "dGVzdC0yMDI2LTEy"}, "data": "AAAAAAAAAAAAAAADzFP9wHJfrzlaHI968Lq37BdUoRdLHCPfBA8fQgcpn2J7gbdHDYIlfr8="}, "plaintext": "ChcKCGVuY29kaW5nEgtiaW5hcnkvbnVsbA=="},
    {"name": "UTF-8이 아닌 바이트", "payload": {"metadata": {"encoding": "YmluYXJ5L2FlczI1NmdjbS12MQ==", "encryption-key-id": "dGVzdC0yMDI2LTEy"}, "data": "AAAAAAAAAAAAAAAEnqkKpzyXiDQplVzPsNqXAUDVnDymjW45gBloiq67HFgIdRTWXRTUZOyMhw8wXrg="}, "plaintext": "ChgKCGVuY29kaW5nEgxiaW5hcnkvcGxhaW4SAwD/gA=="},
    {"name": "빈 페이로드", "payload": {"metadata": {"encoding": "YmluYXJ5L2FlczI1NmdjbS12MQ==", "encryption-key-id": "dGVzdC0yMDI2LTEy"}, "data": "AAAAAAAAAAAAAAAFFvrfI8CYS1uj936MraUvfQ=="}, "plaintext": ""},
    {"name": "TypeScript가 쓴 페이로드", "payload": {"metadata": {"encoding": "YmluYXJ5L2FlczI1NmdjbS12MQ==", "encryption-key-id": "dGVzdC0yMDI2LTEy"}, "data": "kpaY+m/eBi55QZhst+Sc/nzmbY+ULatNdusmt06yev/kX+G+91BKvFX6Kfbi0UIKmGj5KVDwNwUf0WOcnNup+qNw/z70h/brzoE6c1gVFZzx"}, "plaintext": "ChYKCGVuY29kaW5nEgpqc29uL3BsYWluEht7ImZyb20iOiJ0eXBlc2NyaXB0IiwibiI6MX0="}
  ],
  "reject": [
    {"name": "인증 태그 변조", "payload": {"metadata": {"encoding": "YmluYXJ5L2FlczI1NmdjbS12MQ==", "encryption-key-id": "dGVzdC0yMDI2LTEy"}, "data": "AAAAAAAAAAAAAAAGtXYQuFuFa4ISY7LsW2o0oNk4Wxmu8VAqvN3jGav1cOTrGK39tKAdVHRvSMRSassoxwOs0mrXzDmkGTehi+fnSiVS"}, "error": "authentication"},
    {"name": "암호문 변조", "payload": {"metadata": {"encoding": "YmluYXJ5L2FlczI1NmdjbS12MQ==", "encryption-key-id": "dGVzdC0yMDI2LTEy"}, "data": "AAAAAAAAAAAAAAAHrt8uhfEV+0SKEp1hJZDHu5ffearVL1MFHBVGcCKjycoo4GY2PkIwZRWyef8ienSbqw5Xv/VMd5iePExBBCGFVv7j"}, "error": "authentication"},
    {"name": "nonce 변조", "payload": {"metadata": {"encoding": "YmluYXJ5L2FlczI1NmdjbS12MQ==", "encryption-key-id": "dGVzdC0yMDI2LTEy"}, "data": "AQAAAAAAAAAAAAAIbq3bdP43jLelB+5pOUHsNgwc2a4hH5oLuG9t8HNEDoztAEN8HtS1Bi7UciaA0+O3al6zT1SbuJkJoUyuyH88Mr16"}, "error": "authentication"},
    {"name": "다른 키 id로 바꿈", "payload": {"metadata": {"encoding": "YmluYXJ5L2FlczI1NmdjbS12MQ==", "encryption-key-id": "dGVzdC0yMDI2LTA5"}, "data": "AAAAAAAAAAAAAAAJUYcXhLVuaI4aow/OFoY2zBwZ/jBmMUsYUubq8w5ZLB6jgP03osMycOj0v6sLdPdts8xeZ/Q6yNsGX06xynfwq17V"}, "error": "authentication"},
    {"name": "추가 인증 데이터 없이 암호화", "payload": {"metadata": {"encoding": "YmluYXJ5L2FlczI1NmdjbS12MQ==", "encryption-key-id": "dGVzdC0yMDI2LTEy"}, "data": "AAAAAAAAAAAAAAAKNbiPhUVn8e/kxuYAkrXq0JG6QPOJ9u/Q/yX8lnQwqwpys6Yo2aTyS7RVoHnmQhB3O7UH4z0g/B89Kv5RlYt7T2Jj"}, "error": "authentication"},
    {"name": "28바이트보다 짧음", "payload": {"metadata": {"encoding": "YmluYXJ5L2FlczI1NmdjbS12MQ==", "encryption-key-id": "dGVzdC0yMDI2LTEy"}, "data": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}, "error": "authentication"},
    {"name": "모르는 키 id", "payload": {"metadata": {"encoding": "YmluYXJ5L2FlczI1NmdjbS12MQ==", "encryption-key-id": "dGVzdC0yMDI3LTAz"}, "data": "AAAAAAAAAAAAAAALFWMMOvvoCRWYL8/0iWAUQSIWlBH/4Vb1m2+bL9XahWfKWJ4v6d2UaTFJ+xCkkf0Z51BvQMHcCjGfn9+bO5wnfhu0"}, "error": "unknown_key"},
    {"name": "키 id 없음", "payload": {"metadata": {"encoding": "YmluYXJ5L2FlczI1NmdjbS12MQ=="}, "data": "AAAAAAAAAAAAAAAMdlNqP8j+Pi2RqDR4JSvpRyffCxB+5WDMQRCUYXKXNTXFHUnDZC1cNdAti9hByQjyg4AYOOQ84EZuj4NUwug331bD"}, "error": "unknown_key"},
    {"name": "평문", "payload": {"metadata": {"encoding": "anNvbi9wbGFpbg=="}, "data": "Iu2PieusuCI="}, "error": "not_encrypted"},
    {"name": "encoding 없음", "payload": {"metadata": {}, "data": "Iu2PieusuCI="}, "error": "not_encrypted"}
  ]
}
```

## 부록 B. TypeScript 구현

ESM. TypeScript 7.1.2와 `@types/node` 26.6.12의 `strict` 검사를 통과하고 Node 24에서 빌드 없이 실행됨(시제품 확인). 키 파일의 형식 검사 중 JSON 중복 키와 모르는 필드, 키 id 형식, 같은 키의 중복은 #40이 더함

```ts
import { webcrypto } from 'node:crypto';
import { METADATA_ENCODING_KEY, type Payload, type PayloadCodec } from '@temporalio/common';
import proto from '@temporalio/proto';

const { Payload: PayloadMessage } = proto.temporal.api.common.v1;
const ENCODING = 'binary/aes256gcm-v1';
const KEY_ID = 'encryption-key-id';
const NONCE_BYTES = 12;
const TAG_BYTES = 16;
const text = new TextEncoder();
const utf8 = (b?: Uint8Array | null) => new TextDecoder().decode(b ?? new Uint8Array());

export type Keyring = { write: string; keys: Record<string, string> };

export class PayloadCipher implements PayloadCodec {
  readonly #write: string;
  readonly #keys: Map<string, webcrypto.CryptoKey>;

  private constructor(write: string, keys: Map<string, webcrypto.CryptoKey>) {
    this.#write = write;
    this.#keys = keys;
  }

  static async create(ring: Keyring): Promise<PayloadCipher> {
    const keys = new Map<string, webcrypto.CryptoKey>();
    for (const [id, value] of Object.entries(ring.keys)) {
      const raw = Buffer.from(value, 'base64');
      if (raw.length !== 32 || raw.toString('base64') !== value) throw new Error(`키 파일 오류: ${id}`);
      keys.set(id, await webcrypto.subtle.importKey('raw', raw, 'AES-GCM', false, ['encrypt', 'decrypt']));
    }
    if (!keys.has(ring.write)) throw new Error('키 파일 오류: write가 keys에 없음');
    return new PayloadCipher(ring.write, keys);
  }

  async encode(payloads: Payload[]): Promise<Payload[]> {
    return Promise.all(
      payloads.map(async (payload) => {
        const nonce = webcrypto.getRandomValues(new Uint8Array(NONCE_BYTES));
        const plain = PayloadMessage.encode(payload).finish();
        const sealed = await webcrypto.subtle.encrypt(params(this.#write, nonce), this.#key(this.#write), new Uint8Array(plain));
        return {
          metadata: { [METADATA_ENCODING_KEY]: text.encode(ENCODING), [KEY_ID]: text.encode(this.#write) },
          data: Buffer.concat([nonce, new Uint8Array(sealed)]),
        };
      }),
    );
  }

  async decode(payloads: Payload[]): Promise<Payload[]> {
    return Promise.all(
      payloads.map(async (payload) => {
        if (utf8(payload.metadata?.[METADATA_ENCODING_KEY]) !== ENCODING) throw new Error('not_encrypted');
        const id = utf8(payload.metadata?.[KEY_ID]);
        const key = this.#key(id);
        const data = new Uint8Array(payload.data ?? []);
        if (data.length < NONCE_BYTES + TAG_BYTES) throw new Error('authentication');
        const plain = await webcrypto.subtle
          .decrypt(params(id, data.subarray(0, NONCE_BYTES)), key, data.subarray(NONCE_BYTES))
          .catch(() => {
            throw new Error('authentication');
          });
        return PayloadMessage.decode(new Uint8Array(plain));
      }),
    );
  }

  #key(id: string): webcrypto.CryptoKey {
    const key = this.#keys.get(id);
    if (!key) throw new Error('unknown_key');
    return key;
  }
}

function params(id: string, iv: Uint8Array<ArrayBuffer>): webcrypto.AeadParams {
  return { name: 'AES-GCM', iv, tagLength: TAG_BYTES * 8, additionalData: text.encode(`bot-loop/temporal-payload/v1\0${id}`) };
}
```
