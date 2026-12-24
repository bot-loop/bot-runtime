# 전용 task queue 워커(ui-qa) 계약

- 작업: `rt.uiqa.impl`(#40)
- 앞 계약: [작업 메시지 task.v1과 output.v1](rt-task.md), [페이로드 암호화](rt-codec.md), [작업 큐](rt-queues.md), [실행 자리](rt-slots.md)
- 코드: `testdata/external/`(골든 벡터), `task/external_test.go`, `migrations/0006_slot_renew.sql`, `budget/slots.go`
- 확인 표시: 「시제품 확인」은 2026-12-24에 저장소 밖에서 이 계약대로 만든 TypeScript 워커와 Go 워크플로를 연결해 실행한 결과(Node 24.21.0, Temporal TypeScript SDK 1.28.0, Temporal 개발 서버 1.32.3, PostgreSQL 18.7, macOS). 화면 QA 대신 정해진 시간을 기다리는 활동을 씀. 시제품은 저장소에 넣지 않음

## 범위 밖

| 항목 | 맡는 곳 |
|---|---|
| TypeScript 워커의 코드와 CI | bot-loop/ui-qa |
| 워커 이미지, 차트 값, DB 역할과 `GRANT` | bot-deploy |
| 하루 실행 수와 비용 상한의 구현 | #23([계약](rt-budget.md)) |
| `record.Run`을 OTLP로 내보내기와 대사 | [실행 기록](rt-record.md) |

## 호출

| 항목 | 값 |
|---|---|
| 작업 큐 | `external-ui-qa`([이름 규칙](rt-queues.md#이름-규칙)) |
| 활동 | `external.run` |
| 인자 | `holder`(자리 번호, 문자열), `task.v1` 순서로 둘 |
| 결과 | `{"output": <output.v1>, "run": <record.Run>}` |

워크플로는 Go가 맡고 전용 워커는 이 활동만 등록함

```go
err := budget.WithSlot(ctx, t.BotID, startBy, func(ctx workflow.Context, holder string) error {
	return workflow.ExecuteActivity(ctx, "external.run", holder, t).Get(ctx, &result)
})
```

- 활동 옵션: `StartToCloseTimeout`은 `budget.timeout_seconds` + 1분, `HeartbeatTimeout`은 `budget.SlotHeartbeatTimeout`(30초), 최대 3회 시도, 재시도 간격 30초 이하, `WaitForCancellation`
- `run`은 `json.RawMessage`로 받아 `record.DecodeRun`과 `Validate`를 거침. `record.Run`으로 바로 읽으면 정수가 `float64`가 되어 `Validate`가 거부함
- 같은 큐에서 Go 워커는 `LocalActivityWorkerOnly`로 워크플로와 로컬 활동만 받음. 활동까지 받으면 `external.run`을 모르는 활동이라며 실패시킴

## 워커가 하는 일

1. `bot_id`가 자기 봇인지, `body_ref`가 없는지, `deadline`이 남았는지 확인
2. `slot_renew`로 임대를 갱신. 거짓이면 실행하지 않고 `slot_lost`
3. `budget.timeout_seconds`와 `deadline`까지 남은 시간 중 짧은 쪽을 상한으로 실행
4. 15초마다 heartbeat를 보내고 임대를 갱신
5. `output.v1`을 스키마로 검사하고 `run`과 함께 돌려줌

- `bot_version`은 작업의 값을 그대로 옮김. 정의가 이 저장소에 있어 워커가 비교할 값이 없음
- 활동의 취소 신호를 실행에 이음. 취소된 뒤 15초 안에 브라우저까지 끝내야 함
- 같은 작업으로 두 번 이상 불릴 수 있음. 증거 파일처럼 바깥에 남기는 것은 `task_id`와 시도 번호로 나눔
- `max_tokens`가 0이면 모델을 부르지 않음
- 동시 활동 수(`maxConcurrentActivityTaskExecutions`)는 정의의 `budget.max_concurrency`인 2

## 임대 갱신

```sql
SELECT slot_renew('<holder>', interval '60 seconds')
```

| 결과 | 동작 |
|---|---|
| 참 | 이어서 실행. 다음 갱신은 이번 호출을 시작한 때부터 45초 안에 성공해야 함 |
| 거짓 | 실행을 멈추고 `slot_lost` |
| DB 오류 | 다음 주기에 다시 시도. 마지막으로 성공한 갱신에서 45초가 지나면 실행을 멈추고 `slot_lost` |

- Go의 `budget.Slots.Hold`와 같은 규칙이고 같은 함수를 부름. 임대가 끝났는지는 DB가 판단해 언어마다 SQL을 옮겨 적지 않음
- `slot_lost`는 다시 시도하지 않는 오류로 보냄. `WithSlot`이 이 종류를 보고 자리를 새로 얻어 활동을 처음부터 부름. 이름이 다르면 실행이 실패로 끝남
- 자리를 얻고 반납하는 일은 워크플로 쪽이 함

### 권한

| 역할 | 권한 |
|---|---|
| 전용 워커 | `slot_renew(text, interval)`의 `EXECUTE` 하나 |

- 웹 페이지를 여는 프로세스라 `slot` 표의 권한을 주지 않음. 함수는 소유자 권한으로 실행되고 `PUBLIC`의 실행 권한은 회수함
- `holder`는 무작위 값이라 다른 실행의 자리를 짐작해 갱신할 수 없음

## 결과

`output`

- `target`은 작업의 `reply_to` 그대로. 모르는 필드도 옮기고, 작업에 없으면 넣지 않음
- `body_origins`에 `external_worker`를 항상 넣음. 화면과 서버 로그는 외부 글임. 작업에 `input`이 있으면 `body_origin`도 넣고, 중복 없이 정렬
- `body_role`은 `data`

`run`(bot-record의 [`record.Run`](https://github.com/bot-loop/bot-record/blob/main/record/run.go))

| 속성 | 값 |
|---|---|
| `bot.id`, `bot.version`, `bot.trigger`, `bot.data_scope` | 작업의 `bot_id`, `bot_version`, `trigger`, `data_scope` |
| `bot.task_key` | 작업의 `task_id` |
| `bot.execution_status` | 모든 TC를 판정했으면 `success`, 판정하지 못한 TC가 있으면 `undecidable`. 화면이 틀린 것은 봇의 실패가 아니므로 `success` |
| `bot.latency_ms` | 실행 시간. 정수 |
| `bot.uiqa.*` | ui-qa 고유 값 |

- TC 하나가 `steps`의 단계 하나. 단계의 시각은 실행 시각 안에 있어야 함
- 시각은 시간대가 있는 RFC 3339. `Date.toISOString()`의 값을 쓸 수 있음
- 속성 값은 문자열, 숫자, 불리언만. 로그 원문과 화면 문구는 넣지 않고 `bot.output_ref`에 저장 위치를 적음
- 요청자와 사슬(`bot.on_behalf_of`, `bot.actor_chain`), 이벤트 id는 작업을 가진 런타임이 더함(#30)
- 워커는 span을 직접 내보내지 않음. 런타임이 `Validate` 뒤에 내보내 검사와 대사가 다른 봇과 같음

## 오류

| 종류 | 뜻 | 재시도 | `bot.execution_status` |
|---|---|---|---|
| `external_task` | 다른 봇의 작업, `body_ref` 본문, `task.v1` 위반 | 안 함 | `failure` |
| `external_timeout` | `timeout`이나 `deadline`을 넘김 | 안 함 | `timeout` |
| `external_output` | 만든 결과가 `output.v1`에 맞지 않음 | 안 함 | `failure` |
| `external_error` | 브라우저가 시작하지 않는 등 그 밖의 오류 | 함 | `failure` |
| `slot_lost` | 자리를 잃음 | 안 함. `WithSlot`이 다시 부름 | 기록하지 않음 |

- 실패와 시간 초과는 결과로 돌려주지 않고 이 오류로 알림. 기록은 런타임이 종류를 보고 남김
- `ApplicationFailure.nonRetryable(문구, 종류)`, `ApplicationFailure.retryable(문구, 종류)`로 만듦
- 종류는 평문으로 저장되고 문구와 스택은 `encodeCommonAttributes: true`일 때 암호화됨
- TypeScript SDK도 실패한 활동의 오류 문구를 워커 로그에 평문으로 씀(시제품 확인). 문구에 본문이나 화면 문구를 넣지 않음

## 골든 벡터

ui-qa 저장소는 `testdata/external/`, `testdata/codec/vectors.json`, `schema/task.v1.json`, `schema/output.v1.json`을 커밋 SHA로 고정해 받고 자기 CI에서 모두 실행함

| 파일 | 내용 |
|---|---|
| `schedule.*.json` | 예약 실행의 작업, 출력, 기록. 작업은 `ui-qa.bot.yaml`로 만든 값 |
| `pull-request.*.json` | PR 이벤트의 작업, 출력, 기록. `reply_to`에 모르는 필드가 있고 본문에 지시문이 있음 |
| `vectors.json` | 아래 목록 |
| `ui-qa.bot.yaml` | 옮길 정의 |

| `vectors.json`의 키 | 누가 씀 | 워커가 확인할 것 |
|---|---|---|
| `queue`, `activity` | | 등록한 이름과 같음 |
| `calls[].args` | Go | 복호화하면 `holder`와 `task` 파일의 문서 |
| `calls[].result` | TypeScript | 복호화하면 `output`과 `run` 파일의 문서. `task`로 만든 자기 출력의 `target`, `body_origins`가 `output` 파일과 같음 |
| `failures` | TypeScript | 자기 오류의 `type`과 `retryable`이 같음. `failure`는 protobuf JSON |
| `runs` | | `base`에 `patch`([형식](rt-task.md#다른-언어-구현))를 적용한 기록의 판정. bot-record에 `record.Run`의 JSON Schema가 없어 이 목록으로 대신함 |

- 키는 `testdata/codec/vectors.json`의 `keyring`. 공개된 테스트 키
- 암호문은 쓸 때마다 달라지므로 바이트로 비교하지 않음

## 정의

`bots/ui-qa/bot.yaml`은 `runs_on: github_actions` 그대로 둠. 옮길 정의는 [`testdata/external/ui-qa.bot.yaml`](../../../testdata/external/ui-qa.bot.yaml)

- `external`과 `triggers`만 다름. 나머지가 지금 정의와 달라지면 `TestExternalGolden_Definition`이 실패
- 예약 시각(매일 05:00, Asia/Seoul)은 제안이고 운영에서 정한 값이 아님. PR의 화면 QA는 계속 ui-qa 저장소의 Actions가 실행함
- `tier: core`라 서로 다른 두 사람의 승인이 있어야 바꿀 수 있음. 워커를 배포하기 전에 바꾸면 받는 워커가 없는 큐에 실행이 쌓이므로 배포한 뒤에 바꿈
- 바꾸는 PR은 이 파일을 `bots/ui-qa/bot.yaml`로 옮기고 테스트가 읽는 경로를 고침

## 안전장치별 테스트

| 안전장치 | 테스트 |
|---|---|
| 두 언어가 쓴 페이로드를 서로 읽음 | `TestExternalGolden_Calls` |
| 결과의 게시 대상, 표시, 기록이 작업과 맞음 | `TestExternalGolden_Calls` |
| 기록 형식의 판정 | `TestExternalGolden_Runs` |
| 오류 종류와 재시도, 문구 암호화 | `TestExternalGolden_Failures` |
| 전용 워커의 `slot_lost`를 자리 상실로 봄 | `TestIsSlotLost_ExternalWorker` |
| 옮길 정의의 큐와 검사 | `TestExternalGolden_Definition` |
| 끝난 임대의 갱신 거부 | `TestSlot_ExpiredLease`, `TestSlot_RenewDuringReclaim`(통합) |
| `slot_renew`의 권한 | `TestSlotRenew_Privileges`(통합) |

## 시제품 확인

TypeScript 워커는 `slot_renew`의 실행 권한만 가진 DB 역할로 접속함

| 작업 | 결과 |
|---|---|
| 0.2초 실행 | `output`이 `CheckOutput`을, `run`이 `Validate`를 통과. `otelrecord.Emit`이 작업의 trace에 span 둘을 만듦 |
| 임대(60초)보다 긴 75초 실행 | 갱신을 이어 활동 한 번으로 끝남 |
| 실행 중에 `slot` 행을 지움 | 다음 갱신에서 멈추고 `slot_lost`. `WithSlot`이 자리를 다시 얻어 두 번째 활동이 끝냄 |
| 첫 시도가 `external_error` | 두 번째 시도가 끝냄 |
| 시간 상한 3초에 60초 실행 | 3초 뒤 `external_timeout`. Go가 종류와 문구를 읽음 |

- 히스토리에 출력의 본문과 오류 문구가 평문으로 남지 않음. 실행이 끝난 뒤 `slot` 표가 비어 있음
- 그 역할로 `slot` 표를 읽으면 권한 오류

## 남은 것

- `task.v1` 워크플로. `kind`에 맞는 활동을 부르는 코드가 아직 없음([처리기 계약의 같은 항목](rt-handler.md#남은-것)). 활동을 부르기 전에 `budget.Daily.Start`로 하루 실행 수를 세고(전용 워커는 예산 표의 권한이 없음), 이 활동의 결과를 `CheckOutput`과 `Validate`로 확인하고 `run`의 값이 작업과 같은지 보는 일도 이때 함
- ui-qa 저장소의 TypeScript 워커
- 정의 바꾸기
- README 「권한 경계」 표에 이 워커를 더하는 일. 사람 리뷰 두 명이 필요한 변경. 갖는 비밀값은 코덱 키와 `slot_renew`만 부르는 DB 계정, 들어오는 신뢰할 수 없는 입력은 이벤트 본문과 웹 페이지
- 실행이 대사에 잡히는지. 위 셋과 #30이 끝나야 확인할 수 있음
