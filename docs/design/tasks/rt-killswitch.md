# 봇 비활성화 스위치와 예산 초과 차단

- 작업: `rt.killswitch.impl`(#46)
- 앞 계약: [워크플로 시작](rt-wfid.md), [하루 비용 상한](rt-budget.md), [예약 트리거](rt-schedule.md), [승인자 확인](rt-task.md)
- 코드: `dispatch/block.go`, `budget/autopause.go`, `migrations/0007_bot_block.sql`, `cmd/dispatcher/main.go`

## 범위 밖

| 항목 | 맡는 이슈 |
|---|---|
| 게시기가 게시하기 직전에 `CheckApproval` 부르기 | #28 |
| 승인된 쓰기를 실행하기 직전에 `CheckApproval` 부르기. 정책 승인 대상을 사람 승인으로 보내기 | #29 |
| Actions에서 도는 봇의 진행 중 실행 멈춤. Temporal에 실행이 없어 `cancel`이 닿지 않음 | #41 |
| 멈춤 알림. `budget_notice`의 `daily_cost` 행을 그대로 씀 | #28 |
| 역할의 `GRANT` | bot-deploy |

## 세 동작

서로 영향을 주지 않음. 셋 다 DB나 Temporal에 바로 쓰므로 배포와 재시작이 필요 없음

| 동작 | 명령 | 막는 자리 |
|---|---|---|
| 새 실행 차단 | `block -scope start` | 디스패처, 예약 실행, `Daily.Start` |
| 무승인 동작 권한 회수 | `block -scope unapproved` | `Blocks.CheckApproval`을 부르는 게시와 쓰기 |
| 진행 중 실행 취소 | `cancel` | Temporal의 실행 |

- 진행 중 실행을 끝까지 둘지 취소할지는 `block` 뒤에 `cancel`을 부르는지로 정함
- 정의의 `enabled: false`는 그대로 있음. 정의를 다시 읽은 뒤부터 이벤트를 나누지 않고, 바꾸려면 PR이 필요함

```sh
export DATABASE_URL=<접속 문자열>
go run ./cmd/dispatcher block   -bot doc-answer -scope start -by <누가> -reason <이유> -bots bots
go run ./cmd/dispatcher block   -bot '*' -scope unapproved -by <누가> -reason <이유> -bots bots
go run ./cmd/dispatcher unblock -bot doc-answer -scope start -by <누가>
go run ./cmd/dispatcher cancel  -bot doc-answer -by <누가> -reason <이유>
go run ./cmd/dispatcher blocks
```

- `'*'`는 모든 봇. `'*'`로 건 차단은 `'*'`로만 풀림
- `block`은 `-bots`에 정의가 없는 id를 거부함. 오타가 난 id를 막고 멈춘 것으로 알게 되는 일을 막음
- `unblock`은 풀 차단이 없으면 종료 코드 1. `cancel`은 취소를 요청한 실행 수를 로그에 남김
- 이 명령들 가운데 `cancel`에만 `TEMPORAL_ADDRESS`, `TEMPORAL_NAMESPACE`, `TEMPORAL_CODEC_KEYRING_FILE`이 필요함

## 기록

- `bot_block`의 행 하나가 차단 하나. 건 사람·시각·이유와 푼 사람·시각을 남기고 지우지 않음
- `bot_cancel`에 취소한 사람·시각·이유. 이 기록에 실패하면 취소하지 않음
- `-by`는 명령을 부른 사람이 적은 값이고 확인하지 않음
- 걸려 있는 조건은 DB 함수 `bot_block_active` 하나에 둠. 풀리지 않았고 `until`이 없거나 지나지 않은 행

## 새 실행 차단

- 디스패처가 작업마다 시작하기 직전에 목록을 다시 읽음. 한 페이지를 나누는 도중에 걸어도 다음 작업부터 막힘
- 막힌 작업은 `blocked` 로그(`task_id`, `bot_version`, `inbox_id`)를 남기고 버림. 커서는 넘어가고, 차단을 풀어도 다시 시작하지 않음. 커서를 붙들면 다른 봇까지 멈춤
- 예약은 Temporal이 시작하므로 `scheduled_task` 활동이 작업을 주지 않고 `bot_blocked`로 끝냄. 예약 자체는 남음
- `Daily.Start`가 `bot_blocked`로 거부하는 것: 차단하기 전에 시작돼 자리를 기다리던 실행, 확인과 차단이 엇갈린 실행, HTTP API를 쓰는 밖의 봇(422)
- 이미 센 실행의 재시도와 모델 호출은 막지 않음. 멈추려면 `cancel`

### 읽기 실패

- 목록을 읽지 못하거나 2초 안에 답이 없으면 마지막으로 읽은 목록을 그대로 씀. 멈춘 봇은 멈춰 있고 도는 봇은 계속 돎. 실패할 때마다 오류 로그
- 이전 목록이 없는 첫 읽기가 실패하면 `OpenBlocks`가 오류를 돌려줘 프로세스가 시작하지 않음
- 2초는 설계 값이고 측정값이 아님

## 무승인 동작 권한 회수

`Blocks.CheckApproval(ctx, botID, approvers)`

| 회수 | `approvers` | 결과 |
|---|---|---|
| 안 함 | 모든 값 | 통과 |
| 함 | 없음. 승인을 받지 않는 게시 포함 | `task.ErrNotApproved` |
| 함 | 정책 승인이 하나라도 있음 | `task.ErrHumanApproval`. `post_review_comment` 예외도 없음 |
| 함 | 사람 승인만 | 통과 |

- 회수하지 않은 봇이면 아무것도 확인하지 않음. 쓰기 제안은 `task.CheckApprovers`도 함께 부름

## 진행 중 실행 취소

- `<봇 id>:`로 시작하는 ID의 실행 중 워크플로에 취소를 요청함. 이벤트 실행과 예약 실행이 모두 들어감. `'*'`는 네임스페이스에서 실행 중인 전부
- Temporal의 목록은 방금 시작한 실행을 늦게 보여 줌. 1초 간격으로 다섯 번 다시 찾고, 그 사이 새로 시작한 실행도 취소함. 새 실행이 들어오지 않게 하려면 `block`을 먼저 부름
- 취소를 요청할 뿐 끝나기를 기다리지 않음. 활동은 다음 heartbeat에서 취소를 받음
- 하나를 취소하지 못해도 나머지를 계속하고, 마지막 차례까지 실패한 것이 있으면 종료 코드 1

## 하루 비용 상한 자동 멈춤

- `daily_cost`로 거부하면 같은 트랜잭션에서 `start` 차단을 검. 건 사람은 `budget`, `until`은 다음 UTC 자정
- 정산을 기다리는 예약을 빼고도 상한을 넘을 때만 멈춤. 예약은 가장 큰 비용이라, 겹친 호출의 예약만으로 멈추면 거의 쓰지 않은 봇이 하루를 쉼. 이때는 그 호출이나 실행만 거부됨
- 정산 전에 워커가 죽은 호출은 예약으로 남아 멈춤 판단에서 빠짐. 상한은 그대로 지킴
- 도는 실행은 멈추지 않음. 남은 돈으로 낼 수 있는 호출은 계속됨
- 정의의 상한을 올려도 멈춤은 남음. `unblock`으로 풀고, 상한에 다시 닿으면 다시 멈춤
- 나머지 상한(`daily_runs`, `usage_spike`)은 자동으로 멈추지 않음. 실행을 시작할 때마다 거부됨

## Go 인터페이스

```go
blocks, err := dispatch.OpenBlocks(ctx, databaseURL, log)

d := &dispatch.Dispatcher{Blocked: blocks.StartBlocked /* 나머지 필드 */}
s := schedule.New(c, schedule.Config{Blocked: blocks.StartBlocked /* 나머지 필드 */})
err = blocks.CheckApproval(ctx, botID, approvers) // 게시하거나 쓰기를 실행하기 직전
```

## 권한

| 역할 | 권한 |
|---|---|
| 디스패처, 게시기 | `bot_block`의 `SELECT` |
| 워커, 예산 API | `bot_block`의 `SELECT`, `INSERT`. 푸는 권한(`UPDATE`)은 주지 않음 |
| 운영자 명령 | `bot_block`의 `SELECT`, `INSERT`, `UPDATE (released_by, released_at)`. `bot_cancel`의 `INSERT`. Temporal의 실행 목록과 취소 |

## 안전장치별 테스트

| 안전장치 | 테스트 |
|---|---|
| 차단 뒤 새 실행 0건 | `TestBlock_DispatcherStartsNothing`, `TestBlock_WhileStartingPage`, `TestBlock_NoNewRunsUntilUnblocked`(통합) |
| 예약 실행 차단 | `TestTask_Blocked`(통합) |
| 큐에 있던 실행과 밖에서 도는 봇의 차단 | `TestBlock_StopsStart`(통합) |
| 읽기 실패 때 이전 상태 유지 | `TestBlock_ReadFailureKeepsLastList`, `TestBlock_HungReadKeepsLastList`, `TestBlock_RecordsWhoAndWhen`(통합) |
| 첫 읽기 실패면 시작하지 않음 | `TestBlock_OpenFails`(통합) |
| 권한 회수 뒤 무승인 게시와 정책 승인 거부 | `TestBlock_CheckApproval` |
| 진행 중 실행 취소 | `TestBlockCancel`, `TestBlockCancel_RunningWorkflows`(통합) |
| 누가 언제 했는지 기록 | `TestBlock_RecordsWhoAndWhen`, `TestBlockCancel_RunningWorkflows`(통합) |
| 다음 날까지 자동 멈춤 | `TestPause_DailyCostUntilNextDay`, `TestPause_Released`(통합), `TestPause_UntilNextUTCDay` |
| 정산 전 예약만으로 멈추지 않음 | `TestPause_Spent`, `TestPause_IgnoresOpenReservations`(통합) |
| 정의가 없는 봇의 차단 거부 | `TestOperate`(통합) |
