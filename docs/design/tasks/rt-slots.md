# 봇별·전체 동시 실행 상한과 자리 회수

- 작업: `rt.conc.impl`(#22)
- 앞 계약: [봇 정의의 `budget`](rt-def-schema.md), [작업의 `deadline`](rt-route.md#작업에-넣는-값)
- 코드: `budget/slots.go`, `migrations/0004_slots.sql`, `migrations/0006_slot_renew.sql`

## 범위 밖

| 항목 | 맡는 이슈 |
|---|---|
| 선언형 실행기에 연결, 정의에서 상한 읽기 | #25([선언형](rt-decl.md#워크플로가-부르는-방법)) |
| [에이전트 활동](rt-agent.md)을 `Hold`로 감싸기. 지금은 `holder`를 받지 않아 [task.v1 워크플로](rt-task-workflow.md)가 자리 없이 부름 | 정해지지 않음 |
| 하루 실행 수, 토큰, 비용 상한 | #23([계약](rt-budget.md)) |
| Go가 아닌 워커(ui-qa)의 임대 갱신 | #40([계약](rt-uiqa.md#임대-갱신)) |
| 실행 수와 대기 수 대시보드 | #45 |
| 워커 역할의 `GRANT` | bot-deploy |

## 자리

- 실행 하나가 `slot` 표의 행 하나를 가짐. `running`이 참이면 자리를 가진 실행, 거짓이면 기다리는 실행
- 실행 수는 카운터 열에 따로 적지 않고 `running`인 행을 셈. 회수와 반납은 행 삭제 하나로 끝나고, 카운터와 실제 임대가 달라지는 경우가 없음
- `slot_acquire`가 한 번의 호출로 아래를 차례로 함
  1. 트랜잭션 잠금 `(1768841839, 3)`. 모든 봇의 자리 얻기가 한 줄로 섬. 전체 상한이 모든 봇에 걸침
  2. 임대가 끝난 행 삭제. 커밋 중인 갱신이 있으면 기다렸다가 다시 확인함
  3. 봇별 상한과 전체 상한 확인, 행 추가를 `INSERT` 한 문장으로 함
- 2와 3이 잠금 뒤의 커밋을 보려면 격리 수준이 PostgreSQL 기본값인 `READ COMMITTED`여야 함
- 상한은 물을 때마다 `OpenSlots`에 넘긴 함수로 읽음. 정의가 바뀌면 기다리는 실행에도 적용됨. 상한을 낮춰도 이미 도는 실행은 멈추지 않음

## 임대

| 값 | 크기 | 뜻 |
|---|---|---|
| 임대 | 60초 | 갱신이 없으면 이 시간 뒤에 회수 |
| 갱신 간격 | 15초 | `Hold`가 활동 안에서 `slot_renew`로 갱신하고 heartbeat를 보냄 |
| 실행 취소 | 마지막 갱신 45초 뒤 | DB에 닿지 못하면 임대가 끝나기 15초 전에 실행의 `ctx`를 취소 |
| `SlotHeartbeatTimeout` | 30초 | 워커가 죽으면 임대가 남은 동안 다른 워커가 같은 자리로 재시도 |

- 모두 설계 값이고 측정값이 아님
- 워커가 죽고 재시도도 없으면 임대가 끝난 뒤 다음으로 묻는 실행이 자리를 받음
- 같은 활동의 재시도는 자리 하나를 함께 씀. Temporal에만 닿지 못한 워커의 이전 시도가 살아 있으면 재시도와 겹칠 수 있음

## 대기

- `WithSlot`이 자리를 얻지 못하면 Temporal 타이머로 1초부터 두 배씩, 최대 15초 간격으로 다시 물음
- `startBy`(`deadline` − `timeout`)가 지나면 `slot_wait_timeout` 오류로 끝남. 실행 전에 이미 지난 작업도 같음
- 대기 허용 시간 `dispatch.MaxWait`는 1시간 그대로 둠. 한 시간을 기다리면 약 240번 묻고, 한 번에 히스토리 이벤트가 6개쯤이라 1,500개 정도. 경고 기준 10,240개보다 작음(계산값)
- 자리 얻기와 반납은 로컬 활동. 큐의 [동시 활동 수](rt-queues.md#동시-활동-상한)는 정의의 상한 합이라, 보통 활동이면 실행이 그 수를 다 쓴 동안 시작되지 못함
- 먼저 기다린 실행이 먼저 받는다는 보장은 없음. 자리가 빈 뒤 먼저 물은 실행이 받음
- 대기 수는 `Slots.Usage`가 봇마다 실행 수와 함께 돌려줌. 사라진 실행의 대기도 60초 뒤에 빠짐

## 워커에 연결하는 방법

```go
slots, err := budget.OpenSlots(ctx, databaseURL, limits) // limits: 봇 id → max_concurrency, max_total_concurrency
slots.Register(w) // 워크플로를 받는 워커

// 워크플로
startBy := t.Deadline.Add(-time.Duration(t.Budget.TimeoutSeconds) * time.Second)
err := budget.WithSlot(ctx, t.BotID, startBy, func(ctx workflow.Context, holder string) error {
	return workflow.ExecuteActivity(ctx, "run", holder, t).Get(ctx, &out)
})

// 활동
func (w *Worker) Run(ctx context.Context, holder string, t task.Task) (out task.Output, err error) {
	err = w.slots.Hold(ctx, holder, func(ctx context.Context) error {
		out, err = w.run(ctx, t)
		return err
	})
	return out, err
}
```

- 워크플로를 받는 워커와 활동을 받는 워커를 나눠도 둘 다 `slot` 표에 접속함. 앞쪽은 자리 얻기와 반납, 뒤쪽은 `Hold`의 갱신
- 활동 옵션의 `HeartbeatTimeout`은 `SlotHeartbeatTimeout`, 재시도의 `MaximumInterval`은 30초 이하. 재시도를 기다리는 동안에는 임대를 갱신하지 않음
- 자리를 잃으면 활동은 재시도 없이 끝나고 `WithSlot`이 다시 기다린 뒤 `run`을 처음부터 부름. 활동의 재시도 횟수도 처음부터 다시 셈. 횟수 상한은 없고 `startBy`까지만 반복함
- `run`은 `ctx`가 취소되면 15초 안에 끝나야 함. 더 걸리면 그 자리를 받은 실행과 겹침
- 상한을 찾는 함수는 정의에서 없어진 봇에 재시도하지 않는 `ApplicationError`를 돌려줌. 보통 오류는 `startBy`까지 다시 시도함

## 권한

[앞 계약의 권한](rt-dedupe.md#권한)에 더할 것

| 역할 | 권한 |
|---|---|
| 워커 | `slot`의 `SELECT`, `INSERT`, `UPDATE`, `DELETE`. `slot_renew`의 `EXECUTE` |
| 전용 워커 | `slot_renew`의 `EXECUTE` |

## 안전장치별 테스트

| 안전장치 | 테스트 |
|---|---|
| 봇별 상한, 전체 상한, 자리 얻기 잠금 | `TestSlot_1000ConcurrentStarts`(통합) |
| 임대 만료 회수 | `TestSlot_ExpiredLease`, `TestSlot_WorkerKilled`(통합) |
| 갱신 중인 자리의 회수 금지 | `TestSlot_RenewDuringReclaim`(통합) |
| 두 번 반납 무해 | `TestSlot_ReleaseTwice`(통합) |
| 다시 부른 자리 얻기 | `TestSlot_AcquireAgain`(통합) |
| 활동 수가 다 찬 워커에서의 대기 | `TestSlot_WaitsWhileActivitiesAreFull`(통합) |
| 임대 갱신과 heartbeat | `TestSlotHold_KeepsLease`, `TestSlot_WorkerKilled`(통합) |
| 자리를 잃으면 실행 취소 | `TestSlotHold_StopsWhenLost`(통합) |
| 시작할 시각이 지나면 포기 | `TestWithSlot_GivesUpAtStartBy` |
| 실패와 취소 때 반납 | `TestWithSlot_ReleasesOnFailureAndCancel` |
