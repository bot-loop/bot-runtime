# 샌드박스 에이전트 실행 활동

- 작업: `rt.agent.impl`(#27)
- 앞 계약: [작업 메시지 task.v1과 output.v1](rt-task.md), bot-guard의 [샌드박스 런처](https://github.com/bot-loop/bot-guard/blob/main/docs/design/tasks/bg-11.md)
- 코드: `worker/agent/`, `cmd/worker/`

## 워크플로가 부르는 방법

```go
ctx = workflow.WithActivityOptions(ctx, agent.Options(t))
err := workflow.ExecuteActivity(ctx, agent.ActivityName, t).Get(ctx, &out) // t는 task.Task, out은 task.Output
```

- `agent.Options`가 정하는 값: task queue `agent`, `StartToCloseTimeout`은 `budget.timeout_seconds`에 정리 시간 70초를 더한 값, heartbeat 상한 30초, 최대 3회 시도
- 출력의 `body_origins`에는 항상 `agent_sandbox`가 들어감

## 실행 순서

1. 시작할 때 `botdef.Lint`로 정의를 읽고 켜진 `kind: agent`만 남김. 런처, 정책 파일, 넘길 환경 변수 가운데 하나라도 없으면 워커가 시작하지 않음
2. 작업의 `bot_id`와 `bot_version`이 읽은 정의와 같은지 확인
3. 실행마다 빈 작업 디렉터리를 만들고 끝나면 지움
4. `bot-guard run --policy <정책 디렉터리>/<sandbox_policy>.toml -- <CLI>`를 새 프로세스 그룹으로 실행. 프롬프트는 표준 입력
5. 0.5초마다 프로세스 전체의 RSS 합을 재고 heartbeat를 보냄
6. CLI의 JSON 출력에서 답을 꺼내 `Task.NewOutput`으로 `output.v1`을 만듦

## 상한과 종료

| 상한 | 값 | 넘었을 때 |
|---|---|---|
| 실행 시간 | `budget.timeout_seconds`와 `deadline`까지 남은 시간 중 짧은 쪽 | 런처의 그룹에 SIGTERM, 10초 뒤 남은 그룹 전부에 SIGKILL |
| 메모리 | 실행 하나의 프로세스 전체 RSS 합. 기본 2GiB | 명령의 그룹에 바로 SIGKILL, 런처에 SIGTERM |
| 표준 출력 | 64MiB | 실행 실패 |

- 런처는 명령을 다른 프로세스 그룹에서 띄우고 SIGTERM을 받으면 5초 뒤 명령을 강제로 끝냄. 활동의 10초는 이 시간을 기다리는 값
- 런처가 SIGKILL로 죽으면 명령이 남음(bg-11 「확인 못 하는 것」). 마지막으로 본 자손의 그룹까지 끝내 정리
- 신호는 그룹을 만든 프로세스가 자손일 때만 그룹 전체에 보냄. 명령이 워커의 그룹으로 옮겨 가도 워커는 신호를 받지 않음
- 워커가 멈추면 같은 순서로 끝내고 `agent_stopping`을 돌려줌. `WorkerStopTimeout`은 20초

메모리 상한을 활동이 재는 이유

- `bot-guard run`에는 메모리 옵션이 없고, 런처는 `NODE_`로 시작하는 환경 변수를 정책에서 거부함
- `setrlimit`은 프로세스마다 적용돼([setrlimit(2)](https://man7.org/linux/man-pages/man2/setrlimit.2.html)) CLI가 띄운 자식을 합한 상한이 되지 않음
- 공유 페이지는 프로세스마다 세므로 합이 실제보다 큼. 스왑되거나 압축된 페이지는 RSS에 들어가지 않음(macOS에서 512MiB를 쓴 프로세스가 200MiB 안팎으로 보인 것을 확인). 0.5초 사이에 급히 늘면 상한을 넘은 뒤에 멈춤. 호스트 전체의 상한은 배포의 컨테이너 메모리 설정이 맡음
- 2GiB는 측정 전 시작값. 실제 분포는 #43에서 잼

## CLI

| `agent.cli` | 실행 인자 | 성공 조건 |
|---|---|---|
| `claude-code` | `claude --print --output-format json --bare --no-session-persistence --permission-mode bypassPermissions --model <이름> [--effort <강도>]` | `type`이 `result`, `is_error`가 `false`, `result`가 있음 |
| `codex` | `codex exec --json --ephemeral --skip-git-repo-check --dangerously-bypass-approvals-and-sandbox --model <이름> [--config model_reasoning_effort="<강도>"] -` | 마지막 turn 이벤트가 `turn.completed`이고 `agent_message`가 있음 |

- CLI의 권한 확인을 끔. 답할 사람이 없고, 파일·네트워크 권한은 bot-guard 정책이 정함. Codex는 자체 샌드박스도 끔. 이 옵션의 도움말이 정한 용도가 바깥에서 격리한 환경
- `--bare`는 작업 디렉터리와 홈의 훅, MCP 서버, `CLAUDE.md`를 읽지 않음. 인증은 `ANTHROPIC_API_KEY`([문서](https://code.claude.com/docs/en/headless))
- 이벤트 본문은 줄바꿈을 없앤 JSON 한 줄로 프롬프트 뒤에 붙이고 자료라고 적음. 모델에게 주는 안내이고 강제는 샌드박스와 승인이 함

## 오류

| 종류 | 뜻 | 재시도 |
|---|---|---|
| `agent_refused` | 런처가 없거나 거부함. CLI는 실행되지 않음 | 안 함 |
| `agent_timeout` | 시간 상한이나 `deadline`을 넘김 | 안 함 |
| `agent_memory` | 메모리 상한을 넘김 | 안 함 |
| `agent_exit` | CLI의 종료 코드가 0이 아님 | 안 함 |
| `agent_output` | 성공 조건에 맞지 않는 출력, `output.v1` 위반 | 안 함 |
| `agent_task` | 도구를 쓰는 정의, `body_ref` 본문 | 안 함 |
| `agent_internal` | 실행 디렉터리나 프로세스 조회 실패 | 안 함 |
| `agent_version` | 이 워커에 없는 봇이나 버전. 배포 중이면 다른 워커가 받음 | 함 |
| `agent_stopping` | 워커가 멈추는 중 | 함 |

- 토큰을 쓴 뒤의 실패는 다시 시도하지 않음. 다시 하면 `max_tokens_per_run`을 넘김
- 오류 문구에는 CLI가 쓴 글을 넣지 않음. `data_scope: internal` 실행만 워커 로그에 출력의 끝 2KiB를 남김

## span

- 작업의 `traceparent` 아래 `agent <CLI>` span 하나
- 속성: `bot.id`, `bot.version`, `bot.latency_ms`(실행 시간), `bot.agent.max_rss_bytes`(0.5초마다 잰 RSS 합의 최댓값). 실패하면 상태에 오류 종류
- `bot.agent.max_rss_bytes`는 bot-record의 `schema/bot-record.yaml`에 없는 이름

## 워커 설정

`cmd/worker`는 `WORKER_TASK_QUEUE`가 `agent`일 때만 이 활동을 받음. 다른 큐면 [처리기 워커](rt-handler.md#워커-설정)로 뜨고 아래의 `OTEL_*`, `AGENT_*`를 읽지 않음

| 환경 변수 | 필수 | 뜻 |
|---|---|---|
| `TEMPORAL_ADDRESS`, `TEMPORAL_NAMESPACE` | 예 | Temporal 접속 |
| `TEMPORAL_CODEC_KEYRING_FILE` | 예 | 페이로드 암호화 키 파일([계약](rt-codec.md)). 없거나 잘못되면 시작하지 않음 |
| `WORKER_TASK_QUEUE` | 예 | `agent` |
| `WORKER_BUILD_ID` | 예 | 워커 이미지를 만든 커밋([배포 중 실행 보호](rt-queues.md#배포-중-실행-보호)) |
| `WORKER_METRICS_ADDRESS` | 아니요 | SDK 지표를 낼 주소. 기본 `0.0.0.0:9090` |
| `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` | 예 | span을 보낼 전체 주소(`/v1/traces`까지) |
| `BOTS_DIR` | 예 | 정의 디렉터리들의 상위 디렉터리 |
| `AGENT_LAUNCHER` | 예 | `bot-guard` 실행 파일의 절대 경로. `PATH`에서 찾지 않음 |
| `AGENT_POLICY_DIR` | 예 | `<sandbox_policy>.toml`이 있는 디렉터리 |
| `AGENT_WORK_DIR` | 예 | 실행 디렉터리를 만드는 곳. 정책의 `read`나 `write` 안 |
| `AGENT_PASS_ENV` | 아니요 | 런처에 넘길 환경 변수 이름. 쉼표로 나눔. 정책의 `env.pass`에 있는 이름만 적음 |
| `AGENT_MEMORY_LIMIT_BYTES` | 아니요 | 기본 2147483648 |
| `AGENT_MAX_CONCURRENT` | 아니요 | 기본 1. 워커 메모리는 이 값 × 메모리 상한보다 커야 함. `agent` 큐 정의의 `budget.max_concurrency` 합보다 크면 그 합을 씀 |

- 런처에는 `HOME`과 `AGENT_PASS_ENV`에 적은 변수만 넘김. macOS의 런처는 정책에 없는 비밀 이름이 있으면 거부함
- `kind: agent` 정의가 하나도 없으면 시작하지 않음. 꺼진 정의도 셈
- 정의는 시작할 때 한 번 읽음. 디스패처는 바뀐 정의를 30초 안에 다시 읽으므로([계약](rt-route.md)) 정의를 배포하면 워커도 다시 띄워야 함. 그 전의 새 버전 작업은 `agent_version`으로 실패
- 같은 정책을 쓰는 실행은 `write` 디렉터리를 함께 봄. 실행 사이의 파일 격리는 정책이 실행별 경로를 받을 수 있을 때 가능

## 남은 연결

| 일 | 이슈 |
|---|---|
| 정의의 `tools`를 `bot-guard mcp`로 CLI에 연결. 그때까지 도구를 적은 정의는 `agent_task`로 거부 | 없음 |
| `body_ref` 본문 읽기 | #20 |
| 토큰·금액 상한. 실행 전체를 [한 번에 예약](rt-budget.md#예약과-정산)하고 CLI가 알려 준 사용량으로 정산 | 없음 |
| [실행 기록](rt-record.md)에 넣을 토큰 사용량 | 없음 |
| 워크플로에서 이 활동을 부르는 코드 | #17 |
