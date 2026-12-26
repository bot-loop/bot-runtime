# Go 처리기 등록과 실행

- 작업: `rt.handler.impl`(#26)
- 앞 계약: [봇 정의 bot.v1](rt-def-schema.md), [작업 메시지 task.v1과 output.v1](rt-task.md), [트리거 라우팅](rt-route.md), [작업 큐](rt-queues.md)
- 코드: `handler/handler.go`(인터페이스와 활동), `handler/example/`(예제), `cmd/worker/`(처리기 목록과 워커)

## 범위 밖

| 항목 | 맡는 이슈 |
|---|---|
| 활동을 부르는 워크플로 | 아래 「남은 것」 |
| `body_ref`로 넘긴 본문 읽기 | #20 |
| 동시 실행·하루 상한 | #22, #23 |
| 처리기가 쓸 모델·도구 클라이언트 | 정해지지 않음. 선언형(#25)의 `model/`과 `guardproxy/`를 쓸 수 있음 |
| 출력 게시 | #28 |
| 제안을 정의의 `actions`와 대조하고 제출 | #29 |
| `record.Run` 기록 | [실행 기록](rt-record.md) |

## 인터페이스

```go
type Handler interface {
	Handle(ctx context.Context, t task.Task) (task.Output, []ProposedAction, error)
}

type ProposedAction struct {
	Action       string         // 액션 유형 id
	Params       map[string]any
	Reason       string
	EvidenceRefs []string
}
```

- 게시·변경 토큰을 받는 인자가 없음. 글은 출력으로, 변경은 제안으로만 냄
- 출력은 `t.NewOutput`으로 만듦. 게시 대상과 표시는 여기서 정해짐
- 실행 중에 읽은 도구의 결과는 `Result.ReadOrigins`에 `task.ToolOrigin(<도구 이름>)`으로 적음. 런타임은 처리기가 무엇을 읽었는지 알 수 없음
- `ctx`가 끝나면 돌아와야 함. 무시하는 처리기는 `timeout`이 지나도 1분 뒤 서버의 상한까지 자리를 차지함
- 같은 작업으로 두 번 이상 불릴 수 있음. 바깥에 남기는 일은 `t.TaskID`로 중복을 막음
- 봇 고유 속성은 `runrecord.Set(ctx, ...)`으로 [실행 기록](rt-record.md#활동이-남기는-값)에 더함. 결과의 `run`이나 오류의 details로 나감
- 처리기가 따로 띄운 고루틴의 패닉은 활동이 잡지 못하고 워커 프로세스가 끝남
- `ProposedAction`의 네 필드는 #29가 정한 것. bot-record의 `record.ProposedAction`은 `params`가 없어 액션을 실행할 값을 담지 못함

## 처리기를 더하는 순서

1. `Handler`를 구현한 패키지를 만듦. 본보기는 `handler/example`
2. `cmd/worker/handlers.go`의 `handlers`에 `entry` 이름으로 한 줄을 더함
3. 정의를 `kind: handler`, `entry: <이름>`으로 등록

- 이름이 겹치면 컴파일되지 않음
- 켜진 정의의 `entry`가 `handlers`에 없으면 워커가 시작하지 않음. `TestHandlers_CoverDefinitions`가 `bots/`를 같은 코드로 읽어 병합 전에 CI에서 실패함
- 꺼진 정의는 확인하지 않음. 처리기보다 정의를 먼저 등록해 둘 수 있음

## 워크플로가 부르는 방법

```go
ctx = workflow.WithActivityOptions(ctx, handler.Options(t))
err := workflow.ExecuteActivity(ctx, handler.ActivityName, t).Get(ctx, &result) // t는 task.Task, result는 handler.Result
```

- 큐를 정하지 않아 워크플로의 큐에서 실행됨
- `StartToCloseTimeout`은 `budget.timeout_seconds` + 1분, heartbeat 상한 30초, 최대 3회 시도
- `Result.Proposals`는 정의의 `actions`와 대조하지 않은 값. #29가 대조한 뒤에 제출
- 처리기가 도는 동안 활동이 10초마다 heartbeat를 보냄. 워커가 죽으면 30초 뒤 다른 워커가 받고, 워크플로의 취소가 처리기의 `ctx`에 닿음

## 워커 설정

`cmd/worker`는 큐 하나를 받고, 큐 이름이 받을 활동을 정함

| `WORKER_TASK_QUEUE` | 워커 | 더 필요한 설정 |
|---|---|---|
| `agent` | [에이전트 워커](rt-agent.md#워커-설정) | `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`, `AGENT_*` |
| `kind: handler`나 `declarative` 정의가 쓰는 큐(`core`, `domain-<owner>`) | 처리기와 선언형 워커 | 켜진 선언형 정의가 있으면 [선언형 워커 설정](rt-decl.md#워커-설정) |
| 그 밖의 이름, 빈 값 | 시작하지 않음 | |

- 공통 필수 변수: `TEMPORAL_ADDRESS`, `TEMPORAL_NAMESPACE`, `WORKER_TASK_QUEUE`, `BOTS_DIR`, `TEMPORAL_CODEC_KEYRING_FILE`. `record`가 아닌 큐는 `WORKER_BUILD_ID`도 필수. `WORKER_METRICS_ADDRESS`는 선택
- 한 프로세스에서 에이전트와 나머지를 함께 띄우지 않음. 함께 띄우면 처리기 호스트에도 bot-guard 런처와 정책이 필요하고, 샌드박스 호스트에서 처리기가 실행됨
- 고르는 변수를 따로 두지 않음. 큐가 이미 `kind`로 나뉘어 있어([이름 규칙](rt-queues.md#이름-규칙)) 변수가 둘이면 서로 어긋난 조합이 생김
- `external-<id>` 큐는 봇 저장소의 워커가 받음. 처리기 워커가 받으면 모르는 활동이라며 실패시키므로 거부함
- 꺼진 정의의 큐도 받음. 정의를 켜기 전에 워커를 띄워 둘 수 있음
- 동시 활동 상한은 그 큐를 쓰는 처리기와 선언형 정의의 `budget.max_concurrency` 합. 이 워커가 받지 않는 `kind`는 더하지 않음

## 실행 순서

1. `bot_id`와 `bot_version`이 시작할 때 읽은 정의와 같은지 확인
2. `body_ref`가 있거나 `deadline`이 지났으면 처리기를 부르지 않고 실패
3. 정의의 `timeout`과 `deadline`까지 남은 시간 중 짧은 쪽을 상한으로 처리기를 부름
4. 출력이 이 작업의 것이고(`task.CheckOutput`) `output.v1`에 맞는지 확인. 처리기는 작업의 사본을 받으므로 게시 대상을 고쳐도 이 비교를 통과하지 못함

## 오류

| 종류 | 뜻 | 재시도 |
|---|---|---|
| `handler_version` | 이 워커에 없는 봇이나 버전. 배포 중이면 다른 워커가 받음 | 2분 뒤 |
| `handler_task` | `body_ref` 본문 | 안 함 |
| `handler_timeout` | `timeout`이나 `deadline`을 넘김. 늦게 나온 출력도 버림 | 안 함 |
| `handler_panic` | 처리기의 패닉. 위치는 워커 로그에 남음 | 안 함 |
| `handler_error` | 처리기가 돌려준 오류 | 함 |
| `handler_output` | 다른 대상, 지워진 표시, `output.v1` 위반 | 안 함 |

- 패닉을 SDK에 맡기면 재시도 정책에 따라 같은 버그를 다시 실행함
- 오류 문구는 Temporal 이력에 남음. `data_scope: customer`인 실행은 패닉 값과 오류 문구 대신 종류만 이력과 로그에 남김
- `bot.execution_status`로 바꿀 때 `handler_timeout`은 `timeout`, 나머지는 `failure`([실행 기록](rt-record.md#속성))

## 예제 봇

- `handler/example/bots/pr-size`: `pull_request.opened`를 받아 그 PR에 바뀐 파일과 줄 수를 적음
- 처리기 `pr-size`는 운영 바이너리에도 들어 있음. 정의가 `bots/`에 없어 실행되지 않고, 배포 확인 환경에서 정의를 넣으면 실행됨
- `examples/bots/deploy-verify`에는 처리기를 붙이지 않음. 배포를 확인하지 않는 예제가 같은 이름으로 등록되면 `bots/deploy-verify`를 켰을 때 확인한 것처럼 끝남. 실제 처리기는 #38

## 안전장치별 테스트

| 안전장치 | 테스트 |
|---|---|
| 등록되지 않은 처리기 거부 | `TestNew_UnregisteredHandler`, `TestHandlers_CoverDefinitions`(정의와 목록의 대조) |
| 모르는 봇·버전 거부 | `TestRun_UnknownBot` |
| 패닉을 실행 실패로 남기고 다시 시도하지 않음 | `TestRun_Failures`, `TestOptions`, `TestPanic_FailsRunOnce`(통합) |
| 시간 상한 | `TestRun_Timeout`, `TestRun_Failures`, `TestOptions`(서버의 상한이 더 긺) |
| 출력 대조와 스키마 검사 | `TestRun_Failures` |
| `customer` 실행의 값을 남기지 않음 | `TestRun_CustomerDetailIsNotRecorded` |
| 취소가 처리기에 닿음 | `TestRun_Heartbeats`, `TestCancel_ReachesHandler`(통합) |
| 취소한 워크플로가 처리기가 끝나기를 기다림 | `TestOptions` |
| 큐로 워커 고르기, 고른 워커의 설정만 요구 | `TestRun_MissingSettings`, `TestRun_PicksWorkerByQueue`(통합) |
| 처리기나 선언형 정의가 쓰지 않는 큐 거부, 동시 활동 상한 | `TestHandlerWorker_Queue`, `TestRegisterDeclarative_Settings` |
| 관문 이벤트로 예제 봇 실행 | `TestExampleBot_FromGatewayEvent`(통합) |

## 남은 것

- 도구를 부르는 처리기가 `ReadOrigins`를 빠뜨리는 것을 막지 못함. 처리기가 [선언형](rt-decl.md)처럼 도구를 부르는 자리에서 출처를 남기면 막을 수 있음
- 정의를 시작할 때만 읽음. 정의가 바뀌면 워커를 다시 띄워야 함. 디스패처가 새 정의를 먼저 읽으면 그 사이의 작업은 2분 간격으로 세 번까지 기다림
- `task.v1` 워크플로. [워크플로 시작](rt-wfid.md)은 병합됐고 `kind`에 맞는 활동을 부르는 워크플로 코드가 없음
- 현재 버전 정하기. 워커는 빌드 id를 가진 버전으로 폴링하고, 배포가 그 버전을 현재 버전으로 정하기 전에는 작업을 받지 못함([배포 중 실행 보호](rt-queues.md#배포-중-실행-보호))
