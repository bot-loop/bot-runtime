# 작업 메시지 task.v1과 출력 output.v1 계약

- 작업: `rt.task`(#15). 구현은 `rt.task.impl`
- 근거: ADR-0001(언어 중립 계약), ADR-0002(디스패처, 워커, 게시기), [event.v1과 inbox 계약](rt-inbox.md), [ADR-0003](https://github.com/bot-loop/ontology/tree/main/docs/decisions)(제안과 정책 승인)
- 확인 표시: 「시제품 확인」은 2026-12-23에 저장소 밖 사본에 이 계약대로 만들어 돌려 본 결과(Go 1.27.4, Temporal Go SDK 1.53.0, Node 24.21.0, macOS). 시제품은 저장소에 넣지 않음

## 목표

- 디스패처가 워커에 넘기는 실행 하나를 `schema/task.v1.json`으로, 워커가 게시기에 넘기는 결과 하나를 `schema/output.v1.json`으로 고정(draft 2020-12)
- 외부 글의 표시(`data`와 출처)를 이벤트 → 작업 → 출력까지 이어받고, 표시가 있는 실행의 쓰기 제안은 사람 승인을 확인
- 게시 대상은 작업이 정하고 출력은 바꿀 수 없음
- 다른 버전이 더한 필드를 읽고 다시 써도 그대로 남김
- 스키마, 골든 파일, 사례 목록만으로 다른 언어 워커가 같은 판정을 냄

## 범위 밖

| 항목 | 맡는 이슈 |
|---|---|
| inbox 읽기, 라우팅, Slack 앱 id를 용도 이름으로 바꾸기, `config.*` 풀기 | #16 |
| 워크플로 시작과 중복 거부 | #17 |
| 큰 본문을 객체 저장소에 쓰고 읽기 | #20 |
| 단계 수·금액 상한 | #23 |
| 모델 호출, 처리기, 에이전트 실행 | #25, #26, #27 |
| 링크·멘션·비밀값 검사, 실제 게시, 승인 문서 서명 확인 | #28 |
| 제안 형식과 제출 | #29 |
| 예약 실행 연결 | #31 |
| `on_behalf_of`를 사람 객체로 바꾸기 | ontology#25([워크로드 토큰 계약](rt-wltoken.md)) |
| 봇이 봇을 부르는 실행을 시작하는 경로 | 맡은 이슈가 없음 |
| 버튼 트리거 | #33 |

## 결정

### 표시는 `body_role`과 출처 두 필드

- `event.v1`의 `body_role`, `body_origin`을 작업의 `input`에 그대로 복사
- 출력은 `body_role`과 `body_origins`(배열). 실행 중에 도구로 읽은 글도 외부 글이라 출처가 여럿이 됨
- 출력의 `body_role`은 `body_origins`가 비어 있을 때만 `instruction`. 짝이 어긋난 문서는 스키마가 거부
- 출력의 표시는 실행 코드가 정함. 모델 응답에서 읽지 않음

| `body_origins` 값 | 더하는 쪽 |
|---|---|
| `slack_event`, `github_webhook`, `jira_webhook` | `NewOutput`이 작업의 `input`에서 복사 |
| `tool:<도구 이름>` | 도구 루프(#25)와 처리기(#26). 읽기 도구를 한 번이라도 부르면 추가. 내용이 외부 글인지 따지지 않음 |
| `agent_sandbox` | 에이전트 활동(#27). CLI가 읽은 것을 런타임이 볼 수 없어 항상 추가 |
| `external_worker` | 전용 task queue 워커(#40)와 Actions 봇(#41). 위 값으로 적을 수 없는 글을 읽으면 추가 |

### 표시가 있는 쓰기 제안은 사람 승인, `post_review_comment`만 예외

- 표시가 있는 실행의 제안은 승인 문서의 승인자가 모두 사람이어야 실행
- 이슈의 「정할 것」: `post_review_comment`는 예외로 둠
  - 리뷰 실행은 언제나 PR의 외부 글을 읽음. 예외가 없으면 정책 승인을 쓸 수 있는 실행이 하나도 남지 않아 ADR-0003의 결정과 어긋남
  - 피해 범위가 좁음. 실행을 부른 PR 하나에만 쓰고(`pr_of_run`), `dismiss_review_comment`로 되돌리며, 실행기는 댓글 쓰기 권한만 가진 게시기
  - 조건: 승인자가 정확히 `policy:post_review_comment@<액션 유형 버전>` 하나. 버전이 다르거나 다른 승인자가 섞이면 거부
  - 남는 위험: 주입된 글이 리뷰 댓글의 내용을 바꿀 수 있음. 링크·비밀값 검사는 #28
- 예외 목록은 상수 하나. 설정으로 늘리지 않음

실행 경로별로 확인하는 곳

| `executor` | 정책 승인을 거부하는 곳 |
|---|---|
| `guard` | bot-guard의 허용 목록이 `policy:` 승인자를 표시와 관계없이 거부([코드](https://github.com/bot-loop/bot-guard/blob/main/src/exec/allow.rs)의 `policy_approval`) |
| `publisher` | 게시기(#28)가 승인 문서의 서명을 확인한 뒤 `task.CheckApprovers` 호출 |

- 지금은 bot-approval이 정책 승인을 `post_review_comment`에만 발급해 결과가 같음. bot-approval이 정책 승인 대상을 늘려도 표시가 있는 실행에는 적용되지 않는 것이 이 검사의 역할

### 게시 대상은 작업의 `reply_to`

- `FromEvent`가 서명이 확인된 이벤트 본문에서 계산. 부르는 쪽이 넘기는 인자가 없음
- 출력의 `target`은 `reply_to`의 사본. `NewOutput`이 채우고 `Result`에는 대상 필드가 없음
- 게시기는 `CheckOutput`으로 비교하고, 다르면 게시하지 않음. 통과한 뒤에도 게시에는 `reply_to`를 씀
- 모르는 필드까지 비교. 나중에 대상에 필드가 늘어도 옛 게시기가 바뀐 값을 통과시키지 않음

| 실행을 부른 것 | `reply_to` |
|---|---|
| Slack | `event.channel`과 `event.thread_ts`. `thread_ts`가 없으면 `event.ts`([Slack 문서](https://docs.slack.dev/messaging/retrieving-messages)) |
| GitHub, 본문에 `issue.number`나 `pull_request.number`가 있음 | `repository.full_name`과 그 번호. PR도 이슈 번호로 댓글을 받음([GitHub 문서](https://docs.github.com/en/rest/issues/comments)) |
| GitHub의 다른 이벤트(`push` 등), Jira | 없음. 게시기가 다루는 자리가 아님(#28은 Slack과 GitHub) |
| 예약 | 정의의 `post_to`. 없으면 없음. `thread_ts`가 없어 방에 새 글로 게시 |
| 정의가 `output.publish: none` | 없음 |

### 요청자는 출처의 계정으로 적음

- `on_behalf_of`는 `slack:<팀>/<사용자>`, `github:<login>`, `jira:<사이트>/<accountId>`. 디스패처는 온톨로지의 사람 객체를 모르므로 이벤트에 있는 값을 그대로 넘김
- `trigger`가 `human`이면 필수. 요청자를 모르는 실행이 봇 자신의 권한으로 도는 경로를 막음
- `interject`에서 이벤트에 사용자가 없으면 비움. #32는 이 경우에도 요청자 없이 권한을 넓히지 않음

### 필드 보존은 모든 객체에서

- 스키마는 `additionalProperties`를 막지 않음. Go 타입은 객체마다 `Unknown` 필드로 받아 다시 씀
- 구현은 표준 라이브러리 `encoding/json/v2`의 `embed` 옵션([문서](https://pkg.go.dev/encoding/json/v2)). Go 1.27에서 별도 설정 없이 빌드됨(시제품 확인)
- 읽기는 v2 기본 규칙. 중복 키와 잘못된 UTF-8을 거부하고 키의 대소문자를 구분함. v1은 `TARGET`을 `target`으로 읽어 언어마다 게시 대상이 달라짐
- 이벤트 본문(`input.body`) 안의 값도 그대로 둠
- 정수 필드는 소수점과 지수 없이 씀. `60000.0`은 스키마를 통과하지만 Go가 `int64`로 읽지 못해 `*InvalidError`

### 본문은 128KiB까지 작업에 넣음

- 워커는 inbox 읽기 권한이 없으므로 본문을 작업에 담음
- `MaxBodyBytes = 128 << 10`. #20의 claim-check 기준과 같은 값. Temporal은 512KB에서 경고하고 2MB에서 거부([문서](https://docs.temporal.io/self-hosted-guide/defaults))
- 넘으면 `body` 대신 `body_ref`(`uri`, `sha256`, `size`). 필수 조건은 나중에 느슨하게 바꿔도 옛 워커가 거부하므로 형식을 지금 고정. 객체의 형식과 확인은 [claim-check 계약](rt-claim.md), 본문에 연결하는 일은 #20
- `sha256`과 `size`는 암호화하기 전 본문 바이트의 값
- `body_ref`를 읽지 못하는 워커는 실행을 실패로 끝냄. 빈 본문으로 처리하지 않음
- #20 전까지 128KiB를 넘는 이벤트는 `ErrBodyTooLarge`로 작업이 되지 않음

## task.v1

원본은 `schema/task.v1.json`(부록 A)

| 필드 | 필수 | 뜻 |
|---|---|---|
| `task_id` | 항상 | `<bot_id>:<source>:<dedupe_key>`. 읽는 쪽은 나누지 않고 통째로 씀 |
| `bot_id`, `bot_version` | 항상 | 정의의 `id`와 `botdef.Version`. 기록 `bot.id`, `bot.version`과 같은 값 |
| `event_ref` | 항상 | 실행을 부른 이벤트. 아래 표 |
| `trigger` | 항상 | `human`, `interject`, `schedule`, `bot`. 기록 `bot.trigger`와 같은 값 |
| `on_behalf_of` | `human` | 요청자. 예약 실행에는 있으면 거부 |
| `called_by` | `bot` | 부른 실행의 사슬(`ActChain`). 1~8개이고 쉼표가 든 계정은 거부. `trigger`가 `bot`이 아니면 있어도 거부 |
| `data_scope` | 항상 | 정의의 `internal`, `customer` |
| `deadline` | 항상 | 대기 시간까지 포함해 실행이 끝나야 하는 시각. UTC. 지났으면 워커가 모델을 부르지 않고 끝냄 |
| `budget.max_tokens` | 항상 | 정의의 `max_tokens_per_run`. 0이면 모델을 쓸 수 없음 |
| `budget.timeout_seconds` | 항상 | 정의의 `timeout`을 초로 바꾼 값. 워커가 시작한 때부터 셈 |
| `traceparent` | 항상 | 디스패처 span의 [W3C traceparent](https://www.w3.org/TR/trace-context/#traceparent-header) 버전 00 |
| `input` | 이벤트 | `body_role`, `body_origin`과, `body`나 `body_ref` 중 정확히 하나 |
| `reply_to` | 선택 | 게시 대상. 없으면 게시하지 않음 |

`event_ref`

| 필드 | 이벤트 | 예약 |
|---|---|---|
| `source` | `slack`, `github`, `jira` | `schedule` |
| `type`, `dedupe_key`, `received_at` | `event.v1`과 같음 | 예약 이름, `<이름>:<예약 시각>`, 예약 시각(초 단위 UTC) |
| `tenant`, `inbox_id` | 필수. `event.v1`의 `tenant`와 `inbox.id` | 없음 |

`trigger`를 정하는 규칙

| 이벤트 | 값 |
|---|---|
| Slack `app_mention`, `message.im` | `human` |
| 그 밖의 Slack `message.*`, GitHub, Jira | `interject`. 봇을 부르지 않은 이벤트에 봇이 반응함 |
| 예약 | `schedule` |
| 다른 봇이 부름 | `bot`. `CallFrom`이 정함. 예약 실행이 부른 봇도 `event_ref.source`는 `schedule` |

## output.v1

원본은 `schema/output.v1.json`(부록 B)

| 필드 | 필수 | 뜻 |
|---|---|---|
| `task_id`, `bot_id`, `bot_version` | 항상 | 작업의 값 그대로 |
| `target` | 작업에 `reply_to`가 있으면 | `reply_to`의 사본. 작업에 없으면 출력에도 없음 |
| `body` | 항상 | 게시할 글. 40,000자까지(`bot.v1`의 `max_chars` 최댓값). 빈 문자열이면 게시하지 않음 |
| `body_role`, `body_origins` | 항상 | 위 「표시는 `body_role`과 출처 두 필드」 |
| `evidence_refs` | 항상 | 근거 객체 id 목록(`<유형>:<출처 키>`). 없으면 `[]`, 100개까지 |

- `target`이 작업과 같은지는 스키마로 볼 수 없어 `CheckOutput`이 봄
- 정의마다 다른 `max_chars`와 `link_hosts`는 게시기가 정의에서 읽어 검사(#28)
- 쓰기 제안은 출력에 넣지 않음. 제안의 표시는 같은 실행의 `body_origins`로 판단
- 예산 초과와 시간 초과는 출력을 만들지 않고 활동 오류로 끝냄

## 호환 규칙

- 선택 필드 추가, enum 값 추가, 한계 완화는 v1 안에서 함. enum 값 추가와 한계 완화는 옛 스키마가 거부하므로 읽는 쪽을 모두 배포한 뒤에 씀
- 필드 삭제, 의미 변경, 필수 필드 추가는 `task.v2`, `output.v2`
- 페이로드에 버전 필드는 없음. 워크플로 타입 이름을 `task.v1`로 두고(#17) v2는 새 이름으로 함께 띄움
- `$defs/target`은 두 스키마에 같은 내용으로 둠. 스키마 파일 하나만 받아도 검사할 수 있게 하기 위함

## Go 인터페이스

### 패키지 `schema`

`event`에 있는 컴파일과 위반 사유 정리를 옮겨 두 패키지가 같이 씀

```go
//go:embed task.v1.json
var TaskV1 string

//go:embed output.v1.json
var OutputV1 string

// ViolationError는 문서가 스키마에 맞지 않을 때의 오류다.
type ViolationError struct{ Reason string }

// Compile은 내장 스키마 하나를 컴파일한다.
func Compile(text string) (*jsonschema.Schema, error)

// Validate는 JSON 문서를 검사한다. 위반이면 *ViolationError다.
func Validate(s *jsonschema.Schema, data []byte) error
```

- `event`의 공개 인터페이스와 오류 종류는 그대로. `botdef`의 사본은 #55가 정리

### 패키지 `task`

```go
const MaxBodyBytes = 128 << 10

const (
	TriggerHuman     = "human"
	TriggerInterject = "interject"
	TriggerSchedule  = "schedule"
	TriggerBot       = "bot"
)

// 타입의 json 태그는 스키마 필드 이름이다. 선택 필드는 omitempty(정수와 Input.Body는 omitzero)다.
// Input.Body에 omitempty를 쓰면 빈 객체 본문이 사라진다.
// 아래 일곱 타입은 모두 마지막에 Unknown jsontext.Value `json:",embed"`를 둔다.
type Task struct {
	TaskID, BotID, BotVersion string
	EventRef                  EventRef
	Trigger, OnBehalfOf       string
	CalledBy                  []string
	DataScope                 string
	Deadline                  time.Time
	Budget                    Budget
	TraceParent               string
	Input                     *Input
	ReplyTo                   *Target
}
type EventRef struct {
	Source, Tenant, Type, DedupeKey string
	ReceivedAt                      time.Time
	InboxID                         int64
}
type Budget struct{ MaxTokens, TimeoutSeconds int64 }
type Input struct {
	BodyRole, BodyOrigin string
	Body                 jsontext.Value
	BodyRef              *BodyRef
}
type BodyRef struct {
	URI, SHA256 string
	Size        int64
}
type Target struct {
	Kind, App, Channel, ThreadTS, Repository string
	Number                                   int64
}
type Output struct {
	TaskID, BotID, BotVersion string
	Target                    *Target
	Body, BodyRole            string
	BodyOrigins, EvidenceRefs []string
}

// Run은 디스패처가 실행마다 정하는 값이다.
type Run struct {
	Bot         *botdef.Definition
	Version     string // botdef.Version
	Deadline    time.Time
	TraceParent string // 디스패처 span
}

// FromEvent는 inbox 이벤트로 작업을 만든다. slackApp은 e.App을 정의의 용도 이름으로 바꾼 값이고 Slack이 아니면 비운다.
func FromEvent(r Run, e event.Event, inboxID int64, slackApp string) (Task, error)

// FromSchedule은 예약 실행의 작업을 만든다. postTo.Channel은 config 이름을 푼 방 id이고, 게시하지 않으면 postTo가 nil이다.
func FromSchedule(r Run, name string, at time.Time, postTo *botdef.PostTo) (Task, error)

// CallFrom은 다른 봇의 실행 parent가 부른 작업으로 바꾼다. 사슬 규칙은 rt-wltoken.md에 있다.
func (t Task) CallFrom(parent Task) (Task, error)

// ActChain은 요청한 사람부터 이 봇까지의 사슬이다.
func (t Task) ActChain() []string

// ActorChain은 bot-record의 bot.actor_chain 값이다. ActChain을 쉼표로 잇는다.
func (t Task) ActorChain() string

const (
	OriginAgentSandbox   = "agent_sandbox"
	OriginExternalWorker = "external_worker"
)

// ToolOrigin은 읽기 도구 결과의 출처다. name은 정의의 tools에 있는 이름이다.
func ToolOrigin(name string) string

// Result는 실행 코드가 정하는 값이다. 게시 대상과 표시는 NewOutput이 정하므로 필드가 없다.
type Result struct {
	Body         string // 비면 게시하지 않는다
	EvidenceRefs []string
	ReadOrigins  []string // 실행 중에 더 읽은 글의 출처
}

// NewOutput은 작업의 게시 대상을 옮기고 작업과 실행이 읽은 글의 표시를 이어받는다.
func (t Task) NewOutput(r Result) (Output, error)

// CheckOutput은 게시 전에 출력이 이 작업의 것인지 본다.
func CheckOutput(t Task, o Output) error

// CheckApprovers는 쓰기 제안을 실행하기 직전에 부른다. origins는 제안한 실행의 Output.BodyOrigins다.
// approvers는 서명을 확인한 승인 문서 v2의 값이다.
func CheckApprovers(origins []string, action, actionTypeVersion string, approvers []string) error

func (t *Task) UnmarshalJSON(data []byte) error   // 검사하고 읽음
func (o *Output) UnmarshalJSON(data []byte) error // 검사하고 읽음
func (t Task) MarshalJSON() ([]byte, error)       // 검사하지 않음
func (o Output) MarshalJSON() ([]byte, error)     // 검사하지 않음
```

- `FromEvent`의 순서: 본문 크기 → 본문에서 요청자와 자리 읽기 → 필드 채우기 → `deadline`이 `received_at`보다 늦은지 → 스키마 검사
  - 본문은 `Source`마다 필요한 필드만 v2로 읽음. Slack에 `event.ts`도 `event.thread_ts`도 없으면 거부. 방에 새 글로 게시되는 것을 막음
  - 시각은 UTC 마이크로초로 자름
  - 요청자를 읽는 필드는 Slack `event.user`, GitHub `sender.login`, Jira `user.accountId`. 골든 `github-comment`는 본문에 `sender`가 없어 `on_behalf_of`도 없음
- `NewOutput`은 `body_origins`를 정렬하고 중복을 없앤 뒤 스키마로 검사
- `CheckOutput`의 비교 순서: `task_id`, `bot_id`, `bot_version`, `target`, `body_origins`. `target`은 JSON으로 쓰고 `jsontext.Value.Canonicalize`를 거친 바이트로 비교. 정수는 `CanonicalizeRawInts(false)`로 적힌 그대로 둠. 기본값은 2^53을 넘는 서로 다른 정수를 같은 값으로 만듦. `body_origins`는 작업의 출처를 포함하면 통과
- `CheckApprovers`

| 승인자 | `origins` 비어 있음 | `origins` 있음 |
|---|---|---|
| 없음 | `ErrNotApproved` | `ErrNotApproved` |
| `policy:`로 시작하는 값이 없음 | 통과 | 통과 |
| `policy:` 값이 있음 | 통과(발급 조건은 bot-approval이 봄) | `post_review_comment`이고 승인자가 `policy:post_review_comment@<버전>` 하나일 때만 통과. 아니면 `ErrHumanApproval` |

- `task.v1` 없이 도는 Actions 봇의 제안에는 `origins`로 `external_worker`를 넘김. 빈 값을 넘기면 표시가 없는 실행이 됨(#41)
- 읽을 때 검사하므로 Temporal의 기본 변환기로 받은 `Task`와 `Output`은 언제나 검사를 통과한 값
  - 이 변환기는 읽기 오류를 문구로만 감싸서 활동 쪽에서 `*InvalidError`를 `errors.As`로 꺼낼 수 없음
- 쓸 때 검사하지 않는 이유: Go SDK 1.53.0은 활동이 오류를 돌려줘도 함께 돌려준 빈 `Output{}`을 인코딩하고, 인코딩이 실패하면 활동의 오류 대신 그 오류를 돌려줌([코드](https://github.com/temporalio/sdk-go/blob/v1.53.0/internal/internal_worker.go)의 `activityExecutor`)
- 만든 뒤 필드를 직접 고친 값은 받는 쪽이 거부

## 오류 종류와 실패 때 동작

| 상황 | 돌려주는 값 | 부르는 쪽 동작 |
|---|---|---|
| 본문이 128KiB 초과 | `ErrBodyTooLarge` | #20 전: 실행을 시작하지 않고 이벤트 id와 크기를 기록한 뒤 커서를 넘김. #20 뒤: `body_ref`로 만듦 |
| 이벤트에서 요청자·자리를 읽지 못함, 값이 스키마 위반, `deadline`이 `received_at`보다 늦지 않음 | `*InvalidError`, 빈 `Task` | 같은 이벤트는 다시 해도 실패. 실행을 시작하지 않고 기록한 뒤 커서를 넘김(#16) |
| 받은 작업이 스키마 위반, 중복 키, 잘못된 UTF-8 | `*InvalidError` | 인자 해석 실패. 모델을 부르지 않음 |
| 결과가 스키마 위반(40,000자 초과, 모르는 출처, 근거 id 형식) | `*InvalidError`, 빈 `Output` | 실행 실패로 끝냄. 본문을 잘라 보내지 않음 |
| 출력이 다른 작업의 것이거나 대상·표시가 다름 | `*MismatchError`(`Field`에 어긋난 필드) | 게시하지 않음. 재시도하지 않고 기록 |
| 승인자가 없음 | `ErrNotApproved` | 실행하지 않음 |
| 표시가 있는데 정책 승인만 있음 | `ErrHumanApproval` | 실행하지 않음 |
| 내장 스키마 컴파일 실패 | `*InvalidError`가 아닌 오류 | 바이너리 결함. 작업과 출력을 만들지 않음 |

- `InvalidError`는 `Schema`(`task.v1`, `output.v1`)와 `Reason`을 가짐
- 이 패키지는 재시도하거나 기록하지 않음
- `Reason`에는 위반한 값의 일부가 들어갈 수 있음. `customer` 실행에서는 `Schema`만 기록

## 다른 언어 구현

- 받을 것: `schema/task.v1.json`, `schema/output.v1.json`, `task/testdata/` 전체. 커밋 SHA를 고정해 받고 자기 CI에서 사례를 실행
- `task/testdata/cases.json`은 원본 파일에 [RFC 6902](https://www.rfc-editor.org/rfc/rfc6902) 연산을 적용한 결과의 판정 목록. 연산은 객체 필드의 `add`와 `remove`만 씀

| 키 | 형식 | 판정 |
|---|---|---|
| `required` | `{"<파일>": ["<JSON Pointer>", ...]}` | 그 필드 하나를 뺀 문서를 스키마가 거부 |
| `schema` | `{name, base, patch, valid}` | 고친 문서의 스키마 검사 결과가 `valid` |
| `match` | `{name, task, output, patch, mismatch}` | `patch`는 출력에 적용. 처음 어긋난 필드 이름. 빈 문자열이면 통과 |
| `approval` | `{name, origins, action, action_type_version, approvers, result}` | `ok`, `not_approved`, `human_approval` |

- 파일 이름이 `.task.json`으로 끝나면 `task.v1`, `.output.json`이면 `output.v1`로 검사
- 전용 워커가 지킬 것
  - `target`은 `reply_to`를 그대로 복사. 모르는 필드 포함
  - `body_origins`에 `input.body_origin`과 실행 중에 읽은 글의 출처를 넣음
  - 다시 쓸 때 모르는 필드를 지우지 않음. JavaScript는 2^53을 넘는 정수를 정확히 되돌리지 못하므로 새 필드에 그런 정수를 쓰지 않음
- `ci.yml`의 `check`가 `approval`을 뺀 사례를 Ajv 8.20.0으로 판정해 기대값과 비교([`tools/ajvcases/`](../../../tools/ajvcases/)). 스키마나 사례를 바꾼 PR에서 Go와 Ajv의 판정이 갈리면 실패

## 다른 작업과의 경계

| 작업 | 이 계약에서 가져갈 것 |
|---|---|
| #16 | `FromEvent` 호출. 용도 이름과 `deadline`을 넘김. `deadline`의 대기 허용 시간은 #16과 #22가 정함 |
| #17 | 이벤트 실행의 워크플로 ID는 `task_id` 그대로. 최대 400자이고 Temporal의 기본 상한은 1,000자([문서](https://docs.temporal.io/self-hosted-guide/defaults)) |
| #20 | `FromEvent`에 `body_ref`를 받는 경로 추가. 읽을 때 `sha256`과 `size` 확인 |
| #23 | 단계 수와 금액 상한은 작업이 아니라 봇 정의의 `budget`에 선택 필드로 둠. [`budget.Daily`](rt-budget.md)가 호출마다 정의에서 읽어 확인하므로 작업의 값을 읽는 곳이 없음 |
| #25, #26, #27 | `NewOutput`으로만 출력을 만들고 읽은 글을 `ReadOrigins`에 넣음 |
| #28 | 작업과 출력을 함께 받아 `CheckOutput` 뒤 `ReplyTo`로 게시. 정책 승인 문서는 `CheckApprovers` |
| #29 | 제안에 `body_origins`를 함께 두고 실행 단계까지 넘김 |
| #30 | `bot.actor_chain`은 `ActorChain`, `bot.trigger`는 `trigger`, `bot.event_id`는 `event_ref.dedupe_key`, `bot.on_behalf_of`는 `on_behalf_of` |
| #31 | Schedule의 인자는 고정이라 작업을 미리 만들 수 없음. 워크플로의 첫 활동이 예약 시각으로 `FromSchedule`을 부름. Temporal이 워크플로 ID 뒤에 시각을 붙이므로([문서](https://docs.temporal.io/schedule)) `task_id`와 워크플로 ID가 다름 |
| #33 | `trigger`에 `button` 추가 여부와 버튼 이벤트의 요청자·자리 |
| #40 | 위 「다른 언어 구현」. 활동의 인자와 결과는 [전용 워커 계약](rt-uiqa.md) |
| #46 | 권한 회수 때 `post_review_comment` 예외를 끄는 일 |

## 파일별 변경 목록

| 파일 | 변경 |
|---|---|
| `schema/task.v1.json` | 새로 만듦. 부록 A |
| `schema/output.v1.json` | 새로 만듦. 부록 B |
| `schema/embed.go` | `TaskV1`, `OutputV1` 추가 |
| `schema/validate.go` | 새로 만듦. `event/event.go`의 `compile`, `reasons`와 검사 부분을 옮김 |
| `schema/validate_test.go` | 새로 만듦. `event/event_test.go`의 `TestCompile_BrokenSchema`를 옮김. 단언은 `*ViolationError`가 아닌 오류 |
| `event/event.go` | `schema.Compile`, `schema.Validate` 사용. 공개 인터페이스는 그대로 |
| `event/event_test.go` | 옮긴 테스트와 쓰지 않게 된 import 삭제. 다른 테스트는 그대로 |
| `task/task.go` | 새로 만듦. 타입, `FromEvent`, `FromSchedule`, 읽기·쓰기 |
| `task/output.go` | 새로 만듦. `Output`, `NewOutput`, `CheckOutput`, `CheckApprovers` |
| `task/task_test.go`, `task/build_test.go` | 새로 만듦. 아래 「테스트」. 빌드 태그 없음 |
| `task/testdata/*.task.json`, `*.output.json`, `cases.json` | 새로 만듦. 아래 「골든 파일」 |
| `.github/CODEOWNERS` | `/task/` 줄. 소유자는 `/schema/`와 같음 |
| `README.md` | 폴더 표의 `schema/` 상태와 `task/` 행, 「경계 프로토콜」의 이 문서 링크, 「확인한 것과 못 한 것」 |
| `docs/design/tasks/rt-inbox.md` | `TestCompile_BrokenSchema`의 위치 |
| `docs/design/tasks/rt-task.md` | 구현하며 달라진 것 |
| `go.mod`, `go.sum` | `go mod tidy` 결과. 새 직접 의존성은 없음 |

- 기대값이 달라지는 기존 테스트는 없음. `TestCompile_BrokenSchema`는 자리만 옮김
- CI 워크플로는 고치지 않음. `ci.yml`의 `go test -race ./...`와 `integration.yml`이 새 패키지를 실행함
- README의 「권한 경계」 표는 고치지 않음
- `botdef/`, `inbox/`, `bots/`, `registry/`는 고치지 않음

## 테스트

### 골든 파일

`event/testdata/`의 이벤트로 만든 작업과 출력. 정의 버전 `0123456789abcdef`, `traceparent`는 `00-0af7651916cd43dd8448eb211c80319c-00f067aa0ba902b7-01`

| 이름 | 내용 |
|---|---|
| `slack-mention` | `human`, 스레드에 게시, 근거 하나 |
| `github-comment` | 본문에 지시문과 최상위 `body_role: instruction`이 있음. 작업은 `data`, 출력의 출처는 `github_webhook`과 `tool:read_issue` |
| `jira-created` | 게시 대상 없음, 빈 `body` |
| `weekly-report` | 예약. `input` 없음, 출력은 `instruction` |
| `unknown-fields` | 모든 객체에 모르는 필드. `body_ref`와 2^63을 넘는 정수 포함 |
| `body-ref.task.json` | `body_ref`를 쓴 작업. 출력 파일은 없음 |
| `bot-call.task.json` | `doc-answer`가 부른 `doc-search`의 작업. `trigger`는 `bot`. 출력 파일은 없음 |

### `cases.json`에 있어야 하는 사례

- `required`: 부록의 필수 필드 전부(중첩 객체와 조건부 필수 포함)를 골든 파일마다
- `schema`
  - 통과: 모르는 필드가 있는 작업과 출력, `reply_to`가 없는 작업, 빈칸이 있는 근거 id, 예약 실행이 부른 봇
  - 거부(작업): 외부 글의 `body_role`이 `instruction`, 모르는 `body_origin`, `body`와 `body_ref`가 함께 있음, 예약 실행에 `input`, 예약 실행의 `human`, 이벤트 실행의 `schedule`, 사람 요청에 `called_by`, 비었거나 아홉 개이거나 쉼표가 든 `called_by`, 0뿐인 trace id, UTC가 아닌 `deadline`, `timeout_seconds` 0, 음수 `max_tokens`, `config.` 이름이 남은 방, 모르는 `kind`
  - 거부(출력): 출처가 있는데 `instruction`, 출처가 없는데 `data`(두 방향), 모르는 출처, 유형이 없거나 줄바꿈이 있는 근거 id
- `match`
  - 통과: 골든 다섯 쌍
  - `target`: 다른 방, 다른 스레드, 스레드 삭제, 다른 앱, 다른 저장소, 다른 PR, Slack에서 GitHub으로, 대상 삭제, 대상이 없는 작업에 추가, 모르는 필드의 값 변경
  - 그 밖: 다른 `task_id`, `bot_id`, `bot_version`, 표시를 모두 지움, 작업의 표시를 도구 표시로 바꿈
- `approval`: 표시가 있을 때 승인 없음, 사람 승인, 정책 승인, 도구 결과만 읽은 실행의 정책 승인, 리뷰 댓글의 정책 승인·승인 없음·다른 버전, 다른 액션에 리뷰 댓글 정책 승인, 사람과 정책 승인을 섞음(사람이 먼저, 정책이 먼저), 정책 승인 뒤에 다른 정책 승인. 표시가 없을 때 승인 없음과 정책 승인. 버전은 승인 문서 v2의 형식(16진 16자)

### 안전장치별 테스트

| 안전장치 | 빼는 방법 | 실패해야 하는 테스트 |
|---|---|---|
| 모르는 필드 보존 | 일곱 타입 중 하나의 `Unknown` 삭제 | `TestUnknownFields_RoundTrip` |
| 게시 대상을 출력에서 바꿀 수 없음 | `CheckOutput`의 대상 비교 삭제, 모르는 필드를 뺀 비교 | `TestCheckOutput_Cases` |
| 게시 대상을 출력에서 바꿀 수 없음 | `NewOutput`이 대상을 옮기지 않음 | `TestGolden` |
| 키 하나로만 읽는 게시 대상 | 읽기를 `encoding/json` v1로 변경 | `TestUnmarshal_RejectsAmbiguousKeys` |
| 작업의 표시 | `FromEvent`가 `body_role`을 `instruction`으로 채움 | `TestGolden` |
| 작업의 표시 | 스키마의 `data` 조건 삭제 | `TestSchema_Cases`, `TestFromEvent_Rejects` |
| 출력이 이어받는 표시 | `NewOutput`이 작업의 출처를 버림 | `TestGolden`, `TestExternalMark_RoundTrip` |
| 출력이 이어받는 표시 | `NewOutput`이 `ReadOrigins`를 버림 | `TestGolden`, `TestNewOutput` |
| 출력이 이어받는 표시 | `CheckOutput`의 출처 비교 삭제 | `TestCheckOutput_Cases` |
| 출력이 이어받는 표시 | 출력 스키마의 `body_role`과 `body_origins` 짝 조건 삭제 | `TestSchema_Cases` |
| 표시가 있는 제안의 사람 승인 | `ErrHumanApproval` 대신 nil | `TestCheckApprovers_Cases`, `TestExternalMark_RoundTrip` |
| 승인 없는 실행 거부 | 승인자 수 확인 삭제 | `TestCheckApprovers_Cases`, `TestExternalMark_RoundTrip` |
| 예외의 범위 | 승인자의 버전 비교 삭제, 승인자 수 비교 삭제 | `TestCheckApprovers_Cases` |
| 요청자 필수 | 스키마의 `human` 조건 삭제 | `TestSchema_RequiredFields`, `TestFromEvent_Rejects` |
| 본문 상한 | 크기 비교 삭제, `>`를 `>=`로 변경 | `TestFromEvent_BodyLimit` |
| `deadline` 확인 | 비교 삭제 | `TestFromEvent_Rejects` |
| 읽을 때 검사 | `UnmarshalJSON`의 스키마 검사 삭제 | `TestSchema_RequiredFields`, `TestSchema_Cases` |
| 활동 오류 보존 | `MarshalJSON`에 스키마 검사 추가 | `TestZeroValue_Encodes` |
| 두 스키마의 같은 `target` | 한쪽만 변경 | `TestSchema_TargetDefinitionMatches` |

- 시제품과 구현에서 하나씩 뺐고 매번 표의 테스트가 실패함. `Unknown`은 일곱 타입을 하나씩 뺌

### 테스트가 확인하는 것

| 테스트 | 확인하는 것 |
|---|---|
| `TestGolden` | 골든 네 쌍이 `FromEvent`·`FromSchedule`·`NewOutput`의 결과와 같은 문서 |
| `TestExternalMark_RoundTrip` | 이슈의 완료 조건 둘. `github-comment` 이벤트의 표시가 Temporal 변환기를 거친 작업과 출력에 남고, 그 출처로 `create_issue`를 승인 없이 실행하면 `ErrNotApproved`, 정책 승인으로 실행하면 `ErrHumanApproval` |
| `TestCheckOutput_LargeUnknownInteger` | 대상의 모르는 필드에서 2^53을 넘는 두 정수가 1만 달라도 거부 |
| `TestUnknownFields_RoundTrip` | `unknown-fields`를 포함한 골든 파일 전부를 Temporal 기본 변환기로 읽고 다시 써도 같은 문서. 숫자는 문자 그대로 비교 |
| `TestSchema_RequiredFields`, `TestSchema_Cases`, `TestCheckOutput_Cases`, `TestCheckApprovers_Cases` | `cases.json`의 네 목록. 목록이 비면 실패. `required`는 원본 파일이 먼저 통과하는지와, 목록에 없는 필드는 빼도 통과하는지도 확인 |
| `TestFromEvent_OriginValues` | 멘션, 스레드 답글, 개인 메시지, 사용자가 없는 메시지, PR, `push`, Jira의 `trigger`·`on_behalf_of`·`reply_to`. `publish: none`이면 `reply_to` 없음 |
| `TestFromEvent_Rejects` | 요청자 없는 멘션, `ts`나 방이 없는 메시지, 객체가 아닌 `event`, 이르거나 0인 `deadline`, 빈 `traceparent`와 정의 버전, `instruction` 이벤트가 `*InvalidError`와 빈 `Task` |
| `TestFromSchedule_WithoutTarget` | `post_to`가 없거나 `publish: none`이면 `reply_to` 없음. `config.` 이름이 남은 방은 거부 |
| `TestFromEvent_BodyLimit` | 정확히 128KiB는 통과, 1바이트 초과는 `ErrBodyTooLarge` |
| `TestNewOutput` | 출처의 정렬과 중복 제거, 40,000자 통과와 40,001자 거부, 모르는 출처·근거 id 형식·잘못된 UTF-8 거부, 예약 실행이 글을 읽으면 `data` |
| `TestUnmarshal_RejectsAmbiguousKeys` | `target`이 두 번 있으면 거부, `TARGET`은 모르는 필드로 남고 `target`은 그대로 |
| `TestZeroValue_Encodes` | 빈 `Task{}`와 `Output{}`의 인코딩이 성공 |
| `TestSchema_TargetDefinitionMatches` | 두 스키마의 `$defs/target`이 같음 |

## 검증 명령

```sh
go mod tidy
test -z "$(gofmt -l .)" && go vet ./... && golangci-lint run ./...
go test -race ./task/... ./schema/... ./event/...
go test -race ./...
```

## 확인 못 하는 것

- 워커가 작업 자체를 꾸며 게시기에 넘기는 경우. 이 계약은 출력이 대상을 바꾸는 것을 막고, 워커 프로세스가 장악된 경우는 막지 못함. 게시기가 작업을 어디서 받을지는 #28이 정함
- 전용 워커가 `external_worker`를 빠뜨린 경우. `CheckOutput`은 작업의 출처가 남았는지만 봄
- ui-qa 저장소의 실제 TypeScript 워커를 거친 왕복. 시제품 워커로는 [확인함](rt-uiqa.md#시제품-확인)
- 128KiB를 넘는 실제 이벤트의 비율. 측정값이 없음
- GitHub·Jira 이벤트를 `interject`로 기록하는 것이 bot-record의 집계 의도와 맞는지. bot-record 문서에는 값의 이름만 있음. [미확인]
- Jira 웹훅의 `user.accountId`가 모든 이벤트에 있는지. [미확인] 없으면 `on_behalf_of`를 비움

## 부록 A. `schema/task.v1.json`

```json
{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "$id": "https://github.com/bot-loop/bot-runtime/schema/task.v1.json",
  "title": "task.v1",
  "description": "디스패처가 워커에 넘기는 실행 하나. 선택 필드 추가만 하위 호환이고 삭제와 의미 변경은 task.v2로 올린다. 읽는 쪽은 모르는 필드를 무시하고, 다시 쓸 때는 그대로 둔다.",
  "type": "object",
  "required": ["task_id", "bot_id", "bot_version", "event_ref", "trigger", "data_scope", "deadline", "budget", "traceparent"],
  "properties": {
    "task_id": {"type": "string", "pattern": "^[!-~]{1,400}$"},
    "bot_id": {"type": "string", "pattern": "^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$"},
    "bot_version": {"type": "string", "pattern": "^[0-9a-f]{16}$"},
    "event_ref": {
      "type": "object",
      "required": ["source", "type", "dedupe_key", "received_at"],
      "properties": {
        "source": {"enum": ["slack", "github", "jira", "schedule"]},
        "tenant": {"$ref": "#/$defs/token"},
        "type": {"$ref": "#/$defs/token"},
        "dedupe_key": {"$ref": "#/$defs/token"},
        "received_at": {"$ref": "#/$defs/time"},
        "inbox_id": {"type": "integer", "minimum": 1, "maximum": 9007199254740991}
      }
    },
    "trigger": {"enum": ["human", "interject", "schedule", "bot"]},
    "on_behalf_of": {"type": "string", "pattern": "^(slack|github|jira):[!-~]{1,300}$"},
    "called_by": {"type": "array", "minItems": 1, "maxItems": 8, "items": {"$ref": "#/$defs/actor"}},
    "data_scope": {"enum": ["internal", "customer"]},
    "deadline": {"$ref": "#/$defs/time"},
    "budget": {
      "type": "object",
      "required": ["max_tokens", "timeout_seconds"],
      "properties": {
        "max_tokens": {"type": "integer", "minimum": 0, "maximum": 100000000},
        "timeout_seconds": {"type": "integer", "minimum": 1, "maximum": 86400}
      }
    },
    "traceparent": {
      "type": "string",
      "pattern": "^00-[0-9a-f]{32}-[0-9a-f]{16}-[0-9a-f]{2}$",
      "not": {"pattern": "^00-(0{32}|[0-9a-f]{32}-0{16})-"}
    },
    "input": {
      "type": "object",
      "required": ["body_role", "body_origin"],
      "properties": {
        "body_role": {"enum": ["instruction", "data"]},
        "body_origin": {"enum": ["slack_event", "github_webhook", "jira_webhook"]},
        "body": {"type": "object"},
        "body_ref": {
          "type": "object",
          "required": ["uri", "sha256", "size"],
          "properties": {
            "uri": {"type": "string", "pattern": "^s3://[!-~]{1,1000}$"},
            "sha256": {"type": "string", "pattern": "^[0-9a-f]{64}$"},
            "size": {"type": "integer", "minimum": 1, "maximum": 2097152}
          }
        }
      },
      "oneOf": [{"required": ["body"]}, {"required": ["body_ref"]}]
    },
    "reply_to": {"$ref": "#/$defs/target"}
  },
  "allOf": [
    {
      "if": {
        "required": ["event_ref"],
        "properties": {"event_ref": {"type": "object", "required": ["source"], "properties": {"source": {"const": "schedule"}}}}
      },
      "then": {"properties": {"trigger": {"enum": ["schedule", "bot"]}, "input": false, "on_behalf_of": false}},
      "else": {
        "required": ["input"],
        "properties": {
          "trigger": {"enum": ["human", "interject", "bot"]},
          "event_ref": {"required": ["tenant", "inbox_id"]},
          "input": {"properties": {"body_role": {"const": "data"}}}
        }
      }
    },
    {
      "if": {"required": ["trigger"], "properties": {"trigger": {"const": "human"}}},
      "then": {"required": ["on_behalf_of"]}
    },
    {
      "if": {"required": ["trigger"], "properties": {"trigger": {"const": "bot"}}},
      "then": {"required": ["called_by"]},
      "else": {"properties": {"called_by": false}}
    }
  ],
  "$defs": {
    "token": {"type": "string", "pattern": "^[!-~]{1,255}$"},
    "actor": {"type": "string", "pattern": "^(bot:[a-z0-9][a-z0-9-]{1,38}[a-z0-9]|(slack|github|jira):[!-+.-~-]{1,300})$"},
    "time": {"type": "string", "pattern": "^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\\.[0-9]{1,6})?Z$"},
    "target": {
      "type": "object",
      "required": ["kind"],
      "properties": {"kind": {"enum": ["slack", "github"]}},
      "allOf": [
        {
          "if": {"required": ["kind"], "properties": {"kind": {"const": "slack"}}},
          "then": {
            "required": ["app", "channel"],
            "properties": {
              "app": {"enum": ["chat", "approval", "notify"]},
              "channel": {"type": "string", "pattern": "^[A-Z][A-Z0-9]{1,31}$"},
              "thread_ts": {"type": "string", "pattern": "^[0-9]{1,16}\\.[0-9]{6}$"}
            }
          }
        },
        {
          "if": {"required": ["kind"], "properties": {"kind": {"const": "github"}}},
          "then": {
            "required": ["repository", "number"],
            "properties": {
              "repository": {"type": "string", "maxLength": 140, "pattern": "^[A-Za-z0-9][A-Za-z0-9_-]*/[A-Za-z0-9._-]+$"},
              "number": {"type": "integer", "minimum": 1, "maximum": 9007199254740991}
            }
          }
        }
      ]
    }
  }
}
```

## 부록 B. `schema/output.v1.json`

```json
{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "$id": "https://github.com/bot-loop/bot-runtime/schema/output.v1.json",
  "title": "output.v1",
  "description": "워커가 게시기에 넘기는 실행 결과 하나. 게시 대상은 task.v1의 reply_to 사본이고 게시기는 다르면 거부한다. 선택 필드 추가만 하위 호환이고 삭제와 의미 변경은 output.v2로 올린다.",
  "type": "object",
  "required": ["task_id", "bot_id", "bot_version", "body", "body_role", "body_origins", "evidence_refs"],
  "properties": {
    "task_id": {"type": "string", "pattern": "^[!-~]{1,400}$"},
    "bot_id": {"type": "string", "pattern": "^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$"},
    "bot_version": {"type": "string", "pattern": "^[0-9a-f]{16}$"},
    "target": {"$ref": "#/$defs/target"},
    "body": {"type": "string", "maxLength": 40000},
    "body_role": {"enum": ["instruction", "data"]},
    "body_origins": {
      "type": "array",
      "maxItems": 100,
      "uniqueItems": true,
      "items": {"type": "string", "pattern": "^(slack_event|github_webhook|jira_webhook|agent_sandbox|external_worker|tool:[a-z][a-z0-9_]{0,63})$"}
    },
    "evidence_refs": {
      "type": "array",
      "maxItems": 100,
      "uniqueItems": true,
      "items": {"type": "string", "maxLength": 1024, "pattern": "^[a-z][a-z0-9_]{0,31}:[^\\x00-\\x1f\\x7f-\\x9f]+$"}
    }
  },
  "if": {"required": ["body_role"], "properties": {"body_role": {"const": "data"}}},
  "then": {"properties": {"body_origins": {"minItems": 1}}},
  "else": {"properties": {"body_origins": {"maxItems": 0}}},
  "$defs": {
    "target": {
      "type": "object",
      "required": ["kind"],
      "properties": {"kind": {"enum": ["slack", "github"]}},
      "allOf": [
        {
          "if": {"required": ["kind"], "properties": {"kind": {"const": "slack"}}},
          "then": {
            "required": ["app", "channel"],
            "properties": {
              "app": {"enum": ["chat", "approval", "notify"]},
              "channel": {"type": "string", "pattern": "^[A-Z][A-Z0-9]{1,31}$"},
              "thread_ts": {"type": "string", "pattern": "^[0-9]{1,16}\\.[0-9]{6}$"}
            }
          }
        },
        {
          "if": {"required": ["kind"], "properties": {"kind": {"const": "github"}}},
          "then": {
            "required": ["repository", "number"],
            "properties": {
              "repository": {"type": "string", "maxLength": 140, "pattern": "^[A-Za-z0-9][A-Za-z0-9_-]*/[A-Za-z0-9._-]+$"},
              "number": {"type": "integer", "minimum": 1, "maximum": 9007199254740991}
            }
          }
        }
      ]
    }
  }
}
```
