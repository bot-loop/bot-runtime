# task.v1 워크플로

- 작업: `fu.bot-runtime.153`(#153)
- 앞 계약: [워크플로 시작](rt-wfid.md), [예약 실행](rt-schedule.md), [작업 큐](rt-queues.md), [Go 처리기](rt-handler.md), [선언형](rt-decl.md), [에이전트](rt-agent.md), [전용 워커](rt-uiqa.md), [자리](rt-slots.md), [예산](rt-budget.md), [게시](rt-publish.md), [실행 기록](rt-record.md), [Continue-As-New](rt-can.md), [페이로드 암호화](rt-codec.md)
- 코드: `workflow/task.go`, `cmd/worker/workflow.go`, `budget/begin.go`, `runrecord/merge.go`
- `#152`의 mTLS 접속은 병합된 상태로 봄. 새 프로세스도 `codec`의 `Dial`로 연결해 같은 설정을 씀

## 목표

- 디스패처와 예약이 시작한 `task.v1` 실행을 받아 봇의 `kind`에 맞는 활동을 부르는 워크플로 하나를 둠. 출력은 게시 활동에 넘기고 실행마다 기록 하나를 남김
- 이 워크플로를 받는 프로세스에는 모델 키와 게시 토큰을 넣지 않음

## 범위 밖

| 항목 | 맡는 이슈 |
|---|---|
| 제안 제출, 승인 신호, `publish.approved` 호출 | #29 |
| `body_ref` 본문 읽기. 그때까지 활동이 거부하고 실행은 실패로 기록됨 | #20 |
| 워커, 게시기 역할의 `GRANT` | #154 |
| 전용 워커(`external.run`)의 코드 | #40 |
| 모델 호출마다 하루·실행당 비용을 세는 `Daily.Call` 연결, 에이전트 활동의 자리(`Hold`) | 이슈 없음. [예산](rt-budget.md), [자리](rt-slots.md) 계약에 남음 |
| 새 프로세스의 배포 매니페스트, 현재 버전을 정하는 명령 | bot-deploy |

## 정한 것

| 항목 | 선택 | 이유 |
|---|---|---|
| 등록하는 프로세스 | `cmd/worker`를 `WORKER_MODE=workflow`로 띄운 별도 프로세스. 큐마다 하나 이상 | 활동 워커에 새 권한이 생기지 않음. `agent`와 `external-<id>` 큐는 활동 워커가 샌드박스 호스트나 다른 저장소에 있어 워크플로를 받을 곳이 따로 필요함 |
| 활동 워커 | 지금처럼 `DisableWorkflowWorker` | 모델을 부르는 프로세스가 게시를 요청하는 워크플로 코드를 돌리지 않음 |
| `kind`를 아는 방법 | 로컬 활동 `workflow.bot_kind`의 결과를 이력에 남김 | 워크플로 코드가 정의 파일을 읽으면 재생할 때 결과가 달라질 수 있음 |
| 하루 실행 수 | 활동을 부르기 전에 로컬 활동으로 `Daily.Start`를 부름 | 처리기와 전용 워커는 예산 표에 닿지 못함. 차단된 봇도 여기서 걸림 |
| 게시 | 출력 검사를 통과하면 `publish.output` 활동 하나 | 게시 토큰은 게시기에만 있음 |
| 기록 | 실행 전체를 `runrecord.Execute`로 감싸고 실패해도 앞 활동의 기록을 합침 | 지금은 함수가 오류를 돌려주면 함께 준 기록을 버림. 게시 실패 때 모델 단계와 토큰이 사라짐 |

README 「권한 경계」 표는 바꾸지 않음. 새 프로세스의 비밀값은 표의 공용 워커 행에 있는 예산 DB 계정뿐임

## 공개 인터페이스

### 워크플로

```go
// package workflow (import botworkflow ".../bot-runtime/workflow")

// Run은 task.v1 워크플로다. 예약이 시작하면 given이 nil이다.
func Run(ctx workflow.Context, given *task.Task, state State) error

// State는 Continue-As-New로 넘기는 값이다. 처음 실행에서는 비어 있다.
type State struct {
	Output *task.Output   `json:"output,omitempty"` // 봇의 활동이 끝났으면 있다
	Run    jsontext.Value `json:"run,omitzero"`     // 그 활동이 남긴 기록
}

// Definitions는 정의의 상위 디렉터리에서 봇의 kind를 읽는다.
type Definitions struct{ Dir string }

// Register는 Run을 dispatch.WorkflowType으로, kind를 읽는 로컬 활동을 workflow.bot_kind로 등록한다.
func (d Definitions) Register(w worker.Registry)
```

- 디스패처는 인자를 하나, 예약은 하나도 넘기지 않음. 서버를 거친 실행에서는 빠진 인자가 빈 값이 됨
- SDK의 `testsuite`는 인자 수가 다르면 panic. 단위 테스트는 `(*task.Task)(nil), State{}`처럼 둘을 모두 넘김

### 함께 바뀌는 패키지

```go
// package budget
const StartActivity = "budget.start_run"
func (d *Daily) Register(r worker.ActivityRegistry)                             // d.Start를 StartActivity로 등록
func Begin(ctx workflow.Context, botID, runID string, until time.Time) error    // 로컬 활동으로 부름

// package runrecord
func Attrs(a record.Span) jsontext.Value                       // 속성만 있는 기록
func Merge(parts ...jsontext.Value) (jsontext.Value, error)    // 활동 여럿의 기록을 하나로
```

- `Merge`는 빈 값을 건너뛰고 속성을 합치고 단계를 인자 순서로 이음. `record.DecodeRun`으로 읽어 정수를 유지함
- 두 기록이 같은 속성에 다른 값을 적었으면 오류. 어느 쪽도 고르지 않음
- `Execute`는 `runErr`가 있을 때 돌려받은 기록과 오류 details의 기록을 `Merge`함. 합치지 못하면 `run_record`로 끝나고 원래 오류가 원인으로 남음. 기록 쓰기가 실패한 때의 처리와 같음
- 로컬 활동 두 개는 시도 하나에 10초, 재시도 간격은 30초(`bot_kind`)와 15초(`start_run`) 이하

## 실행 순서

1. `given`이 `nil`이면 `schedule.Task`로 작업을 받음
2. 작업이 이 실행의 것인지 확인. 아니면 `task_mismatch`
3. `runrecord.Execute` 시작. 아래는 모두 그 안
4. `state.Output`이 있으면 8로 감
5. `workflow.bot_kind`로 `kind`를 읽음
6. `budget.Begin(ctx, t.BotID, t.TaskID, t.Deadline)`
7. `kind`의 활동을 부르고 결과를 `task.CheckOutput`으로 확인
8. `Signals.Continue`. 넘길 때가 아니면 그대로 이어짐
9. `reply_to`와 본문이 있으면 `publish.output`
10. 게시 결과를 기록에 더하고 끝남. `Execute`가 기록 하나를 씀

### 작업 확인

워크플로 ID는 암호화하지 않은 값이고 `task_id`는 암호문 안에 있음. 둘을 비교해 다른 실행의 암호문을 옮겨 넣은 입력을 거부함

| 실행 | 조건 |
|---|---|
| 이벤트(`event_ref.source`가 `schedule`이 아님) | 인자로 받은 작업이고 워크플로 ID가 `task_id`와 같음 |
| 예약의 첫 실행 | `schedule.Task`가 준 작업이고 워크플로 ID가 `<bot_id>:schedule:<event_ref.type>-`로 시작 |
| 예약이 이어진 실행 | 위와 같은 접두사이고 `ContinuedExecutionRunID`가 있음 |

- 이어진 실행이 아닌데 `state`에 값이 있으면 `task_mismatch`. 봇의 활동을 건너뛰고 게시하게 하는 입력임

- 예약은 접두사까지만 봄. `run_once`로 따라잡은 실행은 `received_at`이 놓친 첫 시각이라 ID 뒤의 시각과 다를 수 있음

### kind마다 부르는 활동

| `kind` | 활동 | 큐 | 부르는 방법 | 받는 값 |
|---|---|---|---|---|
| `handler` | `handler.run` | 워크플로와 같은 큐 | `handler.Options(t)` | `Output`, `Run`. `Proposals`가 있으면 `task_unsupported` |
| `declarative` | `declarative.run` | 워크플로와 같은 큐 | `declarative.Execute(ctx, t)` | `Output`, `Run` |
| `agent` | `agent.run` | `agent` | `agent.Options(t)` | `Output`. 기록 없음 |
| `external`(`runs_on: temporal`) | `external.run` | 워크플로와 같은 큐 | `budget.WithSlot` 안에서 [전용 워커 계약](rt-uiqa.md)의 옵션 | `output`, `run`(`jsontext.Value`) |
| 그 밖, `runs_on: github_actions` | 없음 | | | `task_unsupported` |

- 네 활동 모두 `ScheduleToCloseTimeout`을 `deadline`까지 남은 시간 + 2분으로 둠. 활동 워커가 없는 큐에서 실행이 끝없이 기다리지 않고 `temporal_timeout`으로 기록됨. 2분은 활동이 스스로 멈추고 정리하는 시간이고 측정값이 아님
- 선언형은 옵션이 `declarative.Execute` 안에 있어 그 함수에 넣음. 외부와 선언형은 자리를 얻은 뒤의 남은 시간으로 계산함
- `external.run`의 기록은 `Execute`가 작업의 값과 비교하고 기록 활동이 `Validate`로 검사함. 워크플로에서 같은 검사를 다시 하지 않음
- 처리기가 돌려준 제안은 #29 전까지 제출할 곳이 없음. 버리고 성공으로 끝내면 사람이 알 수 없어 실패로 남김. 출력도 게시하지 않음

### 정의를 읽는 규칙

- `workflow.bot_kind`는 부를 때마다 `botdef.Lint`로 읽고 봇 id만 봄. `bot_version`이 맞는지는 활동이 확인함(`handler_version`, `declarative_version`, `agent_version`)
- 정의에 봇이 없으면 다시 시도할 수 있는 `task_definition`. `ScheduleToCloseTimeout`은 5분과 `deadline`까지 남은 시간 중 짧은 쪽. 디스패처가 새 정의를 먼저 읽은 배포 중을 위한 값이고 측정값이 아님

### 게시

- `reply_to`가 없거나 본문이 공백뿐이면 활동을 부르지 않음
- `publish.Options()`에 `WaitForCancellation: true`와 `ScheduleToCloseTimeout` 1시간을 더함. 같은 옵션을 쓰는 `publish.approved`에도 적용됨
- `Receipt.Run`과 `bot.published_ref`(=`Receipt.Ref`)를 봇의 기록에 합침. `Ref`가 비면 속성을 넣지 않음. `bot.external_ref`는 승인된 리뷰의 id라는 뜻이 정해져 있어 쓰지 않음

## 오류 종류

워크플로가 새로 만드는 `ApplicationError`. `task_definition` 말고는 다시 시도하지 않음

| 종류 | 뜻 | 기록의 상태 |
|---|---|---|
| `task_mismatch` | 작업이 이 실행의 것이 아님 | 기록하지 않음. 믿을 수 없는 작업의 봇 이름으로 기록이 남음 |
| `task_definition` | 5분 안에 봇의 정의를 찾지 못함 | `failure` |
| `task_unsupported` | 부를 활동이 없는 `kind`, 제출할 수 없는 제안 | `failure` |
| `task_timeout` | 활동을 부르기 전에 `deadline`이 지남 | `timeout` |
| `task_output` | 출력이 `CheckOutput`에 걸림. 문구에 본문을 넣지 않음 | `failure` |

`handler_*`, `declarative_*`, `agent_*`, `external_*`, `slot_*`, `budget_exceeded`, `bot_blocked`, `publish_*`, `continue_state`, `run_record`는 원래 종류 그대로 나옴. 활동의 오류를 감싸지 않음

## 실패, 취소, 시간 초과

| 경우 | 게시 | 기록 | 실행 결과 |
|---|---|---|---|
| 봇의 활동 실패 | 안 함 | 1건. 오류 details의 기록을 포함 | 실패 |
| 출력 검사 실패 | 안 함 | 1건. 활동의 기록을 포함 | 실패 |
| 게시 실패 | 게시기가 정함. 결과를 모르면 다시 보내지 않음 | 1건. 봇의 활동이 남긴 단계와 속성을 포함 | 실패(`publish_*`) |
| 활동 중 취소 | 안 함 | 1건. `failure`, `bot.error_type`은 `canceled` | 취소 |
| 게시 요청 뒤 취소 | 게시기가 끝낸 결과를 따름 | 1건. 올라갔으면 `success`와 `bot.published_ref` | 올라갔으면 성공 |
| 게시 재시도를 기다리는 중 취소 | 안 함 | 1건. `canceled` | 취소 |
| 활동의 시간 상한 | 안 함 | 1건. `timeout` | 실패 |
| `schedule.Task` 실패, `task_mismatch`, 해석할 수 없는 인자 | 안 함 | 없음. 기록할 작업이 없음 | 실패. 대사가 불일치로 알림 |
| 강제 종료 | 안 함 | 없음 | 종료. [기록 계약](rt-record.md#대사)의 알려진 불일치 |

- 워크플로에는 실행 시간 상한과 재시도 정책을 두지 않음. 서버가 시간 초과로 끝내면 워크플로 코드가 돌지 않아 기록이 남지 않음. 대신 기다림마다 상한이 있음
- 게시기는 heartbeat를 보내지 않아 도는 게시에는 취소가 닿지 않음. `WaitForCancellation`이 없으면 올라간 글을 `canceled`로 기록함(시제품에서 재현)

## 권한과 프로세스

`WORKER_MODE`는 비우면 `activity`, 그 밖의 값은 `workflow`만 받음. 모르는 값이면 시작하지 않음

| `workflow`의 환경 변수 | 필수 | 뜻 |
|---|---|---|
| `TEMPORAL_*`, `BOTS_DIR`, `TEMPORAL_CODEC_KEYRING_FILE`, `WORKER_BUILD_ID`, `WORKER_METRICS_ADDRESS` | 활동 워커와 같음 | |
| `WORKER_TASK_QUEUE` | 예 | 정의에서 나온 큐. `record`, `publisher`, `dispatcher`는 거부 |
| `WORKER_DATABASE_PASSWORD_FILE`, `PG*` | 예 | 자리와 예산 표. 활동 워커와 같은 이름 |
| `WORKER_BUDGET_FILE` | 예 | `budget.ReadConfig`가 읽는 [예산 설정](rt-budget.md#설정-파일) |

- 등록하는 것: `Definitions.Register`, `budget.Slots.Register`, `budget.Daily.Register`
- `WORKER_ANTHROPIC_KEY_FILE`, `WORKER_TOOL_PROXY`, `AGENT_*`, 게시기의 토큰 변수가 하나라도 있으면 시작하지 않음. 배포가 비밀값 묶음을 잘못 붙인 것을 알림
- 옵션은 `dispatch.WorkerOptions(정의 전부, 큐, 빌드 id)`에 `LocalActivityWorkerOnly`, `WorkerStopTimeout` 10초
- 검사에 걸린 정의가 있으면 시작하지 않음
- Temporal 권한은 늘지 않음. 활동 워커와 같은 인증서 역할이 워크플로 작업의 폴링과 응답을 이미 가짐
- DB에서 만지는 것은 `slot` 표의 함수, `budget_day`, `budget_run`, `budget_call`, `budget_notice`, `bot_block`. #154가 워커 역할의 `GRANT`를 정할 때 이 목록을 씀. 활동 워커에는 예산 표의 권한이 필요하지 않음

## 버전 고정

- `dispatch.WorkerOptions`의 `Pinned`를 그대로 씀. 배포 이름은 큐 이름. 같은 큐의 워크플로 워커와 활동 워커는 같은 이미지와 `WORKER_BUILD_ID`로 띄움
- 시작한 실행은 끝까지 같은 빌드가 받아 `GetVersion` 분기를 두지 않음
- Continue-As-New로 이어진 실행도 같은 빌드에 남음([SDK `ContinueAsNewVersioningBehavior`](https://pkg.go.dev/go.temporal.io/sdk/workflow#ContinueAsNewVersioningBehavior))
- 배포 순서는 [작업 큐 계약](rt-queues.md#배포-중-실행-보호)과 같음. 두 워커를 모두 띄운 뒤에 현재 버전을 정함

## Continue-As-New

- 넘기는 자리는 봇의 활동이 끝난 뒤, 게시 전 한 곳. 여기서 넘기면 봇의 활동을 다시 부르지 않음
- 지금 이력은 성공한 실행이 25건, 자리를 1시간 기다린 실행이 약 1,500건(계산값)이라 서버가 제안하는 4,096건에 닿지 않음. #29의 승인 대기가 들어올 때 같은 `Signals`와 `State`를 씀
- 예약 실행이 이어지면 1에서 받은 작업을 인자로 넘기므로 `schedule.Task`를 다시 부르지 않음
- 넘기는 상태가 128KiB를 넘으면 `continue_state`로 실패하고 게시하지 않음. 본문이 40,000자까지라 한글 본문은 약 117KiB가 될 수 있음
- 이어진 실행의 기록은 마지막 실행의 시작 시각을 씀. 앞 실행의 단계 시각은 그 시작으로 옮겨짐

## 재생 테스트

- `workflow/testdata/history/`에 실제 서버에서 받은 이력 넷(`success`, `activity-failed`, `canceled`, `canceled-while-publishing`)을 JSON으로 둠
- 단위 테스트 `TestRun_ReplaysHistory`가 서버 없이 재생함. 활동을 부르는 순서나 종류를 바꾸면 실패함
- 재생기는 워크플로 ID를 `ReplayId`로 바꿔 넣어 작업 확인이 걸림. `ReplayWorkflowHistoryWithOptions`의 `OriginalExecution.ID`에 원래 ID를 넘겨야 함. `ReplayWorkflowHistoryFromJSONFile`에는 이 옵션이 없음
- 이력의 고정 큐(sticky queue) 이름에 워커의 호스트명이 들어감. 저장할 때 `sticky`로 바꾸고 클라이언트의 `Identity`는 `itest`로 정함. 바꾼 이력도 재생됨(시제품 확인)
- 이력은 `UPDATE_HISTORY=1`로 실행한 `TestTask_RecordsHistory`(통합)가 다시 씀. 평소에는 받은 이력을 바로 재생만 함
- 순서를 바꾸는 변경은 이력을 다시 만들어 함께 올림. 이전 빌드의 실행은 이전 워커가 끝내므로 옛 이력을 남기지 않음

## 중복 이벤트

| 겹 | 막는 것 |
|---|---|
| inbox의 `(출처, 중복 키)` | 출처의 재전송 |
| 워크플로 ID = `task_id`, `REJECT_DUPLICATE` | 디스패처가 같은 자리를 다시 읽음 |
| `publication`의 `output:<task_id>` | 게시 활동의 재시도, 보관 기간이 지난 뒤 다시 시작한 실행 |

워크플로가 따로 갖는 중복 상태는 없음

## 파일별 변경 목록

`fu.bot-runtime.153`의 수정 범위

| 파일 | 변경 |
|---|---|
| `workflow/task.go`(새 파일) | `Run`, `State`, `Definitions`, 오류 종류, `kind`별 호출 |
| `workflow/task_test.go`(새 파일) | 단위 테스트, 이력 재생 |
| `workflow/task_integration_test.go`(새 파일) | 서버, DB, 가짜 GitHub으로 inbox부터 게시까지. 패키지의 `TestMain`은 `workflow/integration_test.go`의 것을 씀 |
| `workflow/testdata/history/*.json`(새 파일) | 위 이력 넷 |
| `workflow/continue.go` | 패키지 설명에 이 문서 링크 |
| `budget/begin.go`, `budget/begin_test.go`(새 파일) | `StartActivity`, `Daily.Register`, `Begin` |
| `runrecord/merge.go`, `runrecord/merge_test.go`(새 파일) | `Merge`, `Attrs` |
| `runrecord/record.go`, `runrecord/record_test.go` | `Execute`가 실패한 실행의 두 기록을 합침. 지금 테스트의 기대값은 그대로이고 시제품에서 통과함 |
| `publish/check.go`, `publish/check_test.go` | `Options`의 `WaitForCancellation`과 1시간 상한, 그 테스트 |
| `worker/declarative/declarative.go`, `worker/declarative/declarative_test.go` | `Execute`의 `ScheduleToCloseTimeout` |
| `cmd/worker/main.go` | `WORKER_MODE`로 나눔. 파일 첫 주석과 `run`의 주석 |
| `cmd/worker/workflow.go`(새 파일) | 워크플로 워커의 설정, 옵션, 하루 상한을 읽는 함수 |
| `cmd/worker/main_test.go`, `cmd/worker/integration_test.go` | 새 모드의 테스트. 활동 워커의 기대값은 그대로 |
| `tests/e2e/e2e_test.go` | 테스트용 `runTask`를 지우고 큐마다 `WORKER_MODE=workflow`인 `worker` 프로세스와 게시기를 띄움. 아래 「통합 테스트의 구성」 |
| `README.md` | 구성 표의 `dispatch/`, `budget/`, `handler/`, `worker/agent/`, `worker/declarative/`, `workflow/`, `runrecord/`, `cmd/worker/`, `publish/` 행, 「워커」 절의 실행 방법과 환경 변수, 「확인한 것과 못 한 것」. 「권한 경계」 표는 그대로 |
| `docs/design/tasks/rt-task-workflow.md` | 「코드」 줄과 구현하며 달라진 값 |
| `docs/design/tasks/rt-record.md` | 범위 밖, 부르는 방법(합치기 규칙), e2e 설명, 남은 것 |
| `docs/design/tasks/rt-publish.md` | 범위 밖, 옵션, 일반 게시의 `bot.published_ref`, 남은 것의 앞 두 항목 |
| `docs/design/tasks/rt-handler.md`, `rt-decl.md`, `rt-agent.md`, `rt-uiqa.md`(같은 폴더) | 범위 밖과 남은 일에서 워크플로 항목을 이 문서 링크로 바꿈 |
| `docs/design/tasks/rt-queues.md` | 워크플로 워커를 띄우는 방법, `agent` 큐 절 |
| `docs/design/tasks/rt-wfid.md`, `rt-can.md`, `rt-schedule.md`, `rt-slots.md`, `rt-budget.md`, `rt-codec.md`(같은 폴더) | 워크플로가 없다고 적은 자리와 `Begin` 사용법 |

- 바꾸지 않는 것: `schema/`, `migrations/`, `dispatch/`, `schedule/`, `handler/`, `worker/agent/`, `cmd/publisher/`, `bots/`, `go.mod`, `.github/workflows/`. CI의 `go test -race ./...`와 `make itest`가 새 테스트를 실행함

### 겹치는 작업

| 이슈 | 겹치는 파일 | 나눔 |
|---|---|---|
| #156 | `worker/declarative/declarative.go` | #153이 먼저 `ScheduleToCloseTimeout`을 넣음. #156은 선언형과 에이전트의 `WaitForCancellation`, 디스패처와 게시기의 종료 대기와 지표를 맡음. `publish.Options`의 취소 대기는 #153 |
| #154 | 없음 | 마이그레이션과 `GRANT`는 #154. #153은 위 표 목록만 넘김 |
| #155 | `README.md`의 검증 목록 | #153 다음에 진행. 서로 다른 줄 |

## 통합 테스트의 구성

- 가짜 게시 서버: `publish.NewGitHub(token, client)`와 `NewSlack(token, client)`에 넘기는 `http.Client`의 `Transport`가 요청의 주소를 `httptest` 서버로 바꿈. 운영 코드에 주소를 바꾸는 설정을 더하지 않음
- `tests/e2e`의 활동 워커는 가짜 모델 때문에 테스트 프로세스 안에서 띄움. 워크플로 워커가 버전을 가지므로 활동 워커도 `dispatch.WorkerOptions`와 같은 빌드 id로 만들고 `DisableWorkflowWorker`를 켬
- 큐마다 두 워커가 폴링한 뒤 현재 버전을 정하고 디스패처를 시작함
- 정의를 바꿔 다시 띄울 때는 새 빌드 id를 씀
- `TestRecord_ReconcilesAndFollowsDefinitionVersion`이 기대하는 끝난 실행 5건과 대사 불일치 0건은 바꾸지 않음

## 안전장치별 테스트

테스트는 안전장치를 빼면 실패해야 함

| 완료 조건 | 테스트 |
|---|---|
| inbox에 넣은 이벤트가 디스패처, 워크플로, 활동을 지나 게시까지 이어짐 | `TestTask_EventToPost`(통합), `TestRecord_ReconcilesAndFollowsDefinitionVersion`(통합) |
| 성공, 활동 실패, 취소마다 실행 기록이 하나 남음 | `TestTask_OneRecordPerOutcome`(통합). 결과마다 루트 span이 정확히 하나인지 셈 |
| 워크플로 이력의 재생 테스트 | `TestRun_ReplaysHistory`, `TestTask_RecordsHistory`(통합) |
| 같은 이벤트를 두 번 넣어도 게시가 한 번 | `TestTask_DuplicateEventPostsOnce`(통합). 두 번 넣기, 커서를 되돌려 다시 읽기 두 경우 |

| 안전장치 | 테스트 |
|---|---|
| 다른 실행의 작업, 예약을 흉내 낸 인자 거부 | `TestRun_RejectsOtherTask` |
| `kind`마다 맞는 활동과 큐, 모르는 `kind`와 제안 거부 | `TestRun_CallsActivityByKind`, `TestRun_RejectsProposals` |
| 전용 워커의 `slot_lost` 뒤 자리를 다시 얻어 부름 | `TestRun_ExternalSlotLost` |
| 다른 작업의 출력은 게시하지 않고 기록은 남김 | `TestRun_RejectsOutput` |
| 활동 실패와 게시 전 취소 뒤에 게시하지 않음 | `TestRun_NoPostAfterFailure` |
| 게시 중 취소의 결과를 기다려 기록 | `TestTask_CancelWhilePublishing`(통합), `TestOptions_WaitsForPublish` |
| 처음 실행에 넘긴 `state` 거부 | `TestRun_RejectsOtherTask` |
| 게시가 실패해도 봇의 단계가 남음 | `TestRun_KeepsStepsWhenPublishFails`, `TestExecute_MergesFailedRun` |
| 기록의 충돌 거부, 정수 유지 | `TestMerge` |
| 하루 상한에 닿거나 차단된 봇은 활동을 부르지 않음 | `TestRun_StopsAtDailyLimit`, `TestBegin`, `TestTask_DailyLimit`(통합) |
| 활동 워커가 없으면 시간 초과로 끝나고 기록됨 | `TestRun_NoActivityWorker`, `TestExecute_ScheduleToClose` |
| 정의가 없으면 5분 뒤 실패 | `TestRun_MissingDefinition` |
| 본문이나 대상이 없으면 게시 활동을 부르지 않음 | `TestRun_NothingToPost` |
| 넘긴 뒤 봇의 활동을 다시 부르지 않음, 예약의 작업을 이어 씀 | `TestRun_ContinuesBeforePublish` |
| 이력 파일에 호스트명이 없음 | `TestRun_HistoryHasNoHost` |
| 워크플로 워커는 활동을 받지 않고 빌드에 고정됨 | `TestWorkflowOptions`, `TestRun_WorkflowMode`(통합) |
| 모델 키나 게시 토큰이 있으면, 모르는 모드와 큐이면 시작하지 않음 | `TestRun_WorkflowModeRejects` |
| 활동 워커가 워크플로를 받지 않음 | `TestHandlerWorker_Queue`, `TestAgentOptions`(지금 있음) |

## 검증 명령

```sh
gofmt -l .
go vet ./... && go vet -tags integration ./...
golangci-lint run ./... && golangci-lint run --build-tags integration ./...
go test -race ./...
go run ./cmd/botdef lint ./bots
make itest
```

## 시제품 확인

2026-12-27, macOS, `internal/testenv/run.sh`의 컨테이너(Temporal 1.33.0), 처리기 `pr-size`와 가짜 GitHub. 시제품 코드는 저장소에 없음

| 경우 | 결과 |
|---|---|
| 이벤트 하나를 두 번 넣음 | 실행 성공, 게시 1건, 기록 1건 |
| 처리기 panic | `handler_panic`, 게시 없음, 기록 1건. 처리기가 남긴 속성이 있음 |
| 처리기 실행 중 취소 | 10초 뒤 취소로 끝남. 게시 없음, 기록 1건 |
| 게시 요청 중 취소 | 게시기가 끝낼 때까지 기다려 성공, `bot.published_ref`가 기록됨 |
| 위에서 `WaitForCancellation`을 뺌 | 글은 올라가고 기록은 `canceled` |
| 429 뒤 재시도를 기다리는 중 취소 | 0.1초 안에 취소. 봇의 기록이 남음 |
| 네 이력의 재생 | 원래 ID를 넘기면 통과. 넘기지 않으면 `TMPRL1100` 비결정성 오류 |
| 게시 전에 넘긴 실행(SDK `testsuite`) | 이어진 실행이 처리기를 다시 부르지 않고 게시함. 예약 작업도 `schedule.Task` 없이 이어짐. 예약 예제에는 `reply_to`가 없어 게시는 없음 |

## 확인하지 못한 것

- 선언형, 에이전트, 전용 워커의 활동을 이 워크플로로 부른 실행. 시제품은 처리기만 씀. 구현 뒤 `tests/e2e`에서 선언형과 에이전트를 가짜 모델과 런처로 실행함. 전용 워커는 여전히 확인하지 못함
- 서버에서 일어난 Continue-As-New. 시제품은 SDK의 테스트 환경만 씀
- mTLS 서버와 운영 DB 역할로 띄운 워크플로 워커
- 실제 Slack과 GitHub으로의 게시, 운영 배포의 버전 교체
- 여기 적은 시간 상한(2분, 5분, 1시간)이 운영에 맞는지. 측정값이 아님
