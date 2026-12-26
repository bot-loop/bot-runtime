# 작업 큐 이름과 워커 설정

- 작업: `rt.queues.impl`(#18)
- 앞 계약: [봇 정의 bot.v1](rt-def-schema.md), [라우팅](rt-route.md), [공용 런타임](../../decisions/0002-공용-런타임.md)
- 코드: `botdef/queue.go`(이름 규칙, 큐별 상한), `dispatch/queue.go`(봇의 큐, 워커 설정)

## 이름 규칙

`Definition.Queue()`가 정의에서 계산함. 정의와 설정 파일에는 큐 이름을 적는 필드가 없음

| 정의 | 큐 |
|---|---|
| `kind: agent` | `agent` |
| `kind: external`, `runs_on: temporal` | `external-<id>` |
| `kind: external`, `runs_on: github_actions` | 없음. Temporal에서 작업을 받지 않음 |
| `kind: declarative`나 `handler`, `tier: core` | `core` |
| `kind: declarative`나 `handler`, `tier: domain` | `domain-<owner>` |

- `agent`는 등급과 팀보다 먼저 봄. bot-guard 런처가 있는 호스트만 실행할 수 있음
- `owner`를 바꾸면 큐도 바뀜. 이미 시작한 실행은 이전 큐에 남으므로 이전 큐의 워커를 실행이 끝날 때까지 둠
- 규칙에 없는 `tier`, `kind`, `runs_on`은 오류. `botdef lint`는 `queue` 규칙으로 보고함
  - 지금 스키마의 값은 모두 규칙에 있음. 스키마에 값을 더하고 규칙을 빠뜨리면 `TestQueue_CoversSchema`가 실패

## 쓰는 방법

디스패처(#17)는 라우팅에 쓴 색인에서 큐를 찾음

```go
queue, err := index.Queue(t.BotID) // 꺼진 정의, 없는 정의, GitHub Actions 봇이면 오류
```

워커는 자기가 받을 큐 이름을 배포 설정으로 받아 정의와 대조함

```go
defs, invalid, err := botdef.Lint(botsDir)
options, err := dispatch.WorkerOptions(defs, queue, buildID)
w := worker.New(c, queue, options)
```

- 정의에서 나오지 않는 이름과 빈 빌드 id는 오류. Temporal은 없는 큐도 만들어 주므로 오타가 난 워커는 오류 없이 작업을 하나도 받지 못함
- 프로세스 하나가 큐 여럿을 받을 때는 큐마다 `worker.New`를 부름. 동시 활동 자리가 큐마다 따로라 한 큐가 가득 차도 다른 큐가 실행됨
- `external-<id>` 큐의 활동 워커는 봇 저장소에 있음([계약](rt-uiqa.md)). 워크플로는 Go 워커가 받음. 같은 이름과 배포 이름을 씀

### `agent` 큐

- 디스패처는 에이전트형 봇의 워크플로도 `agent` 큐로 시작함
- 샌드박스 호스트는 활동만(`DisableWorkflowWorker`), 공용 워커는 워크플로만(`LocalActivityWorkerOnly`) 받도록 나눌 수 있음. 같은 이름의 큐라도 Temporal이 워크플로 작업과 활동 작업을 따로 나눠 줌
- 워크플로만 받는 워커가 없으면 에이전트형 봇의 실행이 시작되지 않음. 그 워커는 `WORKER_MODE=workflow`와 `WORKER_TASK_QUEUE=agent`로 띄운 `cmd/worker`임([task.v1 워크플로](rt-task-workflow.md)). 다른 큐도 같은 방법으로 큐마다 띄움

## 동시 활동 상한

- 워커 프로세스 하나의 상한은 그 큐를 쓰는 정의의 `budget.max_concurrency` 합. 봇별 상한이 지켜지면 봇마다 자기 상한까지 써도 같은 큐의 다른 봇 자리가 남음
  - 봇별 상한은 [실행 자리](rt-slots.md)가 지킴. 자리를 얻지 않는 활동은 자기 큐의 활동 수를 모두 쓸 수 있음. 다른 큐에는 영향이 없음
- 꺼진 정의도 합에 넣음. 정의를 켤 때 워커를 다시 띄우지 않아도 됨. `botdef lint`의 전체 합과 같은 기준
- 레플리카가 여럿이면 큐 전체의 상한은 이 값 × 레플리카 수
- 호스트 메모리로 더 낮춰야 하는 워커는 받은 설정의 `MaxConcurrentActivityExecutionSize`를 낮춤

## 큐 대기 시간

SDK가 내는 지표를 그대로 씀. 태그 `task_queue`로 큐를 나눔

| 지표 | 뜻 |
|---|---|
| `temporal_activity_schedule_to_start_latency` | 활동이 큐에 들어간 때부터 워커가 받을 때까지 |
| `temporal_workflow_task_schedule_to_start_latency` | 워크플로 작업의 같은 시간 |

- `cmd/worker`, `dispatcher run`, `cmd/publisher`가 각각 `WORKER_METRICS_ADDRESS`, `DISPATCHER_METRICS_ADDRESS`, `PUBLISHER_METRICS_ADDRESS`(기본 `0.0.0.0:9090`)의 `/metrics`에 Prometheus 형식으로 냄. 이름은 끝에 `_seconds`가 붙고 큐 이름의 `-`는 그대로 둠. 형식은 bot-deploy `docs/design/temporal.md`의 「워커가 맞출 것」을 따름
- 지표에는 인증이 없음. 라벨에 네임스페이스, 큐, 워크플로와 활동의 종류가 있고 작업 본문은 없음. 접속은 배포의 네트워크 정책이 막음
- 워커가 하나도 없는 큐에서는 기록되지 않음. 서버의 큐별 백로그 경보(bot-deploy#36)로 봄

## 배포 중 실행 보호

Temporal Worker Versioning을 씀

| 값 | 내용 |
|---|---|
| 배포 이름 | 큐 이름. 큐마다 따로 배포함 |
| 빌드 id | 워커 이미지를 만든 커밋. 배포가 `WORKER_BUILD_ID`로 넣음. 비면 워커가 시작하지 않음 |
| 기본 동작 | `Pinned`. 시작한 실행은 끝까지 같은 빌드 id의 워커가 받음 |

배포 순서(bot-deploy가 맡음)

1. 새 빌드 id의 워커를 띄움. 이전 워커는 그대로 둠
2. 새 빌드 id를 현재 버전으로 정함

   ```sh
   temporal worker deployment set-current-version --deployment-name <큐> --build-id <빌드 id>
   ```

3. 이전 버전의 실행이 모두 끝나면(`drained`) 이전 워커를 멈춤

Temporal 개발 서버(서버 1.32.3)에서 순서를 어겨 본 결과

| 경우 | 결과 |
|---|---|
| 현재 버전을 정하지 않음 | 워커가 떠 있어도 새 실행이 시작되지 않음. 정하면 바로 이어짐 |
| 이전 워커를 먼저 멈춤 | 이전 버전에서 시작한 실행이 멈춘 채 남음. 이전 빌드 id의 워커를 다시 띄워야 함 |
| 같은 큐의 활동 워커에만 버전이 없음 | 활동을 실행함. 활동은 배포 중 보호를 받지 못함 |

- `cmd/worker`는 활동만 받는 워커도 버전을 가짐. 같은 큐의 워크플로 워커와 배포 이름, 빌드 id가 같아야 함께 바뀜
- `record` 큐는 정의에서 나오지 않아 버전 없이 받음. 다른 큐의 워크플로가 부르는 활동이라 현재 버전을 정하지 않아도 실행됨

- 파드를 한꺼번에 바꾸는 배포(쿠버네티스 Deployment의 기본 방식)는 둘째 경우가 됨

## 테스트

| 확인하는 것 | 테스트 |
|---|---|
| 이름 규칙, 규칙이 없는 정의 거부 | `TestQueue`, `TestQueue_RejectsUnknownRule`, `TestQueue_CoversSchema` |
| 모르는 큐 이름 거부 | `TestWorkerOptions_RejectsUnknownQueue` |
| 꺼진 정의와 GitHub Actions 봇의 큐 거부 | `TestIndexQueue`, `TestIndexQueue_GitHubActions` |
| 한 큐의 부하가 다른 큐의 대기 시간을 바꾸지 않음, 동시 활동 상한, 대기 시간 지표 | `TestQueueLoadStaysInQueue`(통합) |
| 새 버전을 배포해도 시작한 실행은 이전 버전이 끝냄 | `TestQueueDeploymentKeepsRunningVersion`(통합) |
| 한 큐의 워크플로와 활동을 다른 워커가 받음 | `TestQueueSplitsWorkflowsAndActivities`(통합) |
| 워커 프로세스가 빌드 id로 폴링하고 대기 시간을 냄 | `TestExampleBot_FromGatewayEvent`, `TestAgentWorker`(통합) |
| 워커 프로세스의 배포 설정, 빈 빌드 id 거부 | `TestHandlerWorker_Queue`, `TestAgentOptions`, `TestRun_MissingSettings` |
| 지표 이름과 큐 라벨, 주소를 열지 못하면 오류 | `TestServeMetrics` |

- 부하 테스트는 상한이 2인 `core` 큐에 끝나지 않는 활동 40건을 넣고 그동안 `domain-docs-team` 큐의 활동 20건을 한 건씩 실행함. 대기 시간 중앙값이 부하 전보다 100ms 넘게 늘면 실패
- 한 번 잰 값: 부하 전 44ms, 부하 중 42ms(2026-12-24, 서버 1.33.0 컨테이너, macOS, `make itest`). 서버와 워커가 한 기계에 있어 운영의 대기 시간이 아님

## 남은 것

| 일 | 맡는 곳 |
|---|---|
| 게시기와 디스패처 워커의 SDK 지표, `record` 워커의 버전 고정 | 정해지지 않음 |
| 큐마다 워커 배치, 현재 버전 바꾸기, 이전 버전 비우기 | bot-deploy |
| 서버 자체의 부하(샤드, DB)가 모든 큐에 주는 영향 | #43 |
