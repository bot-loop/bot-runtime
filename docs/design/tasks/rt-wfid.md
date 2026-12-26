# 워크플로 시작과 중복 거부

- 작업: `rt.wfid.impl`(#17)
- 앞 계약: [inbox 읽기와 트리거 라우팅](rt-route.md), [소비자 커서](rt-dedupe.md#소비자-커서), [task.v1](rt-task.md), [Payload Codec](rt-codec.md)
- 코드: `dispatch/start.go`

## 범위 밖

| 항목 | 맡는 이슈 |
|---|---|
| `dispatcher`의 실행 명령, Temporal 연결 | 아래 「남은 것」 |
| 작업 큐 이름 | #18 |
| `task.v1` 워크플로의 구현 | #25, #26, #27 |
| 동시 실행·하루 상한 | #22, #23 |

## 시작 요청

| 옵션 | 값 |
|---|---|
| 워크플로 ID | `task_id` 그대로(`<bot_id>:<source>:<dedupe_key>`). ASCII 400자까지 |
| 워크플로 타입 | `task.v1`(`dispatch.WorkflowType`). 인자는 `task.Task` 하나 |
| 재사용 정책 | `REJECT_DUPLICATE`. 끝난 실행과 같은 ID를 거부 |
| 충돌 정책 | `FAIL`. 실행 중인 것과 같은 ID를 거부 |
| `WorkflowExecutionErrorWhenAlreadyStarted` | `true`. 기본값이면 SDK가 거부를 감추고 이전 실행을 돌려줘 로그에서 구분하지 못함 |

- 재시도 정책, cron, 실행 시간 상한은 넣지 않음. 앞의 둘은 [키 교체](rt-codec.md#키-교체) 때문이고, 시간은 워커가 작업의 `deadline`으로 판단
- 중복 거부는 Temporal이 끝난 실행을 보관하는 30일([ADR-0005](https://github.com/bot-loop/bot-deploy/tree/main/docs/decisions)) 동안만 동작함. 커서를 옮기지 못한 채 30일을 넘기면 다시 실행됨
- 이미 시작된 작업은 처음 실행의 `bot_version`으로 남음. 죽어 있는 동안 정의가 바뀌어도 다시 실행하지 않음

## 한 주기

1. `Cursor` → `Read`(20건) → `Route`
2. 작업을 차례로 시작. [차단된 봇](rt-killswitch.md#새-실행-차단)의 작업은 버리고, 이미 시작됨 오류는 성공으로 봄
3. 모두 시작했으면 `Advance(Page)` → `Result.Log`

- 어디서 죽어도 다음 주기가 같은 페이지를 다시 읽음. 이미 시작한 작업은 2에서 거부되고 나머지만 시작됨
- 실패를 다시 시도할 때도 1부터 함. 되살아난 프로세스와 같은 경로라 따로 다루는 상태가 없고, 기다리는 동안 바뀐 정의도 반영됨
- 새 이벤트가 없으면 1초 뒤 다시 읽고 커서를 쓰지 않음

| 상황 | 동작 |
|---|---|
| 이미 시작됨 | `already_started` 로그. 다음 작업으로 |
| 그 밖의 시작 오류(연결 실패, 10초 초과, 권한, 없는 네임스페이스), 큐 이름을 찾지 못함 | 커서를 두고 대기. 뒤 작업도 시작하지 않음 |
| 커서 읽기, inbox 읽기, 커서 옮기기 실패 | 같음 |
| `ErrCursorBackward` | 다른 프로세스가 먼저 옮긴 것. 기다리지 않고 다시 읽음. 이 페이지의 `Result.Log`는 부르지 않음 |
| `Route` 오류 | `Run`이 오류를 돌려줌. 이벤트와 관계없는 바이너리 결함 |

- 대기는 1초부터 두 배씩 1분까지. 한 주기가 성공하면 1초로 돌아감. 모두 설계 값이고 측정값이 아님
- 시작 오류를 종류로 나눠 건너뛰지 않음. 작업은 이미 `task.v1` 검사와 128KiB 상한을 거쳐 이벤트 하나 때문에 거부될 값이 없고, 남는 것은 설정 오류라 건너뛰면 모든 이벤트를 잃음
- 프로세스를 여럿 띄워도 됨. 같은 페이지를 함께 읽어도 실행은 한 번이고 커서는 앞으로만 감

## Go 인터페이스

```go
type Dispatcher struct {
	Index    func() *Index                                // 페이지마다 부른다
	Queue    func(botID string) (string, error)           // Index와 같은 고루틴에서 부른다
	Inbox    store                                        // *inbox.Store
	Temporal starter                                      // client.Client
	Blocked  func(ctx context.Context, botID string) bool // (*Blocks).StartBlocked. 작업마다 시작하기 직전에 부른다
	Log      *slog.Logger
}

func (d *Dispatcher) Run(ctx context.Context) error
```

- `Index`는 필요하면 `Definitions.Reload`를 부르고 지금의 색인을 돌려주는 함수. 주기는 부르는 쪽이 정함
- `Queue`는 봇의 작업 큐 이름([계약](rt-queues.md)). 지금 색인의 `Index.Queue`로 찾아야 같은 페이지의 정의와 맞음
- `ctx`가 끝나면 `Run`은 nil. 보내던 시작 요청이 서버에 닿았는지 몰라도 다음 실행에서 거부되므로 기다리지 않음

## 로그

| 로그 | 뜻 | 필드 |
|---|---|---|
| `started` | 새로 시작함 | `task_id`, `bot_version`, `inbox_id` |
| `already_started` | 전에 시작한 작업. 재시작, 재시도, 여러 프로세스에서 나옴 | 같음. `bot_version`은 지금 정의의 값 |
| `blocked`(`WARN`) | 새 실행이 차단된 봇이라 버림 | 같음 |
| `커서를 두고 다시 시도함`(`ERROR`) | 위 표의 대기 | `error`, `wait` |

## 안전장치별 테스트

| 안전장치 | 테스트 |
|---|---|
| Reject Duplicate 정책 | `TestRestart_StartsEachTaskOnce`의 실행이 끝난 경우(통합), `TestDispatcher_StartOptions` |
| Fail 정책 | `TestDispatcher_StartOptions`, 새 실행으로 바꾸는 정책이면 `TestRestart_StartsEachTaskOnce`의 실행 중인 경우(통합) |
| 시작 성공 전 커서 이동 금지 | `TestRestart_StartsEachTaskOnce`의 나누는 도중 죽는 경우(통합), `TestDispatcher_HoldsCursorAndBacksOff` |
| 이미 시작됨을 성공으로 봄 | `TestDispatcher_AlreadyStartedMovesCursor`, `TestRestart_StartsEachTaskOnce`(통합) |
| Temporal이 없을 때의 대기 | `TestDispatcher_WaitsWhileTemporalIsDown`(통합), `TestDispatcher_HoldsCursorAndBacksOff` |
| 큐 이름을 찾지 못함 | `TestDispatcher_UnknownQueueHoldsCursor` |
| 응답 없는 시작 요청 | `TestDispatcher_HungStartTimesOut` |
| 여러 프로세스 | `TestDispatcher_TwoProcessesShareCursor`(통합), `TestDispatcher_CursorMovedByAnother` |

- `TestRestart_StartsEachTaskOnce`는 디스패처를 별도 프로세스로 띄워 `SIGKILL`로 죽임

## 남은 것

- `cmd/dispatcher`의 실행 명령. Temporal에 평문을 남기지 않으려면 `codec.Dial`(#19)로 연결해야 하고 큐 이름(#18)이 필요함. 둘 다 병합된 뒤 `Dispatcher.Run`에 연결
- `already_started`와 대기 시간을 지표로 내보내는 일
