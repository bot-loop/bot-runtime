# 봇 워크로드 토큰 wltoken.v1 계약

- 작업: `rt.wltoken`(#32). 구현은 `rt.wltoken.impl`
- 근거: [온톨로지 권한 설계](https://github.com/bot-loop/ontology/blob/main/docs/design/architecture.md#권한), [작업 메시지 계약](rt-task.md), ADR-0002, [bot-deploy ADR-0005](https://github.com/bot-loop/bot-deploy/tree/main/docs/decisions)
- 확인 표시: 「시제품 확인」은 2026-12-24에 저장소 밖 사본에 이 계약대로 만들어 돌려 본 결과(Go 1.27.4, `github.com/golang-jwt/jwt/v5` v5.4.0, macOS). 시제품은 저장소에 넣지 않음

## 목표

- 실행 하나에만 쓰는 토큰을 ES256 JWT로 고정. claim의 원본은 `schema/wltoken.v1.json`
- 토큰은 실행 시간 상한과 같이 끝남
- 온톨로지 API가 토큰만 보고 봇, 정의 버전, 허용된 질의·액션, 요청자를 앎. 「봇 정의 범위 ∩ 요청자 권한」의 재료
- 사람부터 현재 봇까지의 사슬을 한 함수가 만들고, 토큰의 `act_chain`과 기록의 `bot.actor_chain`이 그 값을 씀
- 검증 벡터로 ontology의 구현이 같은 판정을 냄

## 범위 밖

| 항목 | 맡는 이슈 |
|---|---|
| 발급 활동을 디스패처에 붙임, 제안 API에 토큰을 실어 보냄, README 「권한 경계」 표 변경 | #29 |
| 프록시의 토큰 파일 만들기와 지우기 | 에이전트 #27, 선언형 #25 |
| `bot.actor_chain`을 실행 기록에 적음 | #30 |
| 토큰 검증, 요청자를 `Person`으로 바꾸기, 교집합 계산, 거부 응답 | ontology#25 |
| 서명 키 Secret과 공개 키 배포 | bot-deploy(#29와 함께) |
| 봇이 봇을 부르는 실행을 시작하는 경로 | 맡은 이슈가 없음. 이 계약은 사슬의 형식과 계산만 정함 |

- 구현이 끝나도 토큰을 부르는 프로세스는 없음. 디스패처와 워커가 아직 main에 없고, ontology#25가 벡터를 먼저 필요로 함

## 결정

### ES256과 golang-jwt

- 라이브러리는 `github.com/golang-jwt/jwt/v5` v5.4.0. 허용 알고리즘, 대상, 시각을 파서 옵션으로 받음([문서](https://pkg.go.dev/github.com/golang-jwt/jwt/v5))
- 알고리즘은 ES256(P-256) 하나
  - Ed25519의 JWT 이름 `EdDSA`는 [RFC 9864](https://www.rfc-editor.org/rfc/rfc9864#section-4.1.2)가 Deprecated로 바꿨고, golang-jwt v5.4.0은 새 이름 `Ed25519`를 지원하지 않음([코드](https://github.com/golang-jwt/jwt/blob/v5.4.0/ed25519.go))
- 헤더는 `alg`, `typ`, `kid` 셋. `typ`은 `wltoken.v1+jwt`. 같은 키로 다른 종류의 JWT를 만들더라도 섞이지 않음([RFC 8725 3.11](https://www.rfc-editor.org/rfc/rfc8725#section-3.11))
- `kid`는 공개 키의 [RFC 7638](https://www.rfc-editor.org/rfc/rfc7638) 지문(SHA-256, base64url). 키 이름을 따로 정하거나 배포하지 않음

### 토큰 하나에 범위 하나

- `scope`는 `query`나 `propose` 중 하나. 질의와 제안을 다 하는 실행은 토큰 둘을 받음
- 에이전트 실행에서 bot-guard 프록시에 주는 토큰은 `query`뿐. 제안은 워커가 `propose` 토큰으로 냄
- ontology ADR-0003의 「봇 토큰에는 `propose` 범위만 있다」와 #32의 「범위(`query`, `propose`)」가 다름. 이슈를 따름. 승인과 실행 범위가 없으므로 모델이 제안까지만 한다는 ADR의 결정은 그대로임
- 정의의 목록을 토큰에 담음. `query`면 `queries`(정의의 `tools` 가운데 온톨로지 저장된 질의의 이름), `propose`면 `actions`
  - 온톨로지의 `Bot` 객체에는 도구와 액션이 없음. 정의를 온톨로지로 복제하면 실행 중인 정의 버전과 어긋나는 시간이 생김
- `owner`(소유 팀)와 `data_scope`도 담음. 예약 실행의 팀 권한과 `data:customer` 표지 판단에 필요함

### 만료는 실행 시작 시각에서 계산

| 실행 | `exp` |
|---|---|
| 승인 전 | `min(시작 시각 + budget.timeout_seconds, deadline)` |
| 승인 뒤 | `min(승인 뒤 단계의 시작 시각 + budget.timeout_seconds, 승인 문서의 expires_at)` |

- 발급 시각에서 세면 재시도할 때마다 만료가 늦어짐. 시작 시각은 재시도해도 같은 값을 넘김
- 승인 뒤에 `deadline`을 쓰지 않는 이유: 승인 대기가 `deadline`보다 길 수 있음. 이 단계는 모델을 부르지 않음
- `exp`는 초 아래를 버린 값
- `exp`에는 시계 여유가 없음. `now >= exp`면 거부([RFC 7519 4.1.4](https://www.rfc-editor.org/rfc/rfc7519#section-4.1.4))
- `iat`는 검증하는 쪽 시계보다 30초까지 앞서도 됨
- 유효 시간의 상한은 24시간. `bot.v1`의 `timeout` 최댓값과 같음

### 사슬은 `task.Task.ActChain`이 만듦

- 첫 값은 요청자(있으면), 그다음은 부른 순서대로 `bot:<id>`, 끝은 현재 봇
- 토큰은 배열로, 기록은 bot-record 형식대로 쉼표로 이어 적음(`ActorChain`). 두 값 모두 `ActChain`의 결과
- 다른 봇이 부른 실행은 `task.v1`의 새 선택 필드 `called_by`에 부른 실행의 사슬을 담고 `trigger`가 `bot`
- 쉼표가 든 계정은 `called_by`와 토큰의 스키마가 거부. 기록에서 봇이 하나 더 있는 것처럼 보이는 값을 막음
- [RFC 8693](https://www.rfc-editor.org/rfc/rfc8693#section-4.1)의 `act`(중첩 객체)를 쓰지 않음. 배열이면 기록과 같은 값인지 바로 비교할 수 있음

### 요청자는 출처의 계정 그대로

- `on_behalf_of`는 `task.v1`의 값(`slack:<팀>/<사용자>`, `github:<login>`, `jira:<사이트>/<accountId>`)을 복사
- `Person`으로 바꾸는 일은 온톨로지가 함. 도구 ID와 사람의 대응은 온톨로지의 `Person`에만 있고 `pii` 표지가 붙어 있음
- [작업 메시지 계약](rt-task.md)이 #32로 넘긴 「사람 객체로 바꾸기」는 이 결정으로 ontology#25가 맡음

### `approval_id`는 승인 문서의 `proposal_id`

- 승인 문서 v2에는 문서 자신의 id가 없음. 온톨로지의 `Approval` 객체는 승인자마다 하나라 2인 승인에서는 값이 둘이 됨
- 승인 전 실행의 토큰에는 필드 자체가 없음

### 서명 키는 디스패처에만

| 안 | 판단 |
|---|---|
| 워커가 서명 | 쓰지 않음. 모델 출력을 읽는 프로세스가 아무 봇과 사람의 토큰을 만들 수 있게 됨 |
| 디스패처가 시작할 때 서명해 `task.v1`에 넣음 | 쓰지 않음. 예약 실행은 디스패처를 거치지 않고, 승인 뒤 토큰은 시작할 때 만들 수 없음 |
| 디스패처가 Temporal 활동으로 서명(채택) | 새 수신 주소가 필요 없음. 워커는 토큰만 받음 |

README 「권한 경계」 표를 바꾸는 PR은 사람 리뷰 두 명을 거침(저장소 규칙). 표는 #29의 PR에서 바꾸고 `rt.wltoken.impl`은 고치지 않음

- 디스패처 행의 비밀값에 「워크로드 토큰 서명 키」
- 공용 워커 행의 비밀값에 「실행 하나짜리 워크로드 토큰(`query`, `propose`)」

발급 활동이 지킬 것(#29)

- 디스패처만 받는 전용 task queue에서 실행
- 인자는 범위, 시작 시각, 승인 정보. 봇, 요청자, 사슬은 인자로 받지 않음
- 작업은 Temporal 실행 기록에서 읽음. 실행은 `activity.GetInfo`가 주는 id로 찾음

| 실행 | 작업을 읽는 곳 |
|---|---|
| 이벤트 | 시작 이벤트의 입력. 디스패처가 씀 |
| 예약 | 디스패처가 실행한 `FromSchedule` 활동(#31)의 결과 |
| Continue-As-New로 이어짐(#21) | `FirstExecutionRunId`의 시작 이벤트. 이어진 실행의 입력은 워커가 쓴 값임 |
| 부모 워크플로가 있음 | 읽지 않고 거부. 시작 입력을 워커가 씀 |

- 정의는 작업의 `bot_version`과 같은 버전을 넘김
- 활동 결과가 실행 기록에 남으므로 Payload Codec(#19) 없이는 켜지 않음
- 디스패처가 활동을 받고 실행 기록을 읽도록 Temporal 역할을 더함(bot-deploy#34)

## 토큰 형식

원본은 `schema/wltoken.v1.json`(부록 A)

| claim | 필수 | 값 |
|---|---|---|
| `iss` | 항상 | `bot-runtime` |
| `aud` | 항상 | `["ontology"]`. 원소가 하나인 배열 |
| `sub` | 항상 | `bot:<id>` |
| `iat`, `exp` | 항상 | 초 단위 정수 |
| `jti` | 항상 | 토큰마다 다른 난수(`crypto/rand.Text`). 로그에서 토큰을 가리킬 때 씀 |
| `bot_version` | 항상 | 작업의 `bot_version` |
| `trace_id` | 항상 | 작업의 `traceparent`에서 trace id 32자 |
| `trigger` | 항상 | `human`, `interject`, `schedule`, `bot` |
| `on_behalf_of` | `human` | 요청자. `schedule`에는 있으면 거부 |
| `act_chain` | 항상 | 사슬. 9개까지 |
| `owner` | 항상 | 정의의 소유 팀 |
| `data_scope` | 항상 | `internal`, `customer` |
| `scope` | 항상 | `query`, `propose` |
| `queries` | `query` | 부를 수 있는 저장된 질의 이름 |
| `actions` | `propose` | 제안할 수 있는 액션 유형 id |
| `approval_id` | 승인 뒤 | 승인 문서의 `proposal_id` |

스키마로 볼 수 없어 코드가 보는 것

- `act_chain`의 끝이 `sub`와 같음
- `on_behalf_of`가 있으면 `act_chain`의 처음과 같음. 없으면 사슬에 `bot:` 값만 있음
- 사슬의 둘째부터는 `bot:` 값
- `0 < exp - iat <= 86400`

크기는 4096바이트까지

- bot-guard 프록시가 받는 토큰 파일의 상한과 같음([bg-16](https://github.com/bot-loop/bot-guard/blob/main/docs/design/tasks/bg-16.md#토큰)). 글자도 프록시가 받는 `[A-Za-z0-9._-]` 안에 있음
- 질의 1개인 토큰이 756바이트, 이름이 30자인 질의 50개를 담은 토큰이 2,939바이트(시제품 확인)
- 이름이 64자인 질의 50개는 상한을 넘어 발급에 실패함(시제품 확인)

호환 규칙

- 모르는 claim은 무시. 권한 판단을 바꾸지 않는 선택 필드만 v1 안에서 더함
- 권한을 좁히는 claim은 `typ`을 `wltoken.v2+jwt`로 올려 더함. 옛 검증기가 모르고 지나치면 좁힌 권한이 적용되지 않음

## `task.v1` 변경

선택 필드와 enum 값의 추가라 `task.v1` 안에서 함. 아직 배포한 워커가 없음

- `trigger`에 `bot` 추가. bot-record의 `bot.trigger` 값과 같음
- `called_by`: 부른 실행의 `ActChain`. 1~8개. `trigger`가 `bot`이면 필수, 아니면 거부
- 예약 실행이 부른 봇도 `event_ref.source`는 `schedule`. 이때 `trigger`는 `schedule`이나 `bot`
- 기존 골든 파일과 `cases.json`의 사례는 모두 그대로 통과함(시제품 확인)

## Go 인터페이스

### 패키지 `schema`

```go
//go:embed wltoken.v1.json
var WltokenV1 string
```

### 패키지 `task`

```go
const TriggerBot = "bot"

type Task struct {
	// 지금 필드
	CalledBy []string `json:"called_by,omitempty"` // OnBehalfOf 다음. TriggerBot일 때만 있다
}

// CallFrom은 다른 봇의 실행 parent가 부른 작업으로 바꾼다. t는 FromEvent나 FromSchedule로 만든 값이다.
func (t Task) CallFrom(parent Task) (Task, error)

// ActChain은 요청한 사람부터 이 봇까지의 사슬이다.
func (t Task) ActChain() []string

// ActorChain은 bot-record의 bot.actor_chain 값이다. ActChain을 쉼표로 잇는다.
func (t Task) ActorChain() string
```

- `CallFrom`은 `trigger`를 `bot`으로, `on_behalf_of`를 `parent`의 값으로, `called_by`를 `parent.ActChain()`으로 채우고 스키마로 검사
- 요청자가 없는 실행이 부른 봇에도 요청자가 없음. `t`의 이벤트에 있던 사용자로 채우지 않음
- 이미 `called_by`가 있는 작업, 사슬이 9개를 넘는 작업은 `*InvalidError`
- `traceparent`는 바꾸지 않음. 부른 실행의 trace를 잇는 일은 작업을 만드는 쪽이 `Run.TraceParent`로 함

### 패키지 `wltoken`

```go
const (
	Issuer      = "bot-runtime"
	Audience    = "ontology"
	Type        = "wltoken.v1+jwt"
	MaxBytes    = 4096
	MaxLifetime = 24 * time.Hour
	ClockSkew   = 30 * time.Second // iat에만 적용

	ScopeQuery   = "query"
	ScopePropose = "propose"
)

var (
	ErrRunOver, ErrScope                            error // Mint
	ErrUntrusted, ErrExpired, ErrAudience, ErrOtherBot error // Verify, CheckBot
)

// InvalidError는 값이 계약에 맞지 않을 때의 오류다. 키와 토큰의 일부를 담지 않는다.
type InvalidError struct{ Reason string }

// Request는 토큰 하나의 발급 요청이다.
type Request struct {
	Task      task.Task
	Bot       *botdef.Definition
	Version   string    // Bot의 botdef.Version
	Scope     string    // ScopeQuery나 ScopePropose
	StartedAt time.Time // 실행이 시작한 시각. 재시도해도 같은 값
	Approval  *Approval // 승인 뒤 실행에만 있다
}

// Approval은 서명을 확인한 승인 문서 v2의 값이다.
type Approval struct {
	ID        string // proposal_id
	ExpiresAt time.Time
}

// NewSigner의 privateKey는 PKCS#8 DER을 한 줄 base64로 적은 것이다. 끝 줄바꿈 하나는 받는다.
func NewSigner(privateKey []byte, r *registry.Registry) (*Signer, error)
func (s *Signer) Mint(r Request, now time.Time) (Token, error)

// NewVerifier의 publicKeys는 PUBLIC KEY 블록을 이어 붙인 PEM이다.
func NewVerifier(publicKeys []byte, audience string) (*Verifier, error)
func (v *Verifier) Verify(compact string, now time.Time) (Claims, error)

// Claims의 json 태그는 claim 이름이다. 선택 필드는 omitempty다.
type Claims struct {
	Issuer              string
	Audience            []string
	Subject             string
	IssuedAt, ExpiresAt int64
	ID                  string // jti
	BotVersion, TraceID string
	Trigger, OnBehalfOf string
	ActChain            []string
	Owner, DataScope    string
	Scope               string
	Queries, Actions    []string
	ApprovalID          string
}

// CheckBot은 botID의 실행에서 온 토큰인지 본다.
func (c Claims) CheckBot(botID string) error

// Token은 서명한 토큰이다. fmt와 JSON 출력에는 값이 나오지 않는다. 필드는 비공개다.
type Token struct{ compact string }

// Compact는 Authorization 헤더, 프록시의 토큰 파일, 발급 활동의 결과에만 쓴다.
func (t Token) Compact() string
func (t Token) Format(f fmt.State, verb rune)
func (t Token) MarshalJSON() ([]byte, error) // 언제나 오류
```

- `Mint`의 순서: 작업과 정의의 id·버전 대조 → 시작 시각이 `now`보다 늦지 않은지 → 범위의 목록 채우기 → `exp` 계산 → `Verify`와 같은 형식 검사 → 서명 → 크기
- `Verify`의 순서: 크기 → JWT 읽기 → `alg` → `typ`, `crit`, `kid` → 서명 → `exp` → `aud` → 스키마와 형식 → `iat`
- `query`의 목록은 정의의 `tools` 순서. 같은 질의를 쓰는 도구가 둘이면 한 번만 적음
- `Token`을 다른 구조체의 비공개 필드에 담으면 `fmt`가 `Format`을 부르지 못해 값이 나옴
- 파서 옵션은 `WithValidMethods([]string{"ES256"})`, `WithAudience`, `WithTimeFunc`, `WithStrictDecoding` 넷
  - `WithLeeway`는 쓰지 않음. `exp`에도 여유가 생김
- 스키마 검사는 서명을 확인한 뒤에 함. 서명 전의 바이트는 JWT 라이브러리만 읽음
- `nbf`는 발급하지 않음. 계약에 없는 claim이지만 파서가 확인해 앞날의 `nbf`가 있으면 `*InvalidError`
- `crit`가 있는 토큰은 거부. golang-jwt v5.4.0의 파서는 `crit`를 확인하지 않음([코드](https://github.com/golang-jwt/jwt/blob/v5.4.0/parser.go))

## 오류 종류와 실패 때 동작

발급

| 상황 | 돌려주는 값 | 부르는 쪽 동작 |
|---|---|---|
| 작업과 정의의 봇 id나 버전이 다름 | `*InvalidError` | 실행 실패. 재시도하지 않음 |
| 시작 시각이 `now`보다 늦음, 빈 `proposal_id`, 사슬이나 값이 형식 위반, 4096바이트 초과 | `*InvalidError` | 같음 |
| 정의에 그 범위의 도구나 액션이 없음, 모르는 범위 | `ErrScope` | 같음. 빈 목록의 토큰은 만들지 않음 |
| `exp`가 `now`보다 늦지 않음 | `ErrRunOver` | 시간 초과로 끝냄 |
| 서명 키를 읽지 못함 | `NewSigner`의 `*InvalidError` | 프로세스 시작 실패 |

검증. 「코드」는 벡터의 `expect` 값

| 상황 | 돌려주는 값 | 코드 |
|---|---|---|
| 유효 | `Claims` | `ok` |
| `alg`가 ES256이 아님, 다른 `typ`, `crit` 있음, 모르는 `kid`, 서명이 틀림 | `ErrUntrusted` | `untrusted` |
| 만료 | `ErrExpired` | `expired` |
| 다른 대상 | `ErrAudience` | `audience` |
| 크기 초과, JWT로 읽을 수 없음, 스키마 위반, 사슬·유효 시간·`iat` 위반 | `*InvalidError` | `invalid` |
| 다른 봇의 토큰 | `CheckBot`의 `ErrOtherBot` | `other_bot` |
| 공개 키가 없음, P-256이 아님, `PUBLIC KEY`가 아닌 블록, 깨진 블록, 블록 밖의 글자, 빈 대상 | `NewVerifier`의 `*InvalidError` | 벡터 없음. 프로세스 시작 실패 |

- 스키마 위반의 `Reason`에는 어긴 자리와 키워드만 적음(`/act_chain/0 pattern`). 값이 든 `schema.ViolationError.Reason`은 옮기지 않음
- 오류면 `Claims`는 빈 값. 결함이 여럿이면 `Verify`의 순서에서 먼저 걸린 것 하나를 돌려줌
- 어느 오류든 요청을 거부함. 봇 자신의 권한이나 익명으로 이어 가지 않음
- 이 패키지는 재시도하거나 기록하지 않음

## 키

만들기

```sh
umask 077
openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -pkeyopt ec_param_enc:named_curve |
  openssl pkcs8 -topk8 -nocrypt -outform DER | openssl base64 -A > signing-key
openssl base64 -d -A -in signing-key | openssl pkey -inform DER -pubout > public-keys.pem
```

- OpenSSL 4.1.1과 macOS의 LibreSSL 3.3.6에서 만든 키를 모두 읽음(시제품 확인). LibreSSL은 `ec_param_enc:named_curve`를 빼면 곡선 이름 대신 매개변수를 풀어 적음
- 한 줄 base64인 이유: bot-deploy의 `.env`가 한 줄 값만 받음([비밀값](https://github.com/bot-loop/bot-deploy/blob/main/docs/design/secrets.md))
- bot-deploy에서 쓸 이름: Secret `wltoken-signing`의 키 `private-key`(`.env` 이름 `WLTOKEN_SIGNING_KEY`), 공개 키는 ConfigMap `wltoken-public-keys`의 `public-keys.pem`. 디스패처와 온톨로지 API는 파일로 읽음

교체

1. 새 공개 키를 온톨로지의 `public-keys.pem` 뒤에 붙이고 API 인스턴스를 모두 다시 띄움
2. 디스패처의 서명 키를 바꾸고 모두 다시 띄움
3. 옛 키로 서명한 디스패처가 모두 내려간 때부터 24시간 뒤에 옛 공개 키를 지우고 API를 다시 띄움

- 키가 샜으면 옛 공개 키부터 지움. 실행 중인 봇의 토큰도 함께 거부됨
- 토큰 하나를 만료 전에 폐기하는 방법은 없음

## ontology가 지킬 것

- `testdata/wltoken/vectors.json`과 `schema/wltoken.v1.json`을 커밋 SHA와 SHA-256을 고정해 복사하고 자기 CI에서 벡터를 실행. 이 저장소의 Go 타입은 가져다 쓰지 않음(README 「경계 프로토콜」)
- 라이브러리의 기본값에 기대지 않음. 예: go-jose v4.1.9의 `Claims.Validate`는 만료에 1분의 여유를 두고, 여유를 0으로 해도 `now == exp`인 토큰을 통과시킴. `typ`도 보지 않음(벡터로 확인)
- 토큰 세 조각이 모두 base64url 정규형인지 확인. 디코딩한 바이트를 채움 문자 없이 다시 인코딩한 값이 원래 글자와 다르면 거부(`invalid`)
  - 끝 글자의 남는 비트, 줄바꿈, 채움 문자 `=`가 걸림. 서명은 서명 대상이 아니므로 키 없이도 같은 토큰을 다른 글자로 적을 수 있음
  - jose 6.3.1은 기본값에서 이런 토큰을 받아들임. 정규형 확인을 빼면 벡터 6개의 판정이 `ok`로 바뀜(벡터로 확인)
- claim JSON의 객체에 같은 이름이 두 번 있으면 값이 같아도 거부(`invalid`). 모르는 claim 안의 객체도 같음
  - [RFC 7519 4](https://www.rfc-editor.org/rfc/rfc7519#section-4)는 거부와 마지막 값 사용을 모두 허용. 검증기마다 다른 값을 읽지 않도록 거부로 고정
  - `JSON.parse`는 마지막 값을 쓰고 알리지 않으므로 jose를 쓰면 따로 확인해야 함
- claim 이름은 대소문자까지 같아야 함. `Owner`는 `owner`가 아니라 모르는 claim
- `aud`는 문자열이면 거부. 라이브러리는 대개 문자열과 배열을 모두 받음
- `nbf`가 있으면 검증 시각보다 늦을 때 거부. 여유를 두지 않음
- 질의는 이름이 `queries`에, 제안은 액션이 `actions`에 있어야 함. `scope`가 맞지 않으면 거부
- 제안의 `requested_by`는 토큰의 `sub`로 채움. 요청 본문의 값이 다르면 거부
- `approval_id`가 있으면 그 제안의 `requested_by`가 `sub`와 같은지, 승인됐는지 확인. 발급하는 쪽은 이 값을 온톨로지에 묻지 않음

읽기 권한의 기준

| 토큰 | 기준 |
|---|---|
| `on_behalf_of`가 있음(`human`, `interject`, `bot`) | 그 계정의 `Person` 권한과 교집합. `Person`을 찾지 못하면 거부 |
| `schedule` | `owner` 팀의 권한 |
| `on_behalf_of`가 없는 `interject`, `bot` | 거부 |

- 마지막 행은 [작업 메시지 계약](rt-task.md)의 「요청자 없이 권한을 넓히지 않음」. 예약 실행이 부른 봇에 그 봇의 소유 팀 권한을 주면 부른 봇에 없던 권한이 생길 수 있음

## 샌드박스와 토큰

- 에이전트 실행에서 토큰을 갖는 곳은 워커와 bot-guard 프록시뿐
- 프록시는 `token_file`을 호출마다 읽음([bg-16](https://github.com/bot-loop/bot-guard/blob/main/docs/design/tasks/bg-16.md#토큰)). 토큰이 실행마다 다르므로 프록시도 실행마다 하나를 띄움
- 토큰 파일: 권한 0600, 샌드박스 정책의 `read`와 `write` 밖, 실행이 끝나면 지움
- 런처와 CLI의 인자, 환경 변수, 표준 입력에 토큰과 토큰 파일 경로를 넣지 않음
- 이슈의 완료 조건 「샌드박스 환경 변수에 토큰 없음」은 #27이 `worker/agent/`의 `TestAgent_EnvironmentHasNoToken`으로 확인. 가짜 CLI가 받은 환경 변수, 인자, 표준 입력을 모두 적게 하고, 프록시의 토큰 파일에 있는 값이 거기에 없는지 봄
  - 그 전까지 #32는 닫지 않음. `rt.wltoken.impl`의 PR은 `Refs #32`

## 파일별 변경 목록

| 파일 | 변경 |
|---|---|
| `schema/wltoken.v1.json` | 새로 만듦. 부록 A |
| `schema/embed.go` | `WltokenV1` 추가 |
| `schema/validate.go`, `schema/validate_test.go` | `ViolationError`에 값이 없는 `Places` 추가. 있던 `Reason`은 그대로 |
| `schema/task.v1.json` | 부록 B |
| `task/task.go` | `TriggerBot`, `Task.CalledBy` |
| `task/chain.go` | 새로 만듦. `CallFrom`, `ActChain`, `ActorChain` |
| `task/chain_test.go` | 새로 만듦. 아래 「테스트」 |
| `task/testdata/bot-call.task.json` | 새로 만듦. `slack-mention.task.json`에서 봇만 `doc-search`로 바꾸고 `doc-answer`가 부른 작업 |
| `task/testdata/cases.json` | `required`에 `bot-call.task.json`, `schema`에 아래 사례 |
| `wltoken/wltoken.go` | 새로 만듦. 상수, 오류, `Claims`, `Token`, 형식 검사 |
| `wltoken/key.go` | 새로 만듦. 키 읽기, `kid` 계산 |
| `wltoken/sign.go` | 새로 만듦. `Signer`, `Mint` |
| `wltoken/verify.go` | 새로 만듦. `Verifier`, `Verify` |
| `wltoken/vectors_test.go`, `wltoken/mint_test.go`, `wltoken/key_test.go` | 새로 만듦. 아래 「테스트」. 빌드 태그 없음 |
| `testdata/wltoken/vectors.json` | 새로 만듦. 아래 「검증 벡터」 |
| `go.mod`, `go.sum` | `github.com/golang-jwt/jwt/v5` v5.4.0. 간접 의존성은 늘지 않음(시제품 확인) |
| `.github/CODEOWNERS` | `/wltoken/`, `/testdata/wltoken/` 줄 추가. 소유자는 `/schema/`와 같음. 있던 줄은 그대로 |
| `README.md` | 폴더 표의 `schema/`(`wltoken.v1`)와 `wltoken/` 행, 「경계 프로토콜」 표에 「워커 → 온톨로지 API: `wltoken.v1` JWT」 행, 「확인한 것과 못 한 것」. 「권한 경계」 표는 고치지 않음 |
| `docs/design/tasks/rt-task.md` | 「범위 밖」의 #32 행, `trigger`와 `called_by` 필드, 「`trigger`를 정하는 규칙」의 `bot` 줄, Go 인터페이스, 골든 파일 표, `cases.json` 사례, 부록 A |
| `docs/design/tasks/rt-wltoken.md` | 구현하며 달라진 것 |

- 기대값이 달라지는 기존 테스트는 없음. `TestSchema_RequiredFields`는 골든 파일마다 `required` 항목을 요구하므로 `bot-call.task.json`과 `cases.json`을 함께 더함
- CI 워크플로와 마이그레이션은 고치지 않음. `ci.yml`의 `go test -race ./...`가 새 패키지를 실행함
- 다른 작업과 겹치는 파일
  - `schema/task.v1.json`, `task/task.go`, `cases.json`: #20은 `body_ref`를 만드는 경로, #23은 `budget`의 선택 필드, #33은 `trigger`의 `button`을 맡음. 이 작업은 `called_by`와 `bot`만 더함. 뒤에 병합하는 쪽이 합침
  - `worker/agent/`는 #27이 고침. 이 작업은 손대지 않음

## 테스트

### 검증 벡터

`testdata/wltoken/vectors.json`

| 키 | 형식 |
|---|---|
| `audience` | 검증기에 넘길 대상 |
| `keys` | `{name, kid, public_key, private_key}`. [RFC 7515 A.3](https://www.rfc-editor.org/rfc/rfc7515#appendix-A.3)과 [RFC 7517 A.2](https://www.rfc-editor.org/rfc/rfc7517#appendix-A.2)의 공개 시험 키. 운영에서 쓰지 않음 |
| `vectors` | `{name, token, now, trusted, bot, expect, claims}`. `now`는 초 단위 정수, `trusted`는 믿을 키의 `name` 목록, `bot`이 있으면 `CheckBot`까지 실행, `claims`는 `ok`일 때 기대값 |

- `go test ./wltoken -run TestVectors -update`가 파일을 만듦. 난수 없이 서명해([RFC 6979](https://www.rfc-editor.org/rfc/rfc6979)) 다시 만들어도 바이트가 같음(시제품 확인). `-update`가 없으면 파일이 생성 결과와 같은지도 비교

있어야 하는 사례

- `ok`: 사람 요청 질의, 예약, 요청자 없는 끼어들기, 봇이 봇을 부름, 제안, 승인 뒤 실행, 모르는 claim, 만료 1초 전, `iat`가 30초 뒤, 유효 시간 정확히 24시간, 교체 중 옛 키, 같은 봇 확인, 사슬 9개, 대소문자만 다른 claim
- `expired`: `now == exp`, 만료 한 시간 뒤
- `audience`: 다른 대상
- `other_bot`: 다른 봇, 사슬의 중간에만 있는 봇
- `untrusted`
  - `alg`: `none`, 공개 키를 비밀값으로 쓴 HS256, P-256 키로 만든 ES384
  - 헤더: 다른 `typ`, `typ` 없음, `crit`, 모르는 `kid`, `kid` 없음
  - 서명: 다른 키의 서명, 교체 뒤 지운 키, 사슬을 바꿈, 요청자를 바꿈
- `invalid`
  - 비정규 표기: 서명·헤더·claim 끝 글자의 남는 비트, 서명 뒤와 가운데의 줄바꿈, 서명 뒤의 채움 문자
  - 중복 이름: 값이 다른 중복 claim, 값이 같은 중복 claim, 모르는 claim 안의 중복 이름
  - 조각이 둘, 4096바이트 초과, 다른 발급자, 대상이 둘, 문자열 `aud`, `nbf`가 1초 뒤, 24시간 초과, `exp`와 `iat`가 같음, `iat`가 31초 뒤, 소수 `exp`
  - 사슬: 끝이 다른 봇, 처음이 다른 사람, 사슬에만 사람이 있음, 중간에 사람이 있음, 10개, 쉼표가 듦
  - 요청자 없는 `human`, 요청자 있는 `schedule`, `query`에 `actions`, `propose`에 `actions` 없음, 모르는 `scope`, 0뿐인 `trace_id`
  - 필수 claim을 하나씩 뺀 토큰

P-256 키로 만든 ES384가 필요한 이유

- `none`과 HS256은 키 형식이 달라 `alg` 확인을 빼도 거부됨
- golang-jwt는 ES384를 검증할 때 키의 곡선을 보지 않음([코드](https://github.com/golang-jwt/jwt/blob/v5.4.0/ecdsa.go)). `alg` 확인을 빼면 이 벡터만 통과함(시제품 확인)

### `cases.json`의 `schema`에 더할 사례

- 통과: 예약 실행이 부른 봇
- 거부: 사람 요청에 `called_by`, 빈 `called_by`, 아홉 개, 쉼표가 든 값

### 안전장치별 테스트

| 안전장치 | 빼는 방법 | 실패해야 하는 테스트 |
|---|---|---|
| 만료 거부 | `ErrExpired` 처리 삭제, 시각 함수를 고정값으로 변경, `WithLeeway(time.Minute)` 추가 | `TestVectors`(`expired`) |
| 만료 거부 | 유효 시간 상한 비교 삭제 | `TestVectors`(24시간 초과) |
| 만료 거부 | 유효 시간이 0초보다 긴지의 비교 삭제 | `TestVectors`(`exp`와 `iat`가 같음) |
| 실행과 같이 끝나는 만료 | `StartedAt` 대신 `now`에서 계산, `deadline`·승인 만료 비교 삭제, `ErrRunOver` 삭제 | `TestMint_Expiry` |
| 대상(aud) 불일치 거부 | `WithAudience` 삭제 | `TestVectors`(다른 대상) |
| 대상(aud) 불일치 거부 | `NewVerifier`의 빈 대상 거부 삭제 | `TestKeys_Rejects` |
| alg 고정 | `WithValidMethods` 삭제 | `TestVectors`(P-256 키로 만든 ES384) |
| alg 고정 | 키의 곡선 비교 삭제 | `TestKeys_Rejects` |
| 다른 종류의 토큰 거부 | `typ`, `crit` 확인 삭제 | `TestVectors`(`typ`, `crit`) |
| 비정규 토큰 거부 | `WithStrictDecoding` 삭제 | `TestVectors`(남는 비트 셋) |
| 중복 claim 거부 | `readClaims`에서 중복 이름을 허용 | `TestVectors`(중복 claim) |
| claim 이름의 대소문자 구분 | `readClaims`에서 대소문자를 무시 | `TestVectors`(대소문자만 다른 claim) |
| 앞날의 `nbf` 거부 | `ErrTokenNotValidYet`을 무시 | `TestVectors`(`nbf`가 1초 뒤) |
| 사슬 길이 | 스키마의 `act_chain`에서 `maxItems` 삭제 | `TestVectors`(사슬이 10개) |
| 다른 봇 토큰 거부 | `CheckBot`의 비교 삭제 | `TestVectors`(다른 봇) |
| 다른 봇 토큰 거부 | `Mint`의 정의 대조 삭제 | `TestMint_OtherDefinition` |
| 바꾼 사슬 거부 | 서명 확인 없이 읽음 | `TestVectors`(사슬을 바꿈) |
| 사슬과 주체의 일치 | 끝, 처음, 중간 비교를 하나씩 삭제 | `TestVectors`(사슬) |
| 기록과 토큰의 같은 사슬 | `Mint`가 사슬을 직접 만듦 | `TestChain_TokenMatchesRecord` |
| 승인 전 빈 `approval_id` | 승인 없이도 값을 채움 | `TestMint_Approval` |
| 승인 전 빈 `approval_id` | 빈 `proposal_id` 거부 삭제 | `TestMint_Rejects` |
| 범위 하나 | 빈 목록 거부 삭제, 두 목록을 함께 채움 | `TestMint_Scope` |
| 검증할 수 없는 토큰의 발급 거부 | `Mint`의 형식 검사 삭제, 크기 비교 삭제 | `TestMint_Rejects` |
| 토큰 가림 | `Format` 삭제, `MarshalJSON`이 값을 돌려줌 | `TestToken_HiddenInOutput` |
| 값이 없는 오류 문구 | 라이브러리나 스키마의 문구를 `Reason`에 옮김 | `TestVerify_ErrorHidesToken`, `TestMint_Rejects` |
| 부른 봇의 사슬 | `CallFrom`의 중복 확인 삭제 | `TestCallFrom` |
| 부른 봇의 사슬 | `CallFrom`의 요청자 복사 삭제 | `TestCallFrom_WithoutRequester` |
| 부른 봇의 사슬 | `CallFrom`의 스키마 검사 삭제 | `TestCallFrom_ChainLimit` |
| 부른 봇의 사슬 | 스키마의 `called_by` 조건 삭제 | `TestSchema_Cases` |

- 시제품과 구현에서 하나씩 뺐고 매번 표의 테스트가 실패함
- 문자열 `aud`는 스키마의 `type`과 Go의 `[]string` 읽기가 겹쳐 막음. 하나만 빼면 벡터의 판정이 같고 둘을 함께 빼야 `TestVectors`(문자열 `aud`)가 실패함

### 테스트가 확인하는 것

| 테스트 | 확인하는 것 |
|---|---|
| `TestVectors` | 벡터 전부의 판정과 `claims`. 목록이 비었거나 모르는 `expect`가 있으면 실패 |
| `TestVerify_ErrorHidesToken` | JWT가 아닌 값과 형식이 틀린 claim의 오류 문구에 토큰의 글자와 claim 값이 없음 |
| `TestMint_Claims` | 발급한 토큰의 claim 전부. `jti`는 토큰마다 다름 |
| `TestMint_Expiry` | 시작 100초 뒤에 발급해도 `exp`가 같음, `deadline`과 승인 만료가 이르면 그 시각, 끝난 실행은 `ErrRunOver`, 미래의 시작 시각은 `*InvalidError` |
| `TestMint_Approval` | 승인 전에는 payload에 `approval_id` 키가 없음. 승인 뒤에는 값이 있고 `deadline`이 지나도 발급됨 |
| `TestMint_Scope` | `query`에는 온톨로지 질의만(bot-guard 경로 도구는 빠짐), `propose`에는 액션만. 해당 항목이 없거나 모르는 범위면 `ErrScope` |
| `TestMint_OtherDefinition` | 정의의 id나 버전이 작업과 다르면 `*InvalidError` |
| `TestMint_Rejects` | 쉼표가 든 요청자, 4096바이트를 넘는 목록, UTF-8이 아니거나 빈 `proposal_id`, 빈 `traceparent`. 오류 문구에 값이 없음 |
| `TestChain_TokenMatchesRecord` | 이슈의 완료 조건. 사람이 부른 봇이 다른 봇을 부른 실행의 `record.Run`에 `ActorChain`을 적어 `Validate`를 통과시키고, 그 값이 검증한 토큰의 `act_chain`과 같음 |
| `TestToken_HiddenInOutput` | `%v`, `%+v`, `%#v`, `%s`, `%q`, `%x`, `%d`와 JSON에 토큰이 나오지 않음. 구조체의 공개 필드에 담았을 때도 같음 |
| `TestKeys_Rejects` | 빈 파일, base64가 아닌 값, P-384와 Ed25519, 다른 PEM 블록, PEM 앞·사이·뒤의 글자, 깨진 블록, 빈 대상. 오류 문구에 입력이 없음 |
| `TestCallFrom` | 골든 파일 `bot-call`, 사슬과 `ActorChain`, 두 번 부르면 거부 |
| `TestCallFrom_WithoutRequester` | 부른 실행에 요청자가 없으면 비움, 예약 실행이 부른 봇 |
| `TestCallFrom_ChainLimit` | 사슬 9개는 통과하고 10개는 거부 |
| `TestValidate_PlacesWithoutValues` | `Places`에 자리와 키워드만 있음 |

## 검증 명령

```sh
go mod tidy
test -z "$(gofmt -l .)" && go vet ./... && golangci-lint run ./...
go test -race ./wltoken/... ./task/... ./schema/...
go test -race ./...
```

## 확인 못 하는 것

- 발급 활동이 Temporal 실행 기록에서 작업을 읽는 경로. SDK와 API에 필요한 함수(`activity.GetInfo`, `GetWorkflowHistory`)와 필드(`FirstExecutionRunId`)가 있는 것만 봄. #29에서 확인
- 장악된 워커가 꾸민 작업으로 워크플로를 시작하는 경우. bot-deploy#34의 Authorizer가 워커의 시작 요청을 거부해야 막힘. 그 전에는 발급 활동이 꾸민 작업을 구분하지 못함
- 장악된 워커가 자기 실행의 토큰을 다른 곳에서 쓰는 경우. 만료까지 유효함. `timeout`이 24시간인 정의는 토큰도 24시간
- 프록시를 실행마다 띄우는 비용. 측정값이 없음
- 온톨로지의 실제 검증 코드. ontology#25에서 벡터로 확인
- 긴 이름의 질의를 많이 쓰는 정의. 4096바이트를 넘으면 발급할 때 실패하고 `botdef lint`는 미리 알리지 않음

## 부록 A. `schema/wltoken.v1.json`

```json
{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "$id": "https://github.com/bot-loop/bot-runtime/schema/wltoken.v1.json",
  "title": "wltoken.v1",
  "description": "봇 워크로드 토큰의 claim. 선택 필드 추가만 하위 호환이다. 권한을 좁히는 필드를 더하거나 의미를 바꾸면 헤더 typ과 함께 wltoken.v2로 올린다.",
  "type": "object",
  "required": ["iss", "aud", "sub", "iat", "exp", "jti", "bot_version", "trace_id", "trigger", "act_chain", "owner", "data_scope", "scope"],
  "properties": {
    "iss": {"const": "bot-runtime"},
    "aud": {"type": "array", "minItems": 1, "maxItems": 1, "items": {"type": "string", "pattern": "^[a-z][a-z0-9-]{0,63}$"}},
    "sub": {"$ref": "#/$defs/bot"},
    "iat": {"$ref": "#/$defs/seconds"},
    "exp": {"$ref": "#/$defs/seconds"},
    "jti": {"type": "string", "pattern": "^[A-Za-z0-9_-]{16,64}$"},
    "bot_version": {"type": "string", "pattern": "^[0-9a-f]{16}$"},
    "trace_id": {"type": "string", "pattern": "^[0-9a-f]{32}$", "not": {"const": "00000000000000000000000000000000"}},
    "trigger": {"enum": ["human", "interject", "schedule", "bot"]},
    "on_behalf_of": {"$ref": "#/$defs/account"},
    "act_chain": {
      "type": "array",
      "minItems": 1,
      "maxItems": 9,
      "items": {"anyOf": [{"$ref": "#/$defs/bot"}, {"$ref": "#/$defs/account"}]}
    },
    "owner": {"type": "string", "pattern": "^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$"},
    "data_scope": {"enum": ["internal", "customer"]},
    "scope": {"enum": ["query", "propose"]},
    "queries": {"$ref": "#/$defs/names"},
    "actions": {"$ref": "#/$defs/names"},
    "approval_id": {"type": "string", "minLength": 1, "maxLength": 128, "pattern": "^[^\\x00-\\x1f\\x7f-\\x9f]+$"}
  },
  "allOf": [
    {
      "if": {"required": ["scope"], "properties": {"scope": {"const": "query"}}},
      "then": {"required": ["queries"], "properties": {"actions": false}},
      "else": {"required": ["actions"], "properties": {"queries": false}}
    },
    {
      "if": {"required": ["trigger"], "properties": {"trigger": {"const": "human"}}},
      "then": {"required": ["on_behalf_of"]}
    },
    {
      "if": {"required": ["trigger"], "properties": {"trigger": {"const": "schedule"}}},
      "then": {"properties": {"on_behalf_of": false}}
    }
  ],
  "$defs": {
    "bot": {"type": "string", "pattern": "^bot:[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$"},
    "account": {"type": "string", "pattern": "^(slack|github|jira):[!-+.-~-]{1,300}$"},
    "names": {"type": "array", "minItems": 1, "maxItems": 50, "uniqueItems": true, "items": {"type": "string", "pattern": "^[a-z][a-z0-9_-]{0,63}$"}},
    "seconds": {"type": "integer", "minimum": 1, "maximum": 253402300799}
  }
}
```

- `approval_id`의 정규식에 `\u`를 쓰지 않음. Go의 정규식이 받지 않아 스키마 컴파일이 실패함(시제품 확인)

## 부록 B. `schema/task.v1.json`에서 바꾸는 곳

`properties`

```json
"trigger": {"enum": ["human", "interject", "schedule", "bot"]},
"called_by": {"type": "array", "minItems": 1, "maxItems": 8, "items": {"$ref": "#/$defs/actor"}},
```

`allOf`의 첫 조건에서 `then`의 `trigger`는 `{"enum": ["schedule", "bot"]}`, `else`의 `trigger`는 `{"enum": ["human", "interject", "bot"]}`

`allOf`의 끝에 추가

```json
{
  "if": {"required": ["trigger"], "properties": {"trigger": {"const": "bot"}}},
  "then": {"required": ["called_by"]},
  "else": {"properties": {"called_by": false}}
}
```

`$defs`에 추가

```json
"actor": {"type": "string", "pattern": "^(bot:[a-z0-9][a-z0-9-]{1,38}[a-z0-9]|(slack|github|jira):[!-+.-~-]{1,300})$"}
```
