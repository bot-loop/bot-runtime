# 중복 키, 소비자 커서, 30일 보관

- 작업: `rt.dedupe.impl`(#8)
- 앞 계약: [수신 이벤트 event.v1과 inbox 계약](rt-inbox.md). 넣기와 읽기의 잠금은 거기서 정함
- 코드: `inbox/key.go`, `inbox/cursor.go`, `inbox/retention.go`, `cmd/gateway/clean.go`, `migrations/0002_inbox_cursor.sql`, `migrations/0010_inbox_cursor_upper.sql`

## 중복 키

| 출처 | 함수 | 키 | 값이 없을 때 |
|---|---|---|---|
| Slack | `SlackKey(app, eventID, body)` | `<api_app_id>:<event_id>` | `sha256:<본문 SHA-256>` |
| GitHub | `GitHubKey(header, body)` | `X-GitHub-Delivery` | 같음 |
| Jira | `JiraKey(header, body)` | `X-Atlassian-Webhook-Identifier` | 같음 |

- 본문은 출처가 보낸 바이트 그대로 넘김. 상한을 넘는 Slack 본문도 자르기 전에 해시함
- 중복 판정은 `inbox_dedupe`의 기본 키가 함. 프로세스 메모리 캐시는 없음
- 중복으로 버린 수는 `inbox_duplicate(day, source, count)`에 넣기와 같은 문장으로 더함. `day`는 UTC. 일일 대사는 이 표 대신 span과 같은 판정으로 센 [`gateway_receipt`](rt-gw-record.md#집계)를 씀
  - 같은 날 같은 출처의 중복은 한 행을 고치므로 커밋을 차례로 기다림. 지연은 #12의 재전송 10% 부하에서 잼

## 소비자 커서

- `inbox_cursor(consumer, last_id)`. 소비자는 `dispatcher`, `ontology`이고 마이그레이션이 0으로 넣어 둠. 한 번도 읽지 않은 소비자도 정리를 막음
- 한 주기: `Cursor` → `Read` → 처리 → `Advance(Page)`. 처리 뒤에 옮기므로 중간에 멈추면 같은 이벤트를 다시 받음. 이중 실행은 워크플로 ID가 막음(#17)
- 저장할 값은 `Page.Next`뿐. 눈에 보이는 가장 큰 `id`를 저장하면 `id`를 먼저 받고 늦게 커밋된 행을 건너뜀
- 상한은 두 곳에서 검사
  - Go: `Advance`가 `Read`가 돌려준 `Page`를 받음. `Next`를 바꾼 `Page`, `Read`를 거치지 않은 `Page`, 저장된 커서보다 뒤에서 읽기 시작한 `Page`는 `ErrCursorBeyondRead`. 여러 페이지를 읽었으면 읽은 순서대로 넘김
  - DB: `0010`의 트리거가 저장된 가장 큰 `id`를 넘는 값을 거부. `UPDATE`를 직접 쓰는 소비자에도 적용됨
  - DB는 소비자가 읽은 위치를 모름. `UPDATE`를 직접 쓰는 소비자가 읽은 상한과 저장된 가장 큰 `id` 사이의 값을 쓰면 막지 못하므로 [읽는 순서](rt-inbox.md#go를-쓰지-않는-소비자)의 `:bound`만 써야 함
- 역행은 DB 트리거가 거부. `UPDATE`를 직접 쓰는 소비자에도 적용됨. Go에서는 `ErrCursorBackward`
  - 레플리카 둘이 같은 커서를 쓰면 늦게 끝난 쪽이 이 오류를 받음. `Cursor`를 다시 읽고 이어 감
- 지난 이벤트를 다시 처리할 때 커서를 되돌리지 않음. 시작할 `id`를 아래 문장으로 찾아 `Read`에 넘김

```sql
SELECT coalesce(min(id) - 1, 0) FROM inbox WHERE received_at >= :since;
```

- 소비자를 더하거나 빼는 일은 마이그레이션으로 함. 쓰지 않는 소비자의 행이 남으면 파티션이 계속 쌓임

## 30일 보관

관문(`cmd/gateway`)이 시작할 때 한 번, 그 뒤 6시간마다 `Clean`을 부름

- 관문을 고른 이유: `inbox`에 연결된 채 늘 떠 있는 프로세스가 관문뿐임. 디스패처에는 계속 도는 명령이 아직 없음
- 하루에 한 번 이상 끝나야 하므로 실패해도 그날 다시 부를 수 있게 6시간으로 둠. 설계 값이고 설정으로 바꾸지 못함
- 한 번에 5분을 넘기면 끊음. 실패하면 `경보 inbox: 정리하지 못해` 로그(`ERROR`)를 내고 다음 주기에 다시 부름. 관문은 계속 받음
- 끝나면 지운 파티션 수, 막힌 파티션 수, 지운 키 수를 `inbox 정리` 로그(`INFO`)로 냄. 관문이 지표를 내보내지 않아 로그만 남김
- 레플리카마다 부름. 동시에 불러도 파티션은 한 번만 지워지고 경보는 레플리카 수만큼 나옴
- 관문의 DB 역할에 아래 [권한](#권한)이 없으면 주기마다 실패 로그가 남고 정리되지 않음

`Clean`의 순서는 아래와 같고 오류가 나면 거기서 멈춤

1. `inbox_expired_partitions()`로 모든 행이 30일을 넘긴 파티션과 읽지 않은 행이 있는 소비자를 찾음
2. 막힌 파티션마다 `경보 inbox:` 로그(`ERROR`)를 날짜, 소비자와 함께 냄. `Cleanup.Blocked`로도 돌려줌
3. 다음 날 파티션을 미리 만듦
4. `inbox_delete_expired_keys()`로 720시간이 지난 중복 키를 지움. 그 키는 다시 저장됨
5. 막히지 않은 파티션마다 `inbox_drop_partition(day)`로 떼어 지움

- 30일은 DB 함수에 고정. 인자로 줄이지 못함
- `inbox_drop_partition`은 `inbox`를 잠근 뒤 1번 조건을 다시 확인하고, 맞지 않으면 지우지 않고 `false`
  - 확인을 먼저 하면 그 뒤에 커밋된 행이 파티션과 함께 사라짐
- `DETACH ... CONCURRENTLY`를 쓰지 않은 이유: 트랜잭션 안에서 실행할 수 없어 함수에 넣지 못하고, 서비스 역할에 표 소유권을 주어야 함
- 대신 `inbox` 전체의 `ACCESS EXCLUSIVE` 잠금이 필요함. 대기는 1초로 제한하고 넘으면 SQLSTATE `55P03`으로 끝내 다음 주기로 넘김. 그동안 뒤에 온 넣기도 기다림
- 중복 키는 커서와 관계없이 지움. 막힌 파티션에 남은 이벤트가 30일 뒤에 다시 오면 새 이벤트로 저장됨
- `ontology`가 아직 배포되지 않았으면 30일 뒤부터 경보가 남. 읽지 않은 이벤트를 지우지 않으려는 동작이고, 오래 걸리면 마이그레이션으로 행을 뺌

확인한 시간(2026-12-23, PostgreSQL 18.7, macOS, 파티션 41개에 82만 행, 한 번 실행)

| 문장 | 시간 |
|---|---|
| `inbox_expired_partitions()`(지난 파티션 10개) | 72ms |
| `inbox_drop_partition()` 두 번(2만 행 지움 한 번, 거부 한 번) | 25ms |
| `inbox_delete_expired_keys()`(21만 행) | 497ms |

## 권한

역할 이름은 bot-loop/bot-deploy#24. [앞 계약의 권한](rt-inbox.md#표)에 더할 것

| 역할 | 권한 |
|---|---|
| 관문 | `inbox_duplicate`의 `SELECT`, `INSERT`, `UPDATE (count)` |
| 관문(`Clean`) | `inbox_expired_partitions()`, `inbox_drop_partition(date)`, `inbox_delete_expired_keys()`, `inbox_add_partition(date)`의 `EXECUTE`. 표 권한은 필요 없음 |
| 디스패처, ontology | `inbox_cursor`의 `SELECT`, `UPDATE (last_id)`. 상한 트리거가 [앞 계약](rt-inbox.md#표)의 `inbox` `SELECT`도 씀 |

## 안전장치별 테스트

| 안전장치 | 테스트 |
|---|---|
| 느린 커서보다 새 파티션 삭제 거부 | `TestClean_SlowCursorBlocks` |
| 커서 역행 거부 | `TestAdvance_RejectsBackward`, `TestAdvance_ConcurrentKeepsHighest` |
| 읽은 상한을 넘는 커서 거부 | `TestAdvance_RejectsBeyondRead` |
| 저장된 가장 큰 `id`를 넘는 `UPDATE` 거부 | `TestCursor_UpdateBeyondStoredIsRejected` |
| 늦게 커밋된 행을 커서가 건너뛰지 않음 | `TestCursor_LateCommitIsNotSkipped` |
| 확인과 삭제 사이에 커밋된 행을 지우지 않음 | `TestClean_KeepsRowCommittedWhileWaiting` |
| 30일 경계 | `TestClean_DropsOnlyExpiredPartitions`, `TestClean_ExpiredKeyIsStoredAgain` |
| 잠금 대기 1초, 막힌 파티션은 잠그지 않음 | `TestClean_DoesNotHoldUpPut` |
| 관문의 주기 호출 | `TestCleanInbox_EveryPeriod`, `TestRun_CleansInboxPeriodically` |
| 실패와 막힌 파티션의 로그 | `TestCleanInbox_FailureIsLoggedAndRetried`, `TestRun_CleansInboxPeriodically` |
| 멈춘 정리를 5분 뒤에 끊음 | `TestCleanInbox_StuckCleanTimesOut` |
| 정리하는 동안의 수신과 종료 | `TestRun_StuckCleanDoesNotHoldUpReceiving`, `TestCleanInbox_ShutdownIsNotAFailure` |
| 서비스 역할의 권한 | `TestRoles_LeastPrivilege` |

## 남은 것

- 관문 역할 `bot_runtime`에 `Clean`이 쓰는 함수의 `EXECUTE`를 주는 `GRANT`. bot-deploy
- 경보 로그를 담당자에게 보내는 연결. bot-loop/bot-deploy#26은 Postgres 지표만 다룸
