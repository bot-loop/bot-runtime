# 예약 트리거와 Temporal Schedule

- 작업: `rt.schedule.impl`(#31)
- 앞 계약: [봇 정의 bot.v1](rt-def-schema.md), [라우팅과 설정 파일](rt-route.md), [task.v1](rt-task.md), [워크로드 토큰](rt-wltoken.md), [Payload Codec](rt-codec.md)
- 코드: `schedule/schedule.go`(정의와 Schedule 맞추기), `schedule/task.go`(예약 실행의 작업), `dispatch/index.go`의 `Schedules`

## 범위 밖

| 항목 | 맡는 이슈 |
|---|---|
| 예약이 시작하는 워크플로. `Config.Workflow`로 이름을 받음 | #25, #26, #27 |
| 디스패처의 Temporal 권한 | bot-loop/bot-deploy#34 |

## 정의에서 Schedule로

| Schedule | 값 |
|---|---|
| ID, 워크플로 ID | `<bot_id>:schedule:<name>`. Temporal이 워크플로 ID 뒤에 `-<예약 시각>`을 붙임 |
| 시각 | `cron`을 해석한 달력 조건과 `timezone`. 달력의 설명에 `cron` 원문 |
| 워크플로 인자 | 없음. 이벤트 실행은 `task.v1`을 인자로 받고, 인자가 없으면 예약 실행 |
| 겹침 | `SKIP`. 앞 실행이 끝나지 않았으면 이번 실행을 건너뜀 |
| 따라잡기 시간 | `skip` 1분, `run_once` 365일 |
| 메모 | `bot-runtime-schedule`. 이 도구가 만들었다는 표시 |

- 꺼진 정의(`enabled: false`)의 예약은 지움
- `cron`은 `botdef lint`와 같은 해석기로 읽음. Temporal의 cron 문자열은 날짜와 요일을 함께 적으면 둘 다 맞는 날만 실행하지만([SDK 설명](https://github.com/temporalio/sdk-go/blob/v1.53.0/internal/schedule_client.go)) cron은 하나만 맞아도 실행함. `0 9 1 * 1`은 매월 1일과 매주 월요일

## 놓친 실행

Temporal 서버가 멈춰 예약 시각에 시작하지 못한 실행을 어떻게 할지 정의의 `missed_run`으로 고름

| 값 | 동작 |
|---|---|
| `skip` | 1분 넘게 늦은 실행은 시작하지 않음 |
| `run_once` | 놓친 실행 가운데 가장 이른 것 하나만 시작 |

- 1분은 설계 값이고 측정값이 아님. 0으로 두면 서버가 조금만 밀려도 정상 실행이 사라짐. Temporal의 하한은 10초
- `run_once`의 `received_at`은 놓친 첫 예약 시각. Temporal에는 마지막 것만 시작하는 정책이 없음
- 앞 실행이 아직 끝나지 않았으면 `run_once`도 따라잡지 않음
- 디스패처나 워커만 멈춘 경우는 놓친 실행이 아님. 서버가 시작한 실행이 워커를 기다림

매분 실행하는 예약 둘을 두고 개발 서버를 16:52:20부터 16:56:35까지 멈췄다 이은 결과(2026-12-23 UTC, Temporal 1.33.0, macOS, 한 번 실행). 예약이 시작한 워크플로는 바로 끝남

| 값 | 서버를 이은 직후 시작한 실행 | 버린 실행 |
|---|---|---|
| `skip` | 16:56 예약 하나 | 3 |
| `run_once` | 16:53 예약 하나 | 3 |

## 맞추는 규칙

`Scheduler.Sync(ctx, index)`가 예약마다 아래 순서로 처리

1. 이름이 같은 Schedule이 없으면 만듦
2. 있는데 메모 표시가 없으면 고치지 않고 `ErrNotManaged`
3. 정의와 다르면 고침. 화면에서 사람이 고친 값도 정의로 되돌림
4. 목록에서 메모 표시가 있고 정의에 없는 것을 지움

- `Sync`는 [`dispatcher run`](rt-wfid.md#dispatcher-run)이 시작할 때와 1분마다 부름
- 작업 큐는 `Config.TaskQueue`로 받은 [`Definition.Queue()`](rt-queues.md#이름-규칙). 오류거나 빈 이름이면 그 예약을 만들거나 고치지 않고 오류로 알림
- 표시는 메모의 키 이름만 봄. 값은 Payload Codec이 암호화하고 메모는 고칠 수 없어, 값을 읽으면 키를 교체한 뒤 지울 수 없게 됨
- 같으면 고치지 않음. 고치면 서버가 그 시각보다 앞선 실행을 버려([서버 코드](https://github.com/temporalio/temporal/blob/v1.33.0/service/worker/scheduler/workflow.go)의 `processTimeRange`) 따라잡을 실행이 사라짐
- 사람이 멈춘 예약(`Pause`)은 정의를 고쳐도 멈춘 채로 둠. 다시 켜는 일은 사람이 함
- 예약 하나가 실패해도 나머지를 계속하고 오류를 모아 돌려줌
- 목록은 만든 뒤 늦게 갱신됨. 만들고 바로 지운 정의의 Schedule은 다음 `Sync`가 지우므로 정의가 그대로여도 주기적으로 부름. 그 사이에 시작한 실행은 작업을 받지 못함

## 예약 실행의 작업

- 워크플로가 `schedule.Task`를 가장 먼저 부름. 활동 `scheduled_task`가 `dispatcher` 큐에서 `task.FromSchedule`로 작업을 만듦
- 활동은 인자를 받지 않음. 자기를 부른 실행의 시작 이벤트에서 `TemporalScheduledById`와 `TemporalScheduledStartTime`을 읽음. 워커가 다른 봇을 골라 작업을 받을 수 없음
- 자식 워크플로와 Continue-As-New로 이어진 실행은 거부(`not_scheduled`). 그 시작 값은 워커가 씀
- 새 실행이 [차단된 봇](rt-killswitch.md#새-실행-차단)이면 작업을 주지 않고 `bot_blocked`로 끝냄. `Config.Blocked`로 확인
- 정의에 없는 예약은 1시간(`dispatch.MaxWait`) 동안 다시 시도한 뒤 실패. 배포 중에는 다른 레플리카가 먼저 읽은 정의일 수 있음
- `deadline`은 실행이 시작된 시각 + 1시간 + 정의의 `timeout`. 예약 시각부터 세면 늦게 따라잡은 실행이 바로 만료됨
- 권한은 정의의 소유 팀. `trigger`가 `schedule`이고 `on_behalf_of`가 없으며, 토큰을 발급할 때(#29) 정의의 `owner`를 씀

## 이어 쓸 것

- [task.v1 워크플로](rt-task-workflow.md)는 인자가 없으면 `schedule.Task`로 작업을 받음
- #29: 실행 기록에서 예약 작업을 읽을 때 활동 이름과 함께 큐가 `schedule.TaskQueue`인지 확인. 워커도 같은 이름의 활동을 자기 큐에서 실행할 수 있음

## 앞 계약과 다른 점

| 계약 | 달라진 것 |
|---|---|
| rt-codec의 「예약의 인자를 새 키로 다시 씀」 | 인자가 없어 다시 쓸 것이 없음. 메모의 값은 옛 키로 남지만 읽지 않음 |

## 안전장치별 테스트

| 안전장치 | 테스트 |
|---|---|
| 이 도구가 만든 것만 지움 | `TestSync_AddChangeDelete` |
| 이 도구가 만든 것만 고침 | `TestSync_SameNameByOthers` |
| 정의와 같으면 고치지 않음 | `TestSync_AddChangeDelete` |
| 멈춘 예약을 켜지 않음 | `TestSync_KeepsPaused` |
| 큐를 정하지 못한 예약을 만들지 않음 | `TestBuild_Queue` |
| cron과 같은 시각 | `TestSync_SameTimesAsCron`, `TestCalendars` |
| Schedule이 시작한 실행에만 작업을 줌 | `TestTask_OnlyScheduled` |
| 기한을 시작한 때부터 셈 | `TestTask` |

## 남은 것

- 한 네임스페이스를 배포 둘이 함께 쓰면 서로의 예약을 지움. 배포마다 네임스페이스를 나눔
- 정의 버전이 다른 디스패처 둘이 함께 도는 동안에는 `Sync`마다 값이 바뀔 수 있음. 배포가 끝나면 멈춤
- 승인을 기다리는 실행이 끝나지 않으면 다음 예약을 계속 건너뜀. 승인 대기 상한은 #29
