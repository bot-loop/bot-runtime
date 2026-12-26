# 긴 실행의 Continue-As-New

- 작업: `rt.can.impl`(#21)
- 앞 계약: [큰 값의 참조](rt-claim.md), [실행 기록](rt-record.md), [워크플로 시작](rt-wfid.md)
- 근거: [ADR-0002](../../decisions/0002-공용-런타임.md)(긴 실행은 Continue-As-New), [Temporal의 Continue-As-New 문서](https://docs.temporal.io/design-patterns/continue-as-new)
- 코드: `workflow/continue.go`

## 범위 밖

| 항목 | 맡는 이슈 |
|---|---|
| `task.v1` 워크플로의 구현. 이 함수를 부를 곳 | #25, #26, #27 |
| 승인 신호를 보내고 받는 코드 | #29 |

## 넘기는 기준

아래 중 하나라도 맞으면 `Signals.Due`가 참

| 기준 | 값 | 비고 |
|---|---|---|
| 서버의 제안 | `GetContinueAsNewSuggested()` | 기본 설정의 서버는 4,096건에서 제안함 |
| 이벤트 수 | 10,000건(`MaxEvents`) | 서버의 경고는 10,240건, 강제 종료는 51,200건 |
| 히스토리 크기 | 10MiB(`MaxBytes`) | 서버의 경고도 10MiB, 강제 종료는 50MiB |

- 값은 워크플로 태스크가 시작할 때 서버가 이력에 적은 것이라 재생해도 같은 자리에서 넘김
- 서버의 제안이 먼저 오므로 나머지 둘은 제안을 끄거나 늦춘 서버의 대비

## 쓰는 법

```go
func run(ctx workflow.Context, t task.Task, s state) error {
	var signals botworkflow.Signals // import botworkflow ".../bot-runtime/workflow"
	botworkflow.OnSignal(ctx, &signals, "reply", func(ctx workflow.Context, r reply) { ... s를 고침 ... })
	for !s.Done {
		if err := signals.Continue(ctx, t, func() any { return s }); err != nil {
			return err
		}
		if err := workflow.Await(ctx, func() bool { return s.Done || signals.Due(ctx) }); err != nil {
			return err
		}
	}
	...
}
```

- 새 실행은 같은 워크플로 타입이고 인자는 `task.Task`와 상태 둘. 디스패처는 작업 하나만 넘기므로 첫 실행의 상태는 빈 값
- 예약이 시작한 워크플로는 인자가 없음. [`schedule.Task`](rt-schedule.md)는 이어진 실행을 거부하므로 넘겨받은 작업이 비어 있을 때만 부름
- [task.v1 워크플로](rt-task-workflow.md)는 봇의 활동이 끝난 뒤, 게시 전 한 곳에서 `Continue`를 부름
- `Continue`의 오류는 그대로 돌려줌. [`runrecord.Execute`](rt-record.md)는 이 오류를 보고 기록을 마지막 실행에 맡김
- 큐, 워크플로 태스크 시간, 검색 속성은 SDK가 이어 줌. 메모는 [쓰지 않음](rt-codec.md)

## 넘기는 순서

1. `Due`가 아니면 `nil`
2. 신호 처리기, 읽지 않은 신호, 업데이트 처리기가 모두 끝나기를 기다림
3. 취소된 실행이면 취소 오류. 취소 요청은 새 실행으로 넘어가지 않아, 넘기면 [`dispatcher cancel`](rt-killswitch.md)이 멈춘 실행이 다시 돎
4. `state`를 부르고 크기를 확인한 뒤 Continue-As-New

3과 4 사이에 다른 코드가 끼어들지 않음. 처리기가 고친 값이 모두 상태에 들어감

## 신호를 잃지 않는 방법

- `OnSignal`은 이름마다 온 순서대로 하나씩 처리기에 넘김. 처리기가 활동을 기다리는 동안에도 처리 중인 것으로 셈
- `ReceiveChannel.Receive`로 기다리지 않음. SDK가 신호를 기다리는 고루틴에 바로 넘기면 채널은 비어 보이고, 그 고루틴보다 먼저 도는 주 고루틴이 넘겨 버림. 채널 길이를 `Await`로 보다가 꺼냄
- 넘기는 태스크를 서버가 처리하기 직전에 온 신호는 서버가 그 태스크를 거절하고 신호를 넣어 다시 보냄. 다시 돈 워크플로가 2부터 기다림
- 서버가 넘긴 뒤에 온 신호는 워크플로 ID만 적어 보내면 새 실행이 받음. 보내는 쪽은 실행 ID를 적지 않음

### `OnSignal`로 받지 않는 신호

- 읽지 않은 채 남아 있으면 넘기지 않고 이 실행을 계속함. `Due`가 거짓이라 `Await`가 헛돌지 않고, 누가 읽으면 그때 넘김
- 아무도 읽지 않으면 히스토리가 계속 늘어 51,200건에서 서버가 실행을 끝냄. 이름을 잘못 적은 신호 하나로 바로 멈추거나 조용히 버리는 것보다 나은 쪽으로 정함
- `GetSignalChannel`로 바로 기다리는 코드가 이미 받아 간 신호는 알 수 없음. 넘길 수 있는 워크플로는 모든 신호를 `OnSignal`로 받음

### 쉬지 않고 오는 신호

- 처리기가 모두 끝난 순간이 있어야 넘김. 처리하는 속도보다 빠르게 계속 오면 넘기지 못함
- 통합 테스트에서 앞 묶음이 끝나는 대로 신호 넷씩 보냈을 때, 제안이 온 뒤 넘길 때까지 2,410건이 더 쌓인 실행이 있었음(macOS에서 한 번)

## 넘기는 상태

- 다음 실행에 필요한 값만 넣음. 도구 출력처럼 큰 값은 [`claim.Value`](rt-claim.md)로 넘김. 워크플로 ID가 같아 참조가 그대로 유효함
- JSON으로 128KiB(`MaxState`)를 넘으면 `continue_state`로 실패. 새 실행의 히스토리는 상태를 담은 채 시작하므로 이벤트 본문의 상한과 같게 둠
- 실행 기록에 넣을 값(`runrecord.Partial`)은 앞 실행의 것도 상태에 담아야 남음. 기록의 시작 시각은 마지막 실행의 것

## 안전장치별 테스트

| 안전장치 | 테스트 |
|---|---|
| 이벤트 2만 건을 넘는 실행이 세 번에 나뉘고 신호 2,400개를 순서대로 한 번씩 처리 | `TestContinueAsNew_KeepsStateAcrossTenThousandEvents` |
| 기준 셋의 직전과 도달, 넘기는 태스크에 함께 온 신호 | `TestContinueAsNew_Threshold` |
| 처리 중인 신호와 기다리는 중에 온 신호 | `TestContinueAsNew_WaitsForSignalHandlers` |
| 처리 중인 업데이트 | `TestContinueAsNew_WaitsForUpdateHandlers` |
| `OnSignal`로 받지 않는 신호가 있으면 넘기지 않음 | `TestContinueAsNew_StraySignal` |
| 취소가 먼저 | `TestContinueAsNew_CancelWins` |
| 취소된 뒤 정리하는 동안의 신호 | `TestContinueAsNew_SignalAfterCancel` |
| 상태의 상한 | `TestContinueAsNew_StateLimit` |
| 실제 서버에서 1만 건을 넘기며 신호와 업데이트를 섞어 보내고, 실행마다 히스토리를 재생 | `TestContinueAsNew_Server`(통합) |

시간 건너뛰기 환경은 히스토리를 세지 않아 이벤트 수를 테스트가 정함. 실제로 센 값은 통합 테스트가 봄
