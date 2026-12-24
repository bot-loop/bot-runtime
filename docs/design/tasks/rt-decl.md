# 선언형 봇의 모델 호출과 도구 루프

- 작업: `rt.decl.impl`(#25)
- 앞 계약: [봇 정의 bot.v1](rt-def-schema.md), [작업 메시지 task.v1과 output.v1](rt-task.md), [동시 실행 상한](rt-slots.md), [외부 API 클라이언트](rt-egress.md), bot-guard의 [읽기 전용 도구 프록시](https://github.com/bot-loop/bot-guard/blob/main/docs/design/tasks/bg-16.md)
- 코드: `model/`(제공자 호출), `worker/declarative/`(활동과 도구 루프), `worker/declarative/guardproxy/`(프록시 클라이언트), `cmd/worker/`

## 범위 밖

| 항목 | 맡는 이슈 |
|---|---|
| 온톨로지 저장된 질의를 부르는 도구 | 아래 「남은 것」 |
| `task.v1`을 받아 `kind`에 맞는 활동을 부르는 워크플로 | 아래 「남은 것」 |
| `body_ref`로 넘긴 본문 읽기 | #20 |
| 하루 실행 수·비용과 실행당 단계·비용 상한([계약](rt-budget.md)) 연결 | 아래 「남은 것」 |
| 출력 게시 | #28 |
| `actions` 제안과 제출 | #29 |
| `record.Run` 기록 | [실행 기록](rt-record.md) |

## 워크플로가 부르는 방법

```go
result, err := declarative.Execute(ctx, t) // t는 task.Task, result는 declarative.Result
```

- `budget.WithSlot`으로 자리를 얻고 활동 `declarative.run`을 부름. 큐는 워크플로의 큐
- 워크플로를 받는 워커에 `budget.Slots`를 `Register`로 등록해 둠. 상한은 `declarative.Limits`가 정의와 `runtime.yaml`에서 읽음
- 실행 하나가 활동 하나. 모델 호출과 도구 호출은 모두 활동 안에서 하고 결과만 이력에 남음. 워크플로를 재생해도 모델을 다시 부르지 않음
- `StartToCloseTimeout`은 `budget.timeout_seconds` + 1분, 최대 5회 시도, 재시도 간격 30초 이하(자리의 임대 60초보다 짧음)

| `Result` | 값 |
|---|---|
| `output` | `output.v1`. 부른 도구마다 `body_origins`에 `tool:<이름>`이 들어감 |
| `usage` | 입력·출력 토큰, 도구 호출 수, 거부한 호출 수. [하루 상한](rt-budget.md)의 정산에 쓸 값 |
| `config_hash` | [평가](../../eval.md#설정-해시)와 같은 설정 해시 |
| `run` | [실행 기록](rt-record.md#활동이-남기는-값)에 더할 속성과 단계 |

## 실행 순서

1. `bot_id`와 `bot_version`이 시작할 때 읽은 정의와 같은지 확인하고 자리의 임대 갱신을 시작
2. `data_scope`가 `customer`인데 제공자가 `runtime.yaml`의 `internal_providers`에 없으면 모델을 부르지 않고 실패
3. 정의에 도구가 있으면 프록시의 `GET /v1/tools`에서 설명과 인자 스키마를 받음. 프록시에 없는 도구가 있으면 실패
4. 모델을 부름. 도구를 요청하면 검사한 뒤 부르고 결과를 붙여 다시 부름
5. 모델이 정상으로 끝낸 답(`end_turn`)만 `Task.NewOutput`으로 `output.v1`을 만듦

## 요청에 넣는 글

| 자리 | 내용 |
|---|---|
| `system` | 정의의 프롬프트, 정의 디렉터리의 나머지 파일(이름 순서), 실행 규칙 |
| 첫 사용자 메시지 | 이벤트 본문. 줄바꿈을 없앤 JSON 한 줄이고 출처와 함께 자료라고 적음. 예약 실행이면 예약 이름과 시각 |
| 도구 결과 | 프록시가 준 본문 그대로. 실패는 종류만 |

- `system`은 실행하는 동안 바이트까지 같음. 바뀌면 앞선 추론 블록이 거부되고 캐시도 쓰지 못함
- `temperature`, `top_p`, `top_k`는 `bot.v1`과 `model.Request`에 자리가 없음. 추론 강도는 정의의 `reasoning_effort`를 `output_config.effort`로 보냄
- 모델의 답은 받은 원문 그대로 돌려보냄. 추론 블록의 서명을 고치거나 빼지 않음

## 금지 규칙

- 규칙 글과 코드 검사가 같은 값(`rules`)에서 나옴. 허용 도구 목록과 호출 횟수 상한
- 글은 매 요청의 `system`에 들어가고 압축은 대화만 바꿈
- 코드는 도구를 부르기 직전에 검사함. 정의에 없는 이름은 프록시에 보내지 않고 거부를 결과로 돌려줌. 모델은 이어서 답할 수 있음
- 거부한 호출도 횟수에 셈. 세지 않으면 없는 도구를 되풀이해 부르는 실행이 토큰 상한까지 돎

## 상한

| 상한 | 값 | 넘었을 때 |
|---|---|---|
| 도구 호출 | 실행 하나에 20번 | 실행 실패 |
| 토큰 | `budget.max_tokens`. 입력(캐시 포함)과 출력의 합 | 다음 호출을 하지 않고 실행 실패 |
| 호출 한 번의 출력 | 32,000토큰과 남은 양 중 작은 쪽 | 잘린 답이라 실행 실패 |
| 실행 시간 | `budget.timeout_seconds`와 `deadline`까지 남은 시간 중 짧은 쪽 | 실행 실패 |

- `budget.max_tokens`와 시간 말고는 설계 값이고 측정값이 아님
- 다음 입력은 직전 호출의 사용량에 새로 붙인 글을 2바이트당 한 토큰으로 더해 어림함. 크게 잡는 값이라 상한에 닿기 조금 전에 멈출 수 있음. 어림이 작아 상한을 넘긴 답은 버림
- 사용량을 알려 주지 않는 응답이면 상한을 지킬 수 없어 실패

## 압축

- 다음 입력이 100,000토큰이나 남은 토큰을 넘을 것 같으면 대화를 사용자 메시지 하나로 다시 씀
- 남기는 것: 첫 사용자 메시지, 도구 호출마다 이름·인자·결과를 담은 JSON 한 줄
- 자리가 모자라면 오래된 결과부터 뺌. 부른 사실과 인자는 남김. 마지막 결과가 혼자서도 크면 앞부분만 남김
- 모델의 앞선 답은 넣지 않음. 최근 Claude 모델의 추론 블록은 그때까지의 대화에 묶여 있어 앞을 고친 대화에 넣으면 400으로 거부됨
- 요약을 모델에 맡기지 않음. 외부 글이 요약을 거쳐 지시처럼 바뀌는 길을 만들지 않고, 토큰도 더 쓰지 않음
- 대신 모델이 도구 사이에 정리한 생각은 사라짐

## 도구 프록시

- `WORKER_TOOL_PROXY`는 `bot-guard proxy --listen`과 같은 값. 유닉스 소켓의 절대 경로나 `127.0.0.1:<포트>`만 받음
- 상류의 읽기 토큰은 프록시만 가짐
- `busy`, `rate_limited`, 연결 실패는 기다렸다 모두 5번까지 부름. 읽기라 두 번 불러도 바뀌는 것이 없음

| 프록시의 답 | 처리 |
|---|---|
| `bad_args`, `upstream_*`, `response_withheld`, `request_too_large`, 끝까지 풀리지 않은 `busy`·`rate_limited` | 실패 종류를 도구 결과로 돌려줌 |
| `unknown_tool`, `token_unavailable`, 그 밖의 거부, 연결 실패 | 실행 실패. 프록시 설정이 정의와 어긋난 경우 |

## 모델 제공자

- `model.Client`를 구현하고 `cmd/worker`와 `cmd/boteval`에 등록함. 지금은 `anthropic` 하나
- 공식 SDK(`anthropic-sdk-go/v2`)를 `netout.New`의 클라이언트로 부름. SDK가 `ANTHROPIC_*` 환경 변수를 스스로 읽는 기능은 끔
- 스트림으로 받음. 끝을 알리는 이벤트가 없으면 실패
- 일시 오류는 SDK가 두 번 다시 시도함. 그래도 실패하면 토큰을 쓰지 않은 실행만 활동이 다시 시도됨
- 거절된 요청을 다른 모델로 바꿔 보내는 기능은 켜지 않음. 정의에 적은 모델과 설정 해시가 실제 실행과 어긋남

## 오류

| 종류 | 뜻 | 재시도 |
|---|---|---|
| `declarative_version` | 이 워커에 없는 봇이나 버전. 배포 중이면 다른 워커가 받음 | 30초 뒤 |
| `declarative_task` | `body_ref` 본문 | 안 함 |
| `declarative_data_scope` | 고객 데이터를 외부 모델에 보내는 작업 | 안 함 |
| `declarative_timeout` | `timeout`이나 `deadline`을 넘김 | 안 함 |
| `declarative_model` | 모델 호출 실패, 잘린 답, 거절 | 일시 오류이고 토큰을 쓰지 않았을 때만 |
| `declarative_tool` | 프록시 실패 | 첫 모델 호출 전만 |
| `declarative_tool_limit` | 도구 호출 횟수 | 안 함 |
| `declarative_budget` | 토큰 상한 | 안 함 |
| `declarative_output` | `output.v1`에 맞지 않는 답 | 안 함 |

- `declarative_version`을 뺀 오류의 details 첫 값이 그때까지 쓴 `Usage`, 둘째 값이 `run`이 든 기록
- 취소된 실행의 토큰은 워커 로그에만 남음
- 오류 문구와 로그에 이벤트 본문, 도구 결과, 모델이 쓴 글을 넣지 않음
- 활동의 패닉은 다시 시도하지 않음

## 워커 설정

받는 큐에 켜진 선언형 정의가 있을 때만 읽음. [처리기](rt-handler.md#워커-설정)와 한 워커를 함께 쓰고, 동시 활동 상한은 두 `kind`의 `budget.max_concurrency` 합

| 환경 변수 | 필수 | 값 |
|---|---|---|
| `WORKER_ANTHROPIC_KEY_FILE` | 예 | 모델 API 키 파일 |
| `WORKER_DATABASE_PASSWORD_FILE` | 예 | 자리(`slot` 표)를 두는 DB의 비밀번호 파일 |
| `PGHOST`, `PGPORT`, `PGUSER`, `PGDATABASE`, `PGSSLMODE` | 예 | 나머지 DB 접속 정보 |
| `EGRESS_ALLOW` | 예 | `api.anthropic.com`이 있어야 함 |
| `HTTPS_PROXY`, `NO_PROXY` | 아니요 | [아웃바운드 프록시](rt-egress.md) |
| `WORKER_TOOL_PROXY` | 도구를 쓰는 정의가 있을 때 | bot-guard 프록시의 주소 |

시작하지 않는 경우

- 위의 필수 값이 없거나 `api.anthropic.com`이 허용 목록에 없음
- 정의의 제공자에 호출 구현이 없음, `reasoning_effort`가 없음
- `actions`가 있거나 온톨로지 질의 도구를 쓰는 선언형 정의. 빼고 실행하면 제안이나 자료가 없는 답이 정상 결과로 게시됨

## 평가

- `boteval -live`가 `declarative.Evaluator`로 같은 `system`, 도구 루프, 상한을 씀
- 이벤트 본문은 다름. 평가 사례의 `source`, `event`, `text`만 JSON으로 넣고 출처 자리에 `source`를 적음
- 도구를 쓰는 정의는 실제 모델로 평가하지 않고 오류. 도구 없이 답하면 운영과 다른 결과

## 안전장치별 테스트

| 안전장치 | 테스트 |
|---|---|
| 정의에 없는 도구 거부 | `TestRun_RefusesUndefinedTool`, `TestRun_CompactionKeepsRules`(압축 뒤) |
| 도구 호출 횟수 상한, 거부한 호출도 셈 | `TestRun_ToolCallLimit` |
| `customer` 자료의 외부 모델 거부 | `TestRun_CustomerDataStaysInternal` |
| 압축 뒤에도 남는 금지 규칙 | `TestRun_CompactionKeepsRules` |
| 샘플링 매개변수 없음, SDK의 환경 변수 읽기 끄기 | `TestAnthropic_RequestBody` |
| 추론 블록과 `system`을 그대로 되돌려 보냄 | `TestAnthropic_ToolRoundTrip` |
| 토큰 상한 | `TestRun_TokenBudget` |
| 잘린 답·거절 거부, 토큰을 쓴 뒤 재시도 금지, 오류에 본문 없음 | `TestRun_Failures` |
| 부른 도구의 출처 표시 | `TestRun_EventToOutput` |
| 재생할 때 모델을 부르지 않음, 자리 반납 | `TestExecute_EventToOutputAndReplay`(통합) |
| 패닉을 다시 시도하지 않음 | `TestExecute_PanicIsNotRetried`(통합) |
| 프록시 주소 제한, 재시도, 오류 구분 | `guardproxy`의 `TestNew_Address`, `TestCall_Replies` |
| 실행할 수 없는 정의로 시작하지 않음 | `TestNew_Rejects`, `TestRunnable_UnsupportedFeatures` |
| 선언형 정의가 있는 큐만 설정 요구 | `TestRegisterDeclarative_Settings`, `TestRun_DeclarativeQueue`(통합) |

## 남은 것

- 온톨로지 저장된 질의. 온톨로지 API와 실행별 토큰을 만드는 활동(#29)이 필요함. 등록부에 질의 도구가 아직 없음
- [하루·실행당 상한](rt-budget.md) 연결. `budget.Daily`의 `Start`와 `Call`을 부르지 않아 `max_runs_per_day`, `max_cost_per_day`, `max_steps_per_run`, `max_cost_per_run`과 급증 차단이 선언형 실행에 적용되지 않음. 지금 지키는 것은 `max_tokens_per_run`, 시간, 도구 호출 수. 선언형 정의를 켜기 전에 연결해야 함
- `task.v1` 워크플로. `cmd/worker`는 활동만 받음. 워크플로 워커를 켤 때 버전 고정과, [페이로드 암호화 계약](rt-codec.md#남는-위험)의 워크플로 ID와 `task_id` 비교를 함께 넣어야 함. 예약이 시작한 실행은 [ID 형식이 달라](rt-schedule.md) 그대로 비교하면 안 됨
- 실제 모델 호출. 테스트는 고정 응답만 씀
- 워커가 죽어 다시 시도된 실행은 처음부터 다시 돌아 토큰을 또 씀. 죽기 전의 사용량은 남지 않음
- 빈 답은 `output.v1` 규칙대로 정상 결과이고 게시되지 않음. 모델이 할 말을 빠뜨린 것과 구분하지 못함
- `customer` 정의를 실행할 내부 제공자 구현. `internal_providers`가 비어 있어 지금은 `botdef lint`가 그런 정의를 거부함
