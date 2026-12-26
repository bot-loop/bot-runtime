# 수신 이벤트 event.v1과 inbox 계약

- 작업: `rt.inbox`(#7). 구현은 `rt.inbox.impl`
- 근거: ADR-0001(언어 중립 계약), ADR-0002(관문, 소비자 커서, 중복 제거), [bot-deploy 마이그레이션 계약](https://github.com/bot-loop/bot-deploy/blob/main/docs/design/tasks/dp-migrate.md)
- 확인 표시: 「시제품 확인」은 2026-12-23에 저장소 밖 사본에 이 계약대로 만들어 돌려 본 결과(PostgreSQL 18.7, Go 1.27.4, pgx 5.13.0, macOS). 시제품은 저장소에 넣지 않음

## 목표

- 관문이 받은 이벤트 하나의 형식을 `schema/event.v1.json`(draft 2020-12)으로 고정
- 이벤트를 Postgres에 한 번만 남기는 `Put`과, 늦게 커밋된 행까지 빠짐없이 읽는 `Read` 제공
- `Put`이 오류 없이 끝나면 결과가 DB에 커밋된 상태. 관문은 이때만 ack
- 외부에서 온 글에 `data` 표시와 들어온 통로를 붙여 뒤 단계로 넘김

## 범위 밖

| 항목 | 맡는 이슈 |
|---|---|
| 출처별 수신, 서명 검증, 허용 목록, ack 응답 | #9, #10, #11 |
| 출처별 중복 키 만들기, `inbox_cursor`, 30일 보관, 지난 파티션 분리 | #8 |
| 버튼 상호작용 | #33([계약](rt-slack-interact.md)) |
| 트리거 라우팅, `unrouted` 집계 | #16 |
| `task.v1`, `output.v1`에서 `data` 표시 이어받기, 표시가 있는 제안의 승인 | #15 |
| span, 출처별 일일 집계 | #13 |
| 로그인 역할과 `GRANT` | bot-loop/bot-deploy#24 |
| 외부 글을 읽은 실행의 전면 차단 | 없음(이슈에서 제외) |

## 결정

### 중복은 파티션이 없는 `inbox_dedupe`가 막음

- 파티션 표의 고유 제약은 파티션 키를 포함해야 함([PostgreSQL 문서](https://www.postgresql.org/docs/18/ddl-partitioning.html#DDL-PARTITIONING-DECLARATIVE-LIMITATIONS)). `inbox`에 `(source, dedupe_key, received_at)`를 걸면 재전송은 `received_at`이 달라 막히지 않음
- `(source, dedupe_key)` 기본 키를 가진 `inbox_dedupe`를 따로 두고 두 표에 한 문장으로 넣음. 한쪽만 남는 상태가 없음
- 같은 키를 동시에 넣으면 뒤에 온 쪽이 앞의 커밋을 기다렸다가 중복으로 끝남. 앞쪽이 롤백되면 뒤쪽이 저장됨

### 읽기는 앞선 넣기가 끝난 뒤에 함

- `id`는 커밋보다 먼저 정해짐. 10번이 커밋 전일 때 11번을 읽고 커서를 옮기면 10번은 영영 읽히지 않음
- 넣기는 `id`를 받기 전에 공유 advisory lock을 잡고 커밋까지 쥠. 읽기는 세 단계
  1. 지금 보이는 `id`로 상한을 정함
  2. 같은 잠금을 배타로 한 번 얻었다가 바로 놓음. 상한 이하의 `id`를 받은 넣기는 모두 끝난 상태가 됨
  3. 새 스냅숏으로 커서 뒤부터 상한까지 읽음
- 새 행이 없으면 1단계에서 끝나 넣기를 막지 않음
- 2단계의 대기는 1초로 제한. 기다리는 동안 뒤에 온 넣기도 줄을 서므로 #9의 내부 기한 2초보다 짧게 둠
- 두 잠금 모두 트랜잭션 잠금. PgBouncer transaction 모드에서 세션 잠금은 쓸 수 없음([PgBouncer 문서](https://www.pgbouncer.org/features.html))
- `id` 시퀀스의 `CACHE`는 기본값 1로 둠. 늘리면 세션이 미리 받아 둔 작은 번호가 나중에 커밋돼 2단계가 보장하지 못함

검토한 다른 방법

| 방법 | 쓰지 않은 이유 |
|---|---|
| 넣기를 배타 잠금으로 줄 세우기 | 커밋 하나씩 처리하게 돼 동기 복제 지연이 그대로 쌓임. #12의 연결 64개에서 ack p99 300ms를 넘을 수 있음(추정) |
| 트랜잭션 번호 열과 `pg_snapshot_xmin` 비교 | 같은 클러스터의 긴 쓰기 트랜잭션이 읽기를 멈춤(마이그레이션 계약의 인덱스 파일은 최대 15분). 논리 백업으로 옮기면 번호가 새로 시작함 |

### 하루치 파티션은 그날 첫 이벤트가 만듦

- 서비스 역할은 DDL 권한이 없으므로 표 소유자 권한으로 도는 함수 `inbox_add_partition(day)`만 부르게 함(`SECURITY DEFINER`, `search_path` 고정)
- `Put`이 파티션이 없다는 오류를 받으면 함수를 부르고 한 번 더 넣음. 예약 작업이 멈춰도 수신이 이어짐
- 표를 따로 만들어 `ATTACH`함. `CREATE TABLE ... PARTITION OF`는 `inbox`에 `ACCESS EXCLUSIVE` 잠금을 걸어 진행 중인 넣기를 기다리고 뒤의 넣기를 막음([PostgreSQL 문서](https://www.postgresql.org/docs/18/ddl-partitioning.html#DDL-PARTITIONING-DECLARATIVE-MAINTENANCE), 시제품 확인)
- 기본(`DEFAULT`) 파티션은 두지 않음. 거기 행이 들어간 날짜의 파티션은 붙일 수 없음
- 날짜는 UTC. 함수는 DB 시각 기준 어제부터 7일 뒤까지만 받음. 시계가 크게 어긋난 관문은 `Put`이 실패하고 ack하지 않음

### 본문 상한은 2MiB

- `MaxBodyBytes = 2 << 20`. bot-deploy 경계 프록시의 상한과 같은 값. 측정값이 아니며 #12의 부하 테스트 뒤에 두 곳을 함께 다시 정함
- 정확히 2MiB는 저장, 1바이트라도 넘으면 본문을 버리고 `rejected_size` 행을 남김. 거절도 중복 키를 차지하므로 재전송은 `duplicate`
- 웹훅은 본문 전체가 있어야 서명을 확인할 수 있음. #10과 #11은 `MaxBodyBytes`를 넘는 요청을 413으로 끝내고 inbox에 적지 않음. 서명을 확인하지 못한 요청이 DB에 쓰지 못하게 하기 위함
- 따라서 `rejected_size` 행은 운영에서 Slack 이벤트에만 생김

### 저장할 수 없는 본문은 거절로 기록

- `jsonb`는 `\u0000`, 짝이 맞지 않는 서로게이트, 범위를 넘는 수를 거부함([PostgreSQL 문서](https://www.postgresql.org/docs/18/datatype-json.html)). 다시 받아도 결과가 같으므로 오류로 돌려주면 GitHub 이벤트는 흔적 없이 사라짐
- JSON 객체가 아닌 본문과 위 본문은 `rejected_body` 행을 남기고 ack하게 함

### `state`는 넣을 때 정하고 바꾸지 않음

- 값은 `stored`, `rejected_size`, `rejected_body`. 이름은 #13의 결과 이름과 맞춤
- 처리 진행 상태는 넣지 않음. 소비자가 둘(디스패처, ontology)이라 한 열에 담을 수 없고 소비자별 위치는 #8의 커서가, 실행 상태는 Temporal이 가짐

### 본문의 구분과 출처는 코드가 채움

- `body_role`은 `instruction`과 `data`. 지금 출처 셋은 모두 외부 글이므로 `data`만 허용하고 `instruction`은 스키마가 거부. 내부 출처를 더할 때 쓰는 값
- `body_origin`은 글이 들어온 통로. `source`가 라우팅과 중복 키에 쓰는 값인 것과 달리 `task.v1`과 `output.v1`이 그대로 이어받는 표시(#15)
- 어댑터가 넘기는 `event.Received`에 두 필드가 없음. 본문에 같은 이름의 키가 있어도 `body` 안에만 남음

## event.v1

원본은 `schema/event.v1.json`(부록 A). 모르는 필드는 읽는 쪽이 무시함

| 필드 | 필수 | 뜻 |
|---|---|---|
| `source` | 항상 | `slack`, `github`, `jira` |
| `app` | Slack만 | Slack 앱 id(`api_app_id`). 정의의 `app`은 용도 이름(`chat` 등)이라 #16이 설정으로 바꿔 비교. 다른 출처에 있으면 거부 |
| `dedupe_key` | 항상 | 출처 안에서 이벤트 하나를 가리키는 값. 아래 표 |
| `received_at` | 항상 | 관문이 받은 시각. UTC, 마이크로초까지, `Z`로 끝남 |
| `tenant` | 항상 | 출처 안의 조직. 아래 표 |
| `type` | 항상 | 이벤트 종류. 아래 표 |
| `body_role` | 항상 | `data`(지금은 이 값만), `instruction` |
| `body_origin` | 항상 | `slack_event`, `github_webhook`, `jira_webhook`. `source`와 짝이 맞아야 함 |
| `body` | 항상 | 출처가 보낸 JSON 객체 |
| `traceparent` | 선택 | 관문 span의 [W3C traceparent](https://www.w3.org/TR/trace-context/#traceparent-header) 버전 00. 요청 헤더로 들어온 값은 쓰지 않음 |

- `dedupe_key`, `tenant`, `type`은 공백 없는 ASCII 1~255자
- `body`는 `jsonb`를 거치므로 키 순서, 공백, 중복 키가 원문과 다를 수 있음. 저장한 본문으로 서명을 다시 확인할 수 없음

### 출처별 값

| | Slack | GitHub | Jira |
|---|---|---|---|
| `dedupe_key`(만드는 코드는 #8) | `<api_app_id>:<event_id>`. 버튼은 [따로](rt-slack-interact.md#기록-버튼의-eventv1) | `X-GitHub-Delivery` | `X-Atlassian-Webhook-Identifier` |
| `tenant` | `team_id` | `organization.login`, 없으면 `repository.owner.login` | 관문 설정의 사이트 호스트 |
| `type` | `event.SlackType` | `event.GitHubType` | 본문의 `webhookEvent` 그대로 |
| `body` | envelope의 `payload` | 요청 본문 | 요청 본문 |

### `type`과 `bot.v1`의 `events`

| 출처 | 받은 값 | `type` | 정의의 `events` |
|---|---|---|---|
| Slack | `app_mention` | `app_mention` | 같음 |
| Slack | `message` + `channel_type` `channel`, `group`, `im` | `message.channels`, `message.groups`, `message.im` | 같음 |
| Slack | `message` + 그 밖의 `channel_type`(`mpim` 등) | `message.<channel_type>` | 없음. 맞는 봇이 없는 이벤트로 셈 |
| GitHub | `X-GitHub-Event: push`, 본문에 `action` 없음 | `push` | 같음 |
| GitHub | `X-GitHub-Event: pull_request`, `action: opened` | `pull_request.opened` | 같음 |
| GitHub | `action`이 `^[a-z][a-z_]*$`에 맞지 않음 | 이벤트 이름만 | 같음 |
| Jira | `jira:issue_created`, `comment_created` | 그대로 | 같음 |

- 표기가 같으므로 디스패처(#16)는 문자열을 그대로 비교. 예외 하나: 정의가 GitHub 이벤트 이름만 적었으면(`pull_request`) `type`에서 첫 `.` 앞부분과 비교해 모든 동작을 받음
- `action`을 거르는 이유: `repository_dispatch`의 `action`은 호출한 쪽이 정한 임의의 글([GitHub 문서](https://docs.github.com/en/webhooks/webhook-events-and-payloads#repository_dispatch))
- 정의의 `button`에 맞는 `type`은 `block_actions.<action_id>`([계약](rt-slack-interact.md)). 디스패처는 아직 이 트리거를 쓰지 않음
- 정의의 `schedule`에 맞는 `type`은 없음. 예약은 inbox를 거치지 않음(#31)

### 호환 규칙

- 선택 필드 추가, enum 값 추가, 한계 완화는 `event.v1` 안에서 함. 새 필드는 null을 받는 열을 더하는 확장 마이그레이션을 먼저 적용
- 필드 삭제, 의미 변경, 필수 필드 추가는 `event.v2`
- `source`나 `body_origin` 값을 더할 때는 모르는 값을 만나도 되는지 두 소비자를 먼저 확인

## 표

`migrations/0001_inbox.sql`은 부록 B를 그대로 씀. bot-deploy의 마이그레이션 도구로 superuser가 아닌 DB 소유자 역할에서 적용됨(시제품 확인)

- `inbox`: `state`가 `stored`인 행이 event.v1 하나. 열 이름이 필드 이름과 같고 `NULL`은 필드 없음. `id`와 `state`는 event.v1에 없는 열
- `id`는 늘어나기만 하고 중간 번호가 빌 수 있음(중복, 실패한 넣기)
- 파일에 시간 상한 설정 이름을 쓰지 않음. 주석에 있어도 마이그레이션 도구가 거부
- 역할 이름이 정해지지 않아 `GRANT`는 없음. bot-loop/bot-deploy#24에 필요한 권한

| 역할 | 권한 |
|---|---|
| 관문 | `inbox`의 `INSERT`, `inbox_dedupe`의 `INSERT`와 `SELECT (source, dedupe_key)`, `inbox_add_partition(date)`의 `EXECUTE` |
| 디스패처, ontology | `inbox`의 `SELECT` |

- `0002`의 표와 함수에 필요한 권한은 [rt-dedupe](rt-dedupe.md#권한)
- `inbox_dedupe`의 `SELECT`는 `ON CONFLICT` 대상 열을 읽는 데 필요함([PostgreSQL 문서](https://www.postgresql.org/docs/18/sql-insert.html)). 이 권한만으로 넣기와 읽기가 되고 서로의 동작은 거부됨(시제품 확인)

### Go를 쓰지 않는 소비자

ontology처럼 이 저장소의 코드를 쓰지 않는 소비자도 같은 순서로 읽음. 주 서버에 연결하고 문장마다 따로 커밋

```sql
-- 1. 상한. NULL이면 새 행이 없음
SELECT max(id) FROM (SELECT id FROM inbox WHERE id > :after ORDER BY id LIMIT :limit) ids;
-- 2. 두 문장을 한 번의 simple query로 보냄. 암묵 트랜잭션 하나가 됨
SET LOCAL lock_timeout = '1s'; SELECT pg_advisory_xact_lock(1768841839, 1);
-- 3. 읽은 뒤 커서는 :bound로 옮김. 저장된 가장 큰 id를 넘는 값은 DB가 거부함
SELECT * FROM inbox WHERE id > :after AND id <= :bound AND state = 'stored' ORDER BY id;
```

- 2번을 `BEGIN`과 `COMMIT`으로 감싸 여러 번에 나눠 보내지 않음. 그 사이 소비자가 멈추면 배타 잠금이 남아 모든 넣기가 막힘

## Go 인터페이스

### 패키지 `schema`

```go
//go:embed event.v1.json
var EventV1 string
```

- `botdef`의 `schemaJSON` 사본을 옮기는 일은 #55, `task.v1`과 `output.v1`의 변수를 더하는 일은 #15

### 패키지 `event`

```go
const (
	SourceSlack  = "slack"
	SourceGitHub = "github"
	SourceJira   = "jira"
)

// Received는 관문 어댑터가 출처에서 받은 값이다. 본문의 구분과 출처는 New가 정하므로 필드가 없다.
type Received struct {
	Source      string
	App         string // Slack만
	DedupeKey   string
	Tenant      string
	Type        string
	TraceParent string // 없으면 빈 문자열
	Body        []byte
}

// Event는 event.v1이다. json 태그는 스키마 필드 이름이고 App과 TraceParent는 omitempty다.
type Event struct {
	Source, App, DedupeKey string
	ReceivedAt             time.Time
	Tenant, Type           string
	BodyRole, BodyOrigin   string
	TraceParent            string
	Body                   json.RawMessage
}

// ErrBody는 본문이 JSON 객체가 아닐 때의 오류다.
var ErrBody error

// InvalidError는 본문 밖의 필드가 event.v1에 맞지 않을 때의 오류다.
type InvalidError struct{ Reason string }

// New는 BodyRole과 BodyOrigin을 채우고 event.v1로 검사한다. at은 UTC 마이크로초로 자른다.
func New(r Received, at time.Time) (Event, error)

func SlackType(typ, channelType string) string
func GitHubType(name, action string) string
```

- `New`의 순서: 본문이 JSON 객체인지 확인 → 필드 채우기 → 본문을 `{}`로 바꾼 사본을 스키마로 검사. 본문의 스키마 조건은 `"type": "object"` 하나라 첫 단계와 같은 검사이고 큰 본문을 다시 풀지 않음
- 스키마 컴파일은 `sync.OnceValues`로 한 번. 스키마를 바꾸거나 검사를 끄는 인자는 두지 않음

### 패키지 `inbox`

```go
const MaxBodyBytes = 2 << 20

type Result string

const (
	Stored       Result = "stored"
	Duplicate    Result = "duplicate"
	RejectedSize Result = "rejected_size"
	RejectedBody Result = "rejected_body"
)

// Open은 연결 풀을 열고 표와 열이 있는지 확인한다. DDL은 실행하지 않는다.
func Open(ctx context.Context, connString string) (*Store, error)
func (s *Store) Close()

// Put은 이벤트 하나를 남긴다. 오류가 nil이면 결과가 커밋된 것이고 이때만 ack한다.
func (s *Store) Put(ctx context.Context, r event.Received) (Result, error)

type Row struct {
	ID    int64
	Event event.Event
}

// Page.Next는 다음 Read에 넘길 값이다. 거절된 행만 있어 Rows가 비어도 앞으로 간다.
type Page struct {
	Rows []Row
	Next int64
	// 비공개 필드에 읽은 범위를 담는다. Advance가 확인한다
}

// Read는 id가 after보다 큰 이벤트를 id 순서로 읽는다. 처음에는 after에 0을 넘긴다.
func (s *Store) Read(ctx context.Context, after int64, limit int) (Page, error)
```

- `Open`의 확인은 `pg_attribute`와 `to_regclass`로 함. 관문과 소비자의 표 권한이 달라 `SELECT ... LIMIT 0`은 한쪽에서 실패(시제품 확인)
- `Put`의 순서
  1. 본문이 `MaxBodyBytes`를 넘으면 `{}`로 바꾸고 `RejectedSize`
  2. `event.New`. `ErrBody`면 본문을 `{}`로 바꾸고 `RejectedBody`로 다시 `New`
  3. 아래 문장 실행. 거절이면 `body`에 `NULL`
  4. SQLSTATE가 `23514`이고 제약 이름이 비어 있으면 파티션이 없는 것. `SELECT inbox_add_partition($1::date)`에 `received_at`의 UTC 날짜를 넘기고 3을 한 번 더 실행. `CHECK` 위반은 제약 이름이 있어 구분됨
  5. `stored`로 넣다가 SQLSTATE 클래스 `22`나 `54001`(중첩이 깊어 서버의 스택 상한을 넘음)을 받으면 `rejected_body`로 3과 4를 다시 실행. 그날 첫 이벤트의 본문이 거절돼도 파티션을 만들어야 함
  6. 들어간 행이 없으면 `Duplicate`
- 넣기는 반드시 한 문장. 여러 문장으로 나누면 관문이 멈췄을 때 공유 잠금이 남아 읽기가 1초마다 넣기를 막음

```sql
WITH gate AS MATERIALIZED (
    SELECT pg_advisory_xact_lock_shared(1768841839, 1)
), fresh AS (
    INSERT INTO inbox_dedupe (source, dedupe_key, received_at)
    SELECT $1, $2, $3 FROM gate
    ON CONFLICT (source, dedupe_key) DO NOTHING
    RETURNING 1
), counted AS (
    INSERT INTO inbox_duplicate (day, source, count)
    SELECT ($3 AT TIME ZONE 'UTC')::date, $1, 1 WHERE NOT EXISTS (SELECT FROM fresh)
    ON CONFLICT (day, source) DO UPDATE SET count = inbox_duplicate.count + 1
)
INSERT INTO inbox (source, dedupe_key, received_at, state, app, tenant, type,
                   body_role, body_origin, traceparent, body)
SELECT $1, $2, $3, $4, nullif($5, ''), $6, $7, $8, $9, nullif($10, ''), $11 FROM fresh
```

- `counted`는 #8이 더함. 중복이면 출처별 수를 늘림([rt-dedupe](rt-dedupe.md))
- `id`는 `fresh`의 행이 나온 뒤에 정해지고 `fresh`는 `gate`의 행을 읽으므로 잠금이 항상 먼저
- `Read`는 위 「Go를 쓰지 않는 소비자」의 세 단계. 2번은 pgx가 인자 없는 `Exec`를 simple protocol로 보내 한 번에 감. 돌려주는 행은 `limit`보다 늦게 커밋된 행만큼 많을 수 있음
- 잠금 번호: `1768841839`는 `inbo`의 ASCII 값. 둘째 수는 넣기와 읽기가 1, 파티션 만들기가 2, [실행 자리 얻기](rt-slots.md#자리)가 3
- 시각은 `Store`의 비공개 필드 `now func() time.Time`에서 얻음. 날짜가 다른 재전송을 테스트하는 데 씀. 공개 인자로 열지 않음

## 오류 종류와 실패 때 동작

| 상황 | 돌려주는 값 | 남는 상태와 부르는 쪽 동작 |
|---|---|---|
| 새 이벤트 | `Stored`, nil | 두 표에 한 행씩. ack |
| 같은 `(source, dedupe_key)` | `Duplicate`, nil | `inbox_duplicate`의 수만 1 늘어남. ack |
| 본문이 2MiB 초과 | `RejectedSize`, nil | 본문 없는 행. ack |
| 본문이 JSON 객체가 아니거나 `jsonb`가 거부 | `RejectedBody`, nil | 본문 없는 행. ack |
| 본문 밖 필드가 event.v1 위반 | `*event.InvalidError` | 저장하지 않음. 어댑터 결함이므로 ack하지 않고 오류를 기록 |
| 파티션 날짜가 범위를 벗어남 | 오류(`파티션을 만들 수 없는 날짜`) | 저장하지 않음. ack하지 않음 |
| 연결 실패, `ctx` 기한 초과, 장애 조치 | 오류 | 커밋 여부를 모를 수 있음. ack하지 않음. 재전송이 오면 `Stored`나 `Duplicate`로 정해짐 |
| `Read`에서 앞선 넣기가 1초 안에 끝나지 않음 | 오류(SQLSTATE `55P03`) | 빈 `Page`. 커서를 그대로 두고 다음 주기에 다시 읽음 |
| `Read`의 다른 오류 | 오류 | 같음 |
| 표나 열이 없음 | `Open`이 오류 | 프로세스가 시작하지 않음 |
| 내장 스키마 컴파일 실패 | `*InvalidError`가 아닌 오류 | 바이너리 결함. 저장하지 않음 |

- `Put`과 `Read` 안에서 재시도하지 않음(파티션을 만든 뒤의 한 번 제외). 기한은 부르는 쪽의 `ctx`가 정함
- 오류 문구에 본문을 넣지 않음. `pgconn.PgError`의 `Detail`과 `Where`도 적지 않음

## 다른 작업과의 경계

| 작업 | 이 계약에서 가져갈 것 |
|---|---|
| #8 | 구현은 [rt-dedupe](rt-dedupe.md). 커서는 `Advance`에 `Page`를 넘겨 `Page.Next`로 옮김. `migrations/0002`에서 `inbox_cursor`와 파티션 분리 함수를 더하고 0001은 고치지 않음. 30일 지난 키는 `inbox_dedupe.received_at`으로 삭제. 정리 작업이 `inbox_add_partition`으로 다음 날 파티션을 미리 만들면 그날 첫 이벤트의 지연도 사라짐. `DETACH ... CONCURRENTLY`는 트랜잭션 블록 안에서 실행할 수 없어 함수에 넣지 못함 |
| #9 | WebSocket 읽기 상한은 `MaxBodyBytes`보다 크게 둠. 넘는 메시지도 `envelope_id`를 읽어야 ack할 수 있음. `payload`의 `token`(폐기 예정인 검증 토큰)은 `Body`에 넣기 전에 지움 |
| #10, #11 | 요청 본문은 `MaxBodyBytes`까지 읽고 넘으면 413. `Put`은 서명을 확인한 뒤에만 부름 |
| #14 | 아래 「테스트」의 Postgres 도우미 |
| #15 | `body_role`과 `body_origin`을 `task.v1`로 복사. 본문은 `inbox.id`로 가리킬 수 있음 |
| #16 | `type` 비교 규칙, `app`을 용도 이름으로 바꾸기 |

## 파일별 변경 목록

| 파일 | 변경 |
|---|---|
| `schema/event.v1.json` | 새로 만듦. 부록 A |
| `schema/embed.go` | 새로 만듦. `EventV1` |
| `event/event.go` | 새로 만듦. 위 인터페이스 |
| `event/event_test.go` | 새로 만듦. DB가 필요 없어 빌드 태그 없음 |
| `event/testdata/slack-mention`, `github-comment`, `jira-created` | 새로 만듦. 각각 `.body.json`(출처가 보낸 본문)과 `.event.json`(만들어진 event.v1). 다른 언어 구현도 쓰는 골든 파일 |
| `migrations/0001_inbox.sql` | 새로 만듦. 부록 B |
| `inbox/store.go` | 새로 만듦. 위 인터페이스 |
| `inbox/store_test.go` | 새로 만듦. `integration` 태그 |
| `inbox/postgres_test.go` | 새로 만듦. `integration` 태그. 「테스트」의 조건에 따라 #14의 도우미를 부르거나 컨테이너를 직접 띄움 |
| `.github/workflows/ci.yml` | 아래 CI |
| `.github/CODEOWNERS` | `/migrations/`, `/inbox/`, `/event/` 줄. 소유자는 `/schema/`와 같음 |
| `go.mod`, `go.sum` | `github.com/jackc/pgx/v5` v5.13.0 뒤 `go mod tidy`. `golang.org/x/text`가 v0.41.0 이상으로 함께 오름 |
| `README.md` | 폴더 표의 `schema/`, `inbox/`, `migrations/` 상태와 `event/` 행, 「검증」의 통합 테스트 명령, 「확인한 것과 못 한 것」 |
| `docs/design/tasks/rt-def-schema.md` | 「확인 못 하는 것」의 `event.v1` 표기 항목을 이 문서 링크로 바꿈 |
| `docs/design/tasks/rt-inbox.md` | 구현하며 달라진 것 |

- 기대값이 달라지는 기존 테스트는 없음
- `botdef/`, `internal/testenv/`, `.github/workflows/integration.yml`, `Makefile`은 고치지 않음

### CI

- #14의 `integration.yml`이 `-tags integration`으로 `./inbox/...`를 이미 돌리면 `check` job은 그대로 둠. 아니면 `check` job에서 `go vet`과 golangci-lint(`args: --build-tags=integration`)에 태그를 붙이고 `go test -race -tags integration ./inbox/...` 단계를 더함
- job `migrations`를 더함. bot-deploy 계약의 「서비스 저장소가 할 일」. 빈 `postgres:18` 서비스 컨테이너에 실제 마이그레이션 도구로 적용. 배포한 적이 없으므로 `next` 한 번만

```sh
go run github.com/bot-loop/bot-deploy/tools/migrate@43f526c95851ebc7f3adbe53b419ab9078922230 up -dir migrations
```

- 환경 변수 여덟 개는 bot-deploy 계약의 「명령」 표. `MIGRATE_SERVICE=bot-runtime`, `MIGRATE_RELEASE=next`. 비밀번호 파일은 `$RUNNER_TEMP`에 만듦

## 테스트

- 통합 테스트는 실제 Postgres 18에서 돌고 테스트마다 새 DB에 `migrations/*.sql`을 적용
- Postgres를 띄우는 방법: 구현을 시작할 때 `main`에 #14의 `internal/testenv`가 있고 `go test -tags integration ./inbox/...`만으로 Postgres가 뜨면 그것을 씀. 아니면 `TestMain`에서 `docker run`으로 `postgres:18`을 띄우고 끝나면 지움. 포트는 `127.0.0.1`에 자동 배정
- 구현은 `TestMain`에서 직접 띄움. #14의 `testenv.Postgres`는 `make itest`로만 서버를 받고 역할이 superuser가 아니라 `TestRoles_LeastPrivilege`와 `max_stack_depth` 설정에 쓸 수 없음. `make itest`도 `./inbox/...`를 함께 실행함
- Docker나 Postgres가 없으면 건너뛰지 않고 실패

### 안전장치별 테스트

| 안전장치 | 빼는 방법 | 실패해야 하는 테스트 |
|---|---|---|
| 고유 제약 | `inbox_dedupe`의 기본 키와 `ON CONFLICT`에 `received_at` 추가 | `TestPut_Duplicate`, `TestPut_DuplicateAcrossDays`, `TestPut_ConcurrentSameKey` |
| 본문 크기 상한 | 길이 비교 삭제, `>`를 `>=`로 변경 | `TestPut_BodyLimit`. 정확히 2MiB는 `stored`, 1바이트 초과는 `rejected_size`에 `body`가 `NULL` |
| 저장할 수 없는 본문의 거절 기록 | 5번 단계 삭제 | `TestPut_UnstorableBody` |
| 넣기의 공유 잠금 | `gate`를 `SELECT 1`로 변경 | `TestRead_WaitsForEarlierPut` |
| 읽기의 배타 잠금 | 2단계 삭제 | `TestRead_WaitsForEarlierPut` |
| 읽기 대기 1초 | `SET LOCAL` 삭제 | `TestRead_WaitsForEarlierPut` |
| 없는 파티션 만들기 | 4번 단계 삭제 | `TestPut_FirstEventOfDay` |
| 파티션 동시 만들기 | 함수의 advisory lock 삭제 | `TestPut_FirstEventOfDay` |
| 파티션 날짜 범위 | 함수의 범위 조건 삭제 | `TestPut_RejectsFarDate` |
| 수신을 막지 않는 파티션 추가 | `ATTACH`를 `PARTITION OF`로 변경 | `TestAddPartition_DoesNotWaitForPut` |
| 서비스 역할의 DDL 금지 | `SECURITY DEFINER` 삭제, `REVOKE` 삭제 | `TestRoles_LeastPrivilege` |
| 출처 필드 필수 | 스키마 `required`에서 `body_origin`이나 `body_role` 삭제 | `TestSchema_RequiredFields` |
| 외부 글은 `data` | 스키마의 `body_role` 조건 삭제 | `TestSchema_ExternalBodyIsData` |
| 구분을 코드가 채움 | `New`가 본문에서 값을 읽도록 변경 | `TestNew_Golden`, `TestPut_InjectedWebhookIsData` |

- 시제품에서 맨 끝 줄을 뺀 나머지를 하나씩 뺐고 매번 같은 내용을 확인하는 테스트가 실패함
- `TestRead_WaitsForEarlierPut`: 트랜잭션을 연 채로 넣기 문장을 실행하고 다른 연결로 `Put`을 끝낸 뒤 `Read`. 앞의 넣기가 열려 있는 동안 `55P03`이고 커밋한 뒤에는 두 행이 `id` 순서로 나와야 통과. `Read`에 5초 기한을 주고 연 트랜잭션은 풀을 닫기 전에 롤백되게 `t.Cleanup`에 등록. 빠뜨리면 실패할 때 풀 닫기에서 멈춤(시제품 확인)

### 나머지 테스트

| 테스트 | 확인하는 것 |
|---|---|
| `TestNew_Golden` | 출처 셋의 `.body.json`이 `.event.json`과 같은 문서가 됨. `github-comment` 본문에는 지시문과 최상위 `body_role: instruction`을 넣어 둠 |
| `TestPut_InjectedWebhookIsData` | 같은 `github-comment` 본문을 넣고 읽으면 `body_role`이 `data`, `body_origin`이 `github_webhook`이고 지시문은 `body` 안에만 있음 |
| `TestSchema_RequiredFields` | 필수 필드를 하나씩 뺀 문서를 거부. Slack은 `app`도 포함 |
| `TestSchema_ExternalBodyIsData` | 출처마다 `instruction`과 짝이 다른 `body_origin`을 거부 |
| `TestSchema_UnknownFieldAccepted` | 모르는 필드가 있어도 통과 |
| `TestNew_Rejects` | 모르는 출처, Slack이 아닌데 `app`, 빈 값, 256자, NUL, 줄바꿈, 0으로만 된 trace id가 `*InvalidError`. 배열, 빈 본문, 깨진 JSON이 `ErrBody` |
| `TestType_MatchesBotDefinition` | 위 `type` 표의 값을 `events`에 넣은 정의가 `botdef.Parse`를 통과. Slack은 `bot.v1`의 `events` 값 네 개가 모두 `SlackType`에서 나옴 |
| `TestPut_ConcurrentSameKey` | 같은 키를 32개 고루틴이 넣으면 `stored` 하나, 나머지 `duplicate`, 행 하나 |
| `TestPut_WaitsForSameKey` | 앞의 넣기가 커밋되면 `duplicate`, 롤백되면 `stored` |
| `TestPut_InvalidFieldIsNotStored` | event.v1 위반은 중복 키도 남기지 않음 |
| `TestPut_SameKeyOtherSource` | 출처가 다르면 같은 키도 저장 |
| `TestRead_FollowsCursor` | 8개 고루틴이 300개씩 넣는 동안 `limit` 7로 읽어 2,400개를 한 번씩 받음 |
| `TestRead_SkipsRejected` | 거절된 행은 나오지 않고 `Next`는 그 뒤로 감. 새 행이 없으면 `Next`가 `after`와 같음 |
| `TestRead_RoundTrip` | `Put`에 준 필드가 그대로 나옴. `app`과 `traceparent`가 없는 경우 포함 |
| `TestCompile_BrokenSchema`(`schema/validate_test.go`) | 스키마 컴파일 실패가 `*schema.ViolationError`가 아닌 오류 |
| `TestOpen_RequiresTables` | 표가 없거나 열이 하나 모자란 DB에서 오류 |

- `TestPut_UnstorableBody`의 사례: `{"a":"\u0000"}`, `{"a":"\ud800"}`, `{"a":1e999999}`, UTF-8이 아닌 바이트, 깊은 중첩(DB의 `max_stack_depth`를 100kB로 낮춤), 배열, 빈 본문. 사례마다 파티션이 없는 새 DB를 씀
- `TestRoles_LeastPrivilege`: 위 권한 표대로 역할 둘을 만들어 관문은 넣기만, 소비자는 읽기만 되는지 확인. 역할은 DB 밖의 객체라 이름을 테스트마다 다르게 함. 컨테이너를 지울 때 함께 사라짐

## 검증 명령

```sh
go mod tidy
test -z "$(gofmt -l .)" && go vet -tags integration ./... && golangci-lint run --build-tags=integration ./...
go test -race ./...
go test -race -tags integration ./inbox/... ./event/...
```

## 확인 못 하는 것

- PgBouncer를 거친 넣기와 읽기. 시제품은 Postgres에 직접 연결함. 트랜잭션 잠금과 `SET LOCAL`만 쓰므로 transaction 모드에서 돌 것으로 보지만 실행은 #12
- 동기 복제 지연이 있을 때 2단계 대기가 ack 지연에 주는 영향. #12의 측정 대상
- 주 서버 장애 조치 중의 수신 보존. #44
- 본문 상한 2MiB가 실제 이벤트에 충분한지. 두 저장소 모두 추정값
- Jira 웹훅 본문의 최대 크기. [미확인] 문서에서 찾지 못함

## 참고

- Slack 이벤트의 `event_id`, `api_app_id`, 재전송 3회: https://docs.slack.dev/apis/events-api/
- Slack `message`의 `channel_type`: https://docs.slack.dev/reference/events/message
- GitHub 웹훅 헤더와 25MB 상한: https://docs.github.com/en/webhooks/webhook-events-and-payloads
- Jira 웹훅의 `webhookEvent`, `X-Atlassian-Webhook-Identifier`: https://developer.atlassian.com/cloud/jira/platform/webhooks/
- PostgreSQL advisory lock: https://www.postgresql.org/docs/18/explicit-locking.html#ADVISORY-LOCKS
- `SECURITY DEFINER` 함수의 `search_path`: https://www.postgresql.org/docs/18/sql-createfunction.html#SQL-CREATEFUNCTION-SECURITY
- 경계 프록시의 본문 상한: https://github.com/bot-loop/bot-deploy/blob/main/docs/design/ingress.md

## 부록 A. `schema/event.v1.json`

```json
{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "$id": "https://github.com/bot-loop/bot-runtime/schema/event.v1.json",
  "title": "event.v1",
  "description": "관문이 받은 이벤트 하나. inbox의 state가 stored인 행과 필드 이름이 같다. 필드 추가만 하위 호환이고 삭제와 의미 변경은 event.v2로 올린다. 읽는 쪽은 모르는 필드를 무시한다.",
  "type": "object",
  "required": ["source", "dedupe_key", "received_at", "tenant", "type", "body_role", "body_origin", "body"],
  "properties": {
    "source": {"enum": ["slack", "github", "jira"]},
    "app": {"type": "string", "pattern": "^A[A-Z0-9]{1,31}$"},
    "dedupe_key": {"$ref": "#/$defs/token"},
    "received_at": {"type": "string", "pattern": "^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\\.[0-9]{1,6})?Z$"},
    "tenant": {"$ref": "#/$defs/token"},
    "type": {"$ref": "#/$defs/token"},
    "body_role": {"enum": ["instruction", "data"]},
    "body_origin": {"enum": ["slack_event", "github_webhook", "jira_webhook"]},
    "traceparent": {
      "type": "string",
      "pattern": "^00-[0-9a-f]{32}-[0-9a-f]{16}-[0-9a-f]{2}$",
      "not": {"pattern": "^00-(0{32}|[0-9a-f]{32}-0{16})-"}
    },
    "body": {"type": "object"}
  },
  "allOf": [
    {
      "if": {"required": ["source"], "properties": {"source": {"const": "slack"}}},
      "then": {
        "required": ["app"],
        "properties": {"body_role": {"const": "data"}, "body_origin": {"const": "slack_event"}}
      },
      "else": {"properties": {"app": false}}
    },
    {
      "if": {"required": ["source"], "properties": {"source": {"const": "github"}}},
      "then": {"properties": {"body_role": {"const": "data"}, "body_origin": {"const": "github_webhook"}}}
    },
    {
      "if": {"required": ["source"], "properties": {"source": {"const": "jira"}}},
      "then": {"properties": {"body_role": {"const": "data"}, "body_origin": {"const": "jira_webhook"}}}
    }
  ],
  "$defs": {
    "token": {"type": "string", "pattern": "^[!-~]{1,255}$"}
  }
}
```

## 부록 B. `migrations/0001_inbox.sql`

```sql
-- 관문이 ack 전에 이벤트를 남기는 표. 열 이름은 schema/event.v1.json의 필드 이름과 같다.
-- 적용은 마이그레이션 역할이 하고 서비스 역할은 DDL 권한이 없다.
CREATE TABLE inbox (
    id          bigint      GENERATED ALWAYS AS IDENTITY,
    received_at timestamptz NOT NULL,
    state       text        NOT NULL CHECK (state IN ('stored', 'rejected_size', 'rejected_body')),
    source      text        NOT NULL,
    app         text,
    dedupe_key  text        NOT NULL,
    tenant      text        NOT NULL,
    type        text        NOT NULL,
    body_role   text        NOT NULL,
    body_origin text        NOT NULL,
    traceparent text,
    body        jsonb,
    PRIMARY KEY (id, received_at),
    CHECK ((state = 'stored') = (body IS NOT NULL))
) PARTITION BY RANGE (received_at);

-- 파티션 표의 고유 제약은 파티션 키를 포함해야 해서 날짜가 다른 재전송을 막지 못한다. 중복은 이 표가 막는다.
CREATE TABLE inbox_dedupe (
    source      text        NOT NULL,
    dedupe_key  text        NOT NULL,
    received_at timestamptz NOT NULL,
    PRIMARY KEY (source, dedupe_key)
);

-- UTC 하루치 파티션을 만든다. 이미 있으면 아무것도 하지 않는다.
-- PARTITION OF는 inbox에 ACCESS EXCLUSIVE 잠금을 걸어 수신을 막으므로 표를 따로 만들어 붙인다.
CREATE FUNCTION inbox_add_partition(day date) RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
    name  text := 'inbox_' || to_char(day, 'YYYYMMDD');
    today date := (now() AT TIME ZONE 'UTC')::date;
BEGIN
    IF day IS NULL OR day < today - 1 OR day > today + 7 THEN
        RAISE EXCEPTION '파티션을 만들 수 없는 날짜: %', day;
    END IF;
    PERFORM pg_advisory_xact_lock(1768841839, 2);
    IF to_regclass('public.' || name) IS NOT NULL THEN
        RETURN;
    END IF;
    EXECUTE format('CREATE TABLE public.%I (LIKE public.inbox INCLUDING CONSTRAINTS)', name);
    EXECUTE format('ALTER TABLE public.inbox ATTACH PARTITION public.%I FOR VALUES FROM (%L) TO (%L)',
        name, day::text || ' 00:00:00+00', (day + 1)::text || ' 00:00:00+00');
END
$$;
REVOKE ALL ON FUNCTION inbox_add_partition(date) FROM PUBLIC;
```
