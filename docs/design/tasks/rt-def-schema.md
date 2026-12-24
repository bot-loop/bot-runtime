# 봇 정의 bot.v1 JSON Schema 계약

- 작업: `rt.def-schema`(#1), 구현 담당은 `rt.def-schema.impl`
- 상위 결정: ADR-0001(정의는 YAML + JSON Schema, 검사기는 Go), ADR-0002(봇 하나 = 공용 런타임 위의 정의)

## 목표

- `bots/<id>/bot.yaml` 한 개의 형식을 `schema/bot.v1.json`(draft 2020-12)으로 고정
- Go에서 읽고 검사하는 함수 `botdef.Parse` 제공. CI 검사기와 디스패처가 같은 함수를 씀
- 스키마가 막는 것: 모르는 필드, `budget` 누락, 트리거 없는 정의
- 예시 정의 3개를 `examples/bots/`에 두고 테스트가 매번 검사

## 범위 밖

| 항목 | 맡는 이슈 |
|---|---|
| `id` 중복, `id`와 디렉터리 이름 일치, 프롬프트 파일 존재, 예약 `name` 중복, cron·시간대 값 해석, `customer`와 외부 모델 조합, `kind: agent`의 30분 상한, 전체 동시 실행 합 | #2 |
| 정의 버전 해시 | #2 |
| 도구·액션이 등록부에 있는지, 제안 권한 | #3 |
| `config.*` 값 풀기, 이벤트를 트리거에 맞추기 | #16 |
| 큐 이름 계산 | #18 |
| Schedule 등록과 놓친 실행 처리 | #31 |
| 샌드박스 정책 내용 | #27, bot-guard#11 |
| Actions 실행의 신원 확인과 사용량 보고 | #41 |

## 정의 형식

### 최상위 필드

| 필드 | 필수 | 형식과 뜻 |
|---|---|---|
| `id` | 항상 | 소문자·숫자·하이픈 3~40자. 양 끝은 소문자나 숫자. 워크플로 ID와 기록 `bot.id`에 그대로 씀 |
| `owner` | 항상 | 팀 이름. `id`와 같은 형식. `team:` 같은 접두어 없음 |
| `tier` | 항상 | `domain`, `core` |
| `enabled` | 항상 | 참·거짓. 기본값을 두지 않음 |
| `kind` | 항상 | `declarative`, `handler`, `agent`, `external` |
| `triggers` | 항상 | 1~20개. `external.runs_on: github_actions`일 때만 `[]` |
| `prompt.file` | `declarative`, `agent` | 정의 디렉터리 기준 상대 경로. `..`, 절대 경로, 점으로 시작하는 이름 거부 |
| `entry` | `handler` | 등록된 Go 처리기 이름 |
| `agent.cli` | `agent` | `claude-code`, `codex` |
| `agent.sandbox_policy` | `agent` | 워커에 등록된 샌드박스 정책 이름 |
| `external.runs_on` | `external` | 실행 출처. `temporal`(전용 task queue 워커), `github_actions` |
| `external.workflow` | `github_actions` | `<소유자>/<저장소>/.github/workflows/<파일>.yml`(`.yaml`도 가능). ref는 적지 않음 |
| `models` | 항상 | `{provider, name, reasoning_effort}` 목록, 최대 5개. `declarative`·`agent`는 정확히 1개. 모델을 부르지 않으면 `[]` |
| `models[].reasoning_effort` | 선택 | 모델에 넘기는 추론 강도(#79). 도구 이름과 같은 형식이고 허용 값은 제공자가 정함. 스키마에서는 선택이지만 `declarative` 정의에 없으면 평가와 실행 설정 읽기가 실패 |
| `tools` | 항상 | 읽기 도구 이름 목록. 없으면 `[]` |
| `actions` | 항상 | 제안할 수 있는 액션 유형 id 목록. 없으면 `[]` |
| `output.publish` | 항상 | `origin`(트리거가 정한 자리에 게시), `none` |
| `output.max_chars` | `origin` | 1~40000 |
| `output.link_hosts` | `origin` | 게시를 허용하는 링크 호스트. `[]`이면 링크를 모두 막음 |
| `data_scope` | 항상 | `internal`, `customer`. bot-record `bot.data_scope` 값과 같음 |
| `budget` | 항상 | 아래 일곱 필드. 마지막 둘만 선택 |

- 표의 「필수」 조건에 해당하지 않는 `kind`에 `prompt`, `entry`, `agent`, `external`을 적으면 거부. 적어도 무시되는 필드를 남기지 않기 위함
- 도구와 액션 이름은 `^[a-z][a-z0-9_]{0,63}$`. ontology `action_type.v1`의 `id` 규칙과 같음
- `version`은 필드가 아님. 적으면 모르는 필드로 거부

이슈 #1의 필드 목록에 없지만 더한 것

| 필드 | 이유 |
|---|---|
| `models` | #2의 「`customer`이면 외부 모델 금지」와 #23의 단가 계산이 정의에서 모델 제공자를 읽어야 함. 제공자가 사내인지 외부인지는 런타임 설정이 정함 |
| `entry` | #26이 정의의 `entry`와 처리기 등록부를 대조 |
| `agent` | #27이 실행할 CLI와 샌드박스 정책을 알아야 함. 정책은 이름만 적고 내용은 런타임 쪽에 둠. 소유 팀 승인만으로 샌드박스를 넓히는 경로를 막음 |
| `external` | 빈 트리거를 허용할 실행 출처를 구분 |

### `budget`

| 필드 | 형식 | 뜻 |
|---|---|---|
| `max_concurrency` | 정수 1~1000 | 동시에 도는 실행 수 |
| `max_runs_per_day` | 정수 1~1000000 | 하루 실행 수. 하루 경계는 UTC(#23) |
| `max_tokens_per_run` | 정수 0~100000000 | 실행 하나의 입력·출력 토큰 합 |
| `timeout` | `90s`, `15m`, `2h`처럼 단위 하나. 초 1~9999, 분 1~999, 시간 1~24 | 실행 하나의 시간 상한 |
| `max_cost_per_day` | 수 0~10000 | 하루 모델 비용. 단위 USD, bot-record `bot.cost_usd`와 같음 |
| `max_steps_per_run` | 선택. 정수 1~10000 | 실행 하나의 모델 호출 수(#23). 없으면 [런타임 설정](rt-budget.md#설정-파일)의 값 |
| `max_cost_per_run` | 선택. 0보다 크고 10000 이하 | 실행 하나의 모델 비용, USD(#23). 없으면 `max_cost_per_day`와 같음 |

- 0은 「쓸 수 없음」. 무제한을 뜻하는 값은 없음
- `models: []`이면 `max_tokens_per_run`과 `max_cost_per_day`는 0이어야 하고, 모델이 하나라도 있으면 둘 다 0보다 커야 함. `models: []`이면 선택 필드 둘도 거부. 처리기가 모델을 선언하지 않고 토큰 예산을 갖는 정의를 막음
- 위쪽 한계는 사실상 무제한인 값을 막는 설계 값이고 측정값이 아님. 올리는 변경은 하위 호환

### `triggers`

| `source` | 필수 필드 | 선택 필드 |
|---|---|---|
| `slack` | `app`, `events`, `filter.channels` | 없음 |
| `github` | `events`, `filter.repositories` | 없음 |
| `jira` | `events`, `filter.projects` | 없음 |
| `schedule` | `name`, `cron`, `timezone`, `missed_run` | `post_to` |
| `button` | `app`, `action_ids` | 없음 |

- `app`: 앱 id 대신 용도 이름 `chat`(대화), `approval`(승인), `notify`(알림). 실제 앱 id는 관문 설정이 가짐
- Slack `events`: `app_mention`, `message.channels`, `message.groups`, `message.im`
  - `message.im`만 있는 트리거는 방이 정해져 있지 않으므로 `filter`를 거부. 다른 이벤트가 하나라도 있으면 `filter.channels` 필수
- GitHub `events`: `push`처럼 이벤트 이름, 또는 `pull_request.opened`처럼 `이벤트.동작`
- Jira `events`: `jira:issue_created`처럼 웹훅의 이벤트 이름
- `schedule`
  - `cron`은 5필드만 받음. `@every`, `TZ=`, 주석, 6·7필드 거부. 시간대는 `timezone` 한 곳에만 적음
  - `timezone`은 IANA 이름(`Asia/Seoul`, `UTC`)
  - `missed_run`: `skip`(건너뜀), `run_once`(한 번 따라잡기)
  - `post_to`: 예약 실행에는 원래 스레드가 없으므로 게시할 방을 정의가 정함. `{app, channel}`. 없으면 예약 실행 결과를 게시하지 않음
  - `output.publish: none`이면 `post_to` 거부
- `source`가 다른 트리거의 필드를 섞으면 모르는 필드로 거부

### `config.<이름>` 참조

- 공개 저장소에 방 id와 프로젝트 키가 남지 않도록 `filter.channels`, `filter.projects`, `post_to.channel`은 `config.<이름>`만 받음. Slack 방 id를 직접 적으면 거부
- `filter.repositories`는 `소유자/저장소`와 `config.<이름>` 둘 다, `output.link_hosts`는 호스트 이름과 `config.<이름>` 둘 다 받음
- 값은 런타임 설정의 문자열 목록. `post_to.channel`은 값이 정확히 하나여야 함
- 설정에 없는 이름은 디스패처가 정의 읽기 실패로 처리(#16). 거르기 없이 모두 받는 동작으로 바꾸지 않음

### GitHub Actions에서 도는 봇

- 관문이 이벤트를 받지 않으므로 트리거가 비어 있음. `kind: external`이고 `external.runs_on: github_actions`인 정의만 `triggers: []`를 허용하고, 이 경우 트리거를 적으면 거부
- `output.publish`는 `none`만 허용. 리뷰 댓글은 `post_review_comment` 제안 경로로 나감(ADR-0002)
- `external.workflow`는 Actions OIDC 토큰의 `job_workflow_ref`에서 `@` 앞부분과 비교할 값. `workflow_call`로 불린 경우 `repository`는 부른 저장소를 가리켜 봇 신원으로 쓸 수 없음. 비교 구현은 #41

```yaml
id: review-bot
owner: platform-team
tier: core
enabled: true
kind: external
external:
  runs_on: github_actions
  workflow: bot-loop/review-bot/.github/workflows/review.yml
triggers: []
models:
  - {provider: example-provider, name: finder-model}
  - {provider: example-provider, name: verifier-model}
tools: []
actions: [post_review_comment]
output: {publish: none}
data_scope: internal
budget:
  max_concurrency: 5
  max_runs_per_day: 200
  max_tokens_per_run: 300000
  timeout: 15m
  max_cost_per_day: 30
```

### 호환 규칙

- 선택 필드 추가, enum 값 추가, 한계 완화는 `bot.v1` 안에서 함
- 필드 삭제, 의미 변경, 필수 필드 추가, 한계 축소는 `bot.v2`
- 모르는 필드를 거부하므로 옛 바이너리는 새 필드가 있는 정의를 읽지 못함. 새 필드는 런타임을 먼저 배포한 뒤 정의에서 씀. 순서가 바뀌면 디스패처가 이전 정의를 유지하고 오류를 기록(#16)
- `bot.v2`는 `schema: bot.v2` 필드를 필수로 둠. `schema` 필드가 없는 파일은 `bot.v1`이고, `bot.v1` 검사기는 `schema`를 모르는 필드로 거부

## 공개 인터페이스

패키지 `botdef`, 파일 `botdef/schema.go`.

```go
// Parse는 bot.yaml 한 개를 읽어 bot.v1로 검사한다. file은 오류에 적을 이름이고 파일을 열지 않는다.
func Parse(file string, data []byte) (*Definition, error)

const (
	CodeYAML   = "yaml"
	CodeSchema = "schema"
	CodeDecode = "decode"
)

type Problem struct {
	Code    string // CodeYAML, CodeSchema, CodeDecode
	Path    string // JSON Pointer. 예: /budget/timeout. 문서 전체면 빈 문자열
	Keyword string // CodeSchema일 때 어긴 스키마 키워드. 예: required
	Reason  string
}

type InvalidError struct {
	File     string
	Problems []Problem // 1개 이상. Path, Keyword, Reason 순 정렬, 중복 없음
}

func (e *InvalidError) Error() string // 문제마다 "파일: 경로: 이유" 한 줄
```

`Definition`과 하위 타입은 스키마 필드와 1:1이고 `json` 태그에 스키마 필드 이름을 씀.

| Go 타입 | 필드 |
|---|---|
| `Definition` | `ID`, `Owner`, `Tier`, `Enabled bool`, `Kind`, `Triggers []Trigger`, `Prompt *Prompt`, `Entry`, `Agent *Agent`, `External *External`, `Models []Model`, `Tools []string`, `Actions []string`, `Output`, `DataScope`, `Budget` |
| `Trigger` | `Source`, `App`, `Events []string`, `Filter *Filter`, `Name`, `Cron`, `Timezone`, `MissedRun`, `PostTo *PostTo`, `ActionIDs []string` |
| `Filter` | `Channels`, `Repositories`, `Projects`(모두 `[]string`) |
| `PostTo` | `App`, `Channel` |
| `Prompt` / `Agent` / `External` | `File` / `CLI`, `SandboxPolicy` / `RunsOn`, `Workflow` |
| `Model` / `Output` | `Provider`, `Name` / `Publish`, `MaxChars int`, `LinkHosts []string` |
| `Budget` | `MaxConcurrency int`, `MaxRunsPerDay int`, `MaxTokensPerRun int64`, `Timeout Duration`, `MaxCostPerDay float64`, `MaxStepsPerRun int`, `MaxCostPerRun float64` |

- 형식을 적지 않은 필드는 `string`
- `Duration`은 `struct{ time.Duration }`이고 `UnmarshalJSON`에서 `time.ParseDuration`을 씀
- 스키마를 바꾸거나 검사를 끄는 인자, 환경 변수, 공개 함수는 두지 않음. 다른 스키마를 넘길 수 있으면 `budget` 필수 검사를 우회할 수 있음

### 처리 순서

1. 내장 스키마 컴파일. `sync.OnceValues`로 한 번만 실행
2. `yaml.NewDecoder`로 문서 하나를 `any`로 읽음. 두 번째 `Decode`가 `io.EOF`가 아니면 거부
3. `encoding/json`으로 JSON 변환 뒤 `jsonschema.UnmarshalJSON`으로 다시 읽어 검사. 다른 언어 구현도 같은 JSON 값을 보게 됨
4. `ValidationError`의 말단 원인만 모아 `Problem`으로 바꿈
   - 필수 누락은 빠진 필드마다 하나. `Path`는 빠진 필드의 경로(`/budget/timeout`)
   - 모르는 필드는 필드마다 하나. `Path`는 그 필드, `Keyword`는 `additionalProperties`
   - 하위 스키마 `false`에 걸린 필드의 `Keyword`는 `false`
   - 그 밖은 `ErrorKind.KeywordPath()`의 마지막 값과 `LocalizedString` 문구
5. 같은 JSON을 `DisallowUnknownFields`로 `Definition`에 옮김

### 스키마 내장 방식

- `go:embed`는 패키지 디렉터리 밖(`..`)을 가리킬 수 없어 `botdef`가 `schema/bot.v1.json`을 직접 내장하지 못함
- `botdef/schema.go`의 상수 `schemaJSON`에 파일 내용을 그대로 넣음. 원본은 `schema/bot.v1.json`이고 `TestEmbeddedSchemaMatchesFile`이 바이트 단위로 비교. 스키마에 백틱을 쓰지 않으므로 raw string으로 들어감
- 실행할 때 파일에서 읽는 방식은 바이너리의 Go 타입과 스키마 버전이 어긋날 수 있고 느슨한 스키마로 바꿔 끼울 수 있어 쓰지 않음

### 의존성

| 모듈 | 버전 | 이유 |
|---|---|---|
| `go.yaml.in/yaml/v4` | v4.0.0 | YAML 조직이 관리하는 안정 버전. `gopkg.in/yaml.v3`는 관리 중단, `go.yaml.in/yaml/v3`는 보안 수정만 받음 |
| `github.com/santhosh-tekuri/jsonschema/v6` | v6.0.3 | draft 2020-12 지원, 오류를 구조체로 돌려줌 |
| `golang.org/x/text` | `go mod tidy`가 고른 버전 | 위 모듈의 오류 문구 함수가 `message.Printer`를 받음 |

## 오류 종류와 실패 때 동작

`Parse`는 실패하면 항상 `nil` 정의를 돌려줌. 일부만 채운 정의나 기본값을 채운 정의를 돌려주지 않음.

| 상황 | 돌려주는 오류 | `Code` |
|---|---|---|
| YAML 문법 오류, 같은 키 두 번, 빈 문서, 문서 둘 이상 | `*InvalidError` | `yaml` |
| JSON으로 옮길 수 없는 값(`.nan`, `.inf`) | `*InvalidError` | `yaml` |
| 스키마 위반 | `*InvalidError`. 찾은 문제를 모두 담음 | `schema` |
| 스키마는 통과했지만 Go 타입에 없는 필드이거나 값을 못 옮김 | `*InvalidError`. 스키마와 Go 타입이 어긋난 코드 결함 | `decode` |
| 내장 스키마 컴파일 실패 | `*InvalidError`가 아닌 오류. 정의가 아니라 바이너리 결함이므로 구분 | 없음 |

- 부르는 쪽 동작: `botdef lint`는 문제를 모두 출력하고 종료 코드 1(#2). 디스패처는 이전 정의를 유지하고 오류를 기록(#16)
- 여러 문제가 있으면 한 번에 모두 보고. YAML 오류는 뒤 단계를 실행할 값이 없어 하나만 보고
- `enabled: yes`는 문자열로 읽혀 `/enabled`의 `type` 위반이 됨

## 파일별 변경 목록

| 파일 | 변경 |
|---|---|
| `schema/bot.v1.json` | 새로 만듦. 부록 A를 그대로 씀 |
| `botdef/schema.go` | 새로 만듦. 위 인터페이스와 `schemaJSON` |
| `botdef/schema_test.go` | 새로 만듦. 아래 테스트 |
| `examples/bots/doc-answer/bot.yaml`, `prompt.md` | 새로 만듦. 선언형 질문 답변(부록 B) |
| `examples/bots/deploy-verify/bot.yaml` | 새로 만듦. 처리기형 배포 확인(부록 B) |
| `examples/bots/code-research/bot.yaml`, `prompt.md` | 새로 만듦. 에이전트형 코드 조사(부록 B) |
| `go.mod`, `go.sum` | 의존성 추가 뒤 `go mod tidy` |
| `README.md` | 폴더 표에서 `schema/`와 `botdef/` 상태를 실제로 생긴 부분에 맞춰 수정 |

- 예시의 `prompt.md`는 한두 문장으로 충분. 빈 파일은 두지 않음

## 테스트

- 각 사례는 예시 정의를 읽어 한 곳만 바꾸고 `Path`와 `Keyword`를 함께 단언. 오류 발생만 확인하면 다른 이유로 실패한 사례가 통과함
- `schema/bot.v1.json`에서 컴파일한 스키마와 `schemaJSON` 둘 다에 같은 표를 실행. 비공개 함수 `parse(스키마, file, data)`를 두고 `Parse`와 테스트가 같이 씀

### 안전장치별 테스트

| 안전장치 | 빼는 방법 | 실패해야 하는 테스트 |
|---|---|---|
| 모르는 필드 거부 | 객체 하나의 `additionalProperties: false` 삭제 | `TestUnknownFieldsRejected`. 하위 테스트로 최상위, `prompt`, `agent`, `external`, `models` 항목, `output`, `budget`, 트리거 다섯 종류, `filter` 세 종류, `post_to` 모두 확인 |
| `budget` 필수 | 최상위 `required`에서 `budget` 삭제, 또는 `budget.required`에서 필드 하나 삭제 | `TestBudgetRequired`. 하위 테스트로 `budget`과 필드 다섯 확인 |
| 트리거 1개 이상 | `allOf` 첫 항목 `else`의 `minItems` 삭제 | `TestTriggersMinimum`. `declarative`, `handler`, `agent`, `external`+`temporal`, `external` 필드를 붙인 `handler`가 모두 `/triggers`의 `minItems`로 실패 |
| Actions 예외 범위 | `allOf` 첫 항목 `then`의 `maxItems` 삭제 | `TestTriggersMinimum`의 Actions + 트리거 사례. 같은 테스트에서 Actions + `[]`는 통과 |

- 빼는 변경은 `schema/bot.v1.json`과 `schemaJSON` 양쪽에 함께 적용. 한쪽만 바꾸면 `TestEmbeddedSchemaMatchesFile`이 먼저 실패해 안전장치 테스트를 확인한 것인지 구분되지 않음

### 나머지 테스트

| 테스트 | 확인하는 것 |
|---|---|
| `TestEmbeddedSchemaMatchesFile` | `schemaJSON`과 파일의 바이트가 같음 |
| `TestExamplesPass` | `examples/bots/*/bot.yaml`이 정확히 3개이고 모두 통과, `id`가 디렉터리 이름과 같음 |
| `TestRequiredFields` | 최상위 필수 필드와 조건부 필수 필드(`prompt`, `entry`, `agent`, `external`, `external.workflow`, `filter`)를 하나씩 뺀 표 |
| `TestConditionalFields` | `kind`에 맞지 않는 필드, 모델 유무와 토큰·비용의 관계, `publish: none`과 `max_chars`·`post_to`, Actions의 `publish`, `message.im`의 `filter` |
| `TestValueRules` | `id` 2·3·40·41자와 하이픈·밑줄·줄바꿈, 파일 경로 탈출, `timeout` 경계, 방 id 직접 기입, `@every`와 `TZ=`, 따옴표 친 숫자 |
| `TestJiraAndButtonPass` | 예시에 없는 `jira`, `button` 트리거가 Go 타입까지 옮겨짐 |
| `TestYAMLRejected` | 빈 문서, 주석만 있는 문서, 중복 키, 문서 둘, 문법 오류, `.nan`이 `yaml` 코드로 거부 |

## 검증 명령

```sh
go mod tidy
test -z "$(gofmt -l .)" && go vet ./... && golangci-lint run ./...
go test ./botdef/...
go test -race ./...
```

- 설계 때 버린 작업 사본에서 부록 A 스키마와 부록 B 예시로 시제품을 만들어 위 명령 통과를 확인(Go 1.27.4, golangci-lint 2.15.0, macOS). 시제품은 저장소에 넣지 않음
- 같은 사본에서 `additionalProperties: false` 16곳, `budget` 관련 필수 6곳, `minItems`·`maxItems` 2곳을 하나씩 뺐고, 24번 모두 표에 적은 테스트가 실패

## 확인 못 하는 것

- `config.*` 이름이 실제 설정에 있는지, 방·저장소가 실제로 있는지. 스키마는 이름 형식만 봄
- 이벤트 이름 오타. 형식이 맞으면 통과하고 이벤트가 영영 맞지 않음. #16의 `unrouted` 집계로만 드러남
- cron 필드의 범위(`99 * * * *`)와 없는 시간대 이름. #2가 확인
- `event.v1`의 `type`과 이 정의의 `events`를 비교하는 규칙은 [rt-inbox.md](rt-inbox.md)의 「`type`과 `bot.v1`의 `events`」
- `external.workflow`와 실제 OIDC 토큰의 비교. 실제 Actions 실행이 필요

## 참고

- `go:embed` 경로 제한: https://pkg.go.dev/embed
- draft 2020-12 `additionalProperties`는 같은 스키마 객체의 `properties`만 봄. 그래서 트리거를 `source`별로 나눠 각각 닫음: https://json-schema.org/draft/2020-12/json-schema-core#section-10.3.2.3
- go-yaml 버전별 관리 상태: https://github.com/yaml/go-yaml#choose-your-version
- `gopkg.in/yaml.v3` 관리 중단: https://github.com/go-yaml/yaml/tree/v3
- jsonschema v6: https://github.com/santhosh-tekuri/jsonschema
- Slack 이벤트 이름: https://docs.slack.dev/reference/events/message.im, https://docs.slack.dev/reference/events/app_mention
- Slack `text`는 4,000자 이하 권장, 40,000자를 넘으면 잘림: https://docs.slack.dev/reference/methods/chat.postMessage
- Temporal Schedule의 cron 필드 수, `TZ=` 접두어, `timezone_name`, `catchup_window`: https://github.com/temporalio/api/blob/master/temporal/api/schedule/v1/message.proto
- Actions OIDC 클레임 `job_workflow_ref`, `repository`: https://docs.github.com/en/actions/reference/security/oidc

## 부록 A. `schema/bot.v1.json`

```json
{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "$id": "https://github.com/bot-loop/bot-runtime/schema/bot.v1.json",
  "title": "bot.v1",
  "description": "봇 정의 bots/<id>/bot.yaml의 형식. 필드 추가만 하위 호환이고 삭제와 의미 변경은 bot.v2로 올린다.",
  "type": "object",
  "additionalProperties": false,
  "required": ["id", "owner", "tier", "enabled", "kind", "triggers", "models", "tools", "actions", "output", "data_scope", "budget"],
  "properties": {
    "id": {"$ref": "#/$defs/slug"},
    "owner": {"$ref": "#/$defs/slug"},
    "tier": {"enum": ["domain", "core"]},
    "enabled": {"type": "boolean"},
    "kind": {"enum": ["declarative", "handler", "agent", "external"]},
    "triggers": {"type": "array", "maxItems": 20, "uniqueItems": true, "items": {"$ref": "#/$defs/trigger"}},
    "prompt": {
      "type": "object",
      "additionalProperties": false,
      "required": ["file"],
      "properties": {"file": {"$ref": "#/$defs/file"}}
    },
    "entry": {"$ref": "#/$defs/slug"},
    "agent": {
      "type": "object",
      "additionalProperties": false,
      "required": ["cli", "sandbox_policy"],
      "properties": {
        "cli": {"enum": ["claude-code", "codex"]},
        "sandbox_policy": {"$ref": "#/$defs/slug"}
      }
    },
    "external": {
      "type": "object",
      "additionalProperties": false,
      "required": ["runs_on"],
      "properties": {
        "runs_on": {"enum": ["temporal", "github_actions"]},
        "workflow": {
          "type": "string",
          "maxLength": 255,
          "pattern": "^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_][A-Za-z0-9._-]*/\\.github/workflows/[A-Za-z0-9_][A-Za-z0-9._-]*\\.ya?ml$"
        }
      },
      "if": {"required": ["runs_on"], "properties": {"runs_on": {"const": "github_actions"}}},
      "then": {"required": ["workflow"]},
      "else": {"properties": {"workflow": false}}
    },
    "models": {
      "type": "array",
      "maxItems": 5,
      "uniqueItems": true,
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["provider", "name"],
        "properties": {
          "provider": {"$ref": "#/$defs/slug"},
          "name": {"type": "string", "pattern": "^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$"},
          "reasoning_effort": {"$ref": "#/$defs/name"}
        }
      }
    },
    "tools": {"type": "array", "maxItems": 50, "uniqueItems": true, "items": {"$ref": "#/$defs/name"}},
    "actions": {"type": "array", "maxItems": 20, "uniqueItems": true, "items": {"$ref": "#/$defs/name"}},
    "output": {
      "type": "object",
      "additionalProperties": false,
      "required": ["publish"],
      "properties": {
        "publish": {"enum": ["origin", "none"]},
        "max_chars": {"type": "integer", "minimum": 1, "maximum": 40000},
        "link_hosts": {"type": "array", "maxItems": 50, "uniqueItems": true, "items": {"$ref": "#/$defs/host"}}
      },
      "if": {"required": ["publish"], "properties": {"publish": {"const": "origin"}}},
      "then": {"required": ["max_chars", "link_hosts"]},
      "else": {"properties": {"max_chars": false, "link_hosts": false}}
    },
    "data_scope": {"enum": ["internal", "customer"]},
    "budget": {
      "type": "object",
      "additionalProperties": false,
      "required": ["max_concurrency", "max_runs_per_day", "max_tokens_per_run", "timeout", "max_cost_per_day"],
      "properties": {
        "max_concurrency": {"type": "integer", "minimum": 1, "maximum": 1000},
        "max_runs_per_day": {"type": "integer", "minimum": 1, "maximum": 1000000},
        "max_tokens_per_run": {"type": "integer", "minimum": 0, "maximum": 100000000},
        "timeout": {"type": "string", "pattern": "^([1-9][0-9]{0,3}s|[1-9][0-9]{0,2}m|([1-9]|1[0-9]|2[0-4])h)$"},
        "max_cost_per_day": {"type": "number", "minimum": 0, "maximum": 10000},
        "max_steps_per_run": {"type": "integer", "minimum": 1, "maximum": 10000},
        "max_cost_per_run": {"type": "number", "exclusiveMinimum": 0, "maximum": 10000}
      }
    }
  },
  "allOf": [
    {
      "if": {
        "required": ["kind", "external"],
        "properties": {
          "kind": {"const": "external"},
          "external": {"type": "object", "required": ["runs_on"], "properties": {"runs_on": {"const": "github_actions"}}}
        }
      },
      "then": {"properties": {"triggers": {"maxItems": 0}, "output": {"properties": {"publish": {"const": "none"}}}}},
      "else": {"properties": {"triggers": {"minItems": 1}}}
    },
    {
      "if": {"required": ["kind"], "properties": {"kind": {"const": "declarative"}}},
      "then": {
        "required": ["prompt"],
        "properties": {"models": {"minItems": 1, "maxItems": 1}, "entry": false, "agent": false, "external": false}
      }
    },
    {
      "if": {"required": ["kind"], "properties": {"kind": {"const": "handler"}}},
      "then": {"required": ["entry"], "properties": {"prompt": false, "agent": false, "external": false}}
    },
    {
      "if": {"required": ["kind"], "properties": {"kind": {"const": "agent"}}},
      "then": {
        "required": ["prompt", "agent"],
        "properties": {"models": {"minItems": 1, "maxItems": 1}, "entry": false, "external": false}
      }
    },
    {
      "if": {"required": ["kind"], "properties": {"kind": {"const": "external"}}},
      "then": {"required": ["external"], "properties": {"prompt": false, "entry": false, "agent": false}}
    },
    {
      "if": {"required": ["models"], "properties": {"models": {"type": "array", "maxItems": 0}}},
      "then": {"properties": {"budget": {"properties": {"max_tokens_per_run": {"const": 0}, "max_cost_per_day": {"const": 0}, "max_steps_per_run": false, "max_cost_per_run": false}}}},
      "else": {"properties": {"budget": {"properties": {"max_tokens_per_run": {"minimum": 1}, "max_cost_per_day": {"exclusiveMinimum": 0}}}}}
    },
    {
      "if": {"required": ["output"], "properties": {"output": {"type": "object", "required": ["publish"], "properties": {"publish": {"const": "none"}}}}},
      "then": {"properties": {"triggers": {"items": {"properties": {"post_to": false}}}}}
    }
  ],
  "$defs": {
    "slug": {"type": "string", "pattern": "^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$"},
    "name": {"type": "string", "pattern": "^[a-z][a-z0-9_]{0,63}$"},
    "config_ref": {"type": "string", "pattern": "^config\\.[a-z][a-z0-9_]{0,63}$"},
    "file": {
      "type": "string",
      "maxLength": 200,
      "pattern": "^[A-Za-z0-9_][A-Za-z0-9_-]*(\\.[A-Za-z0-9_-]+)*(/[A-Za-z0-9_][A-Za-z0-9_-]*(\\.[A-Za-z0-9_-]+)*)*$"
    },
    "repository": {
      "type": "string",
      "maxLength": 140,
      "pattern": "^(config\\.[a-z][a-z0-9_]{0,63}|[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_][A-Za-z0-9._-]*)$"
    },
    "host": {
      "type": "string",
      "maxLength": 253,
      "pattern": "^(config\\.[a-z][a-z0-9_]{0,63}|[a-z0-9]([a-z0-9-]*[a-z0-9])?(\\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+)$"
    },
    "slack_app": {"enum": ["chat", "approval", "notify"]},
    "trigger": {
      "type": "object",
      "required": ["source"],
      "properties": {"source": {"enum": ["slack", "github", "jira", "schedule", "button"]}},
      "allOf": [
        {"if": {"required": ["source"], "properties": {"source": {"const": "slack"}}}, "then": {"$ref": "#/$defs/slack_trigger"}},
        {"if": {"required": ["source"], "properties": {"source": {"const": "github"}}}, "then": {"$ref": "#/$defs/github_trigger"}},
        {"if": {"required": ["source"], "properties": {"source": {"const": "jira"}}}, "then": {"$ref": "#/$defs/jira_trigger"}},
        {"if": {"required": ["source"], "properties": {"source": {"const": "schedule"}}}, "then": {"$ref": "#/$defs/schedule_trigger"}},
        {"if": {"required": ["source"], "properties": {"source": {"const": "button"}}}, "then": {"$ref": "#/$defs/button_trigger"}}
      ]
    },
    "slack_trigger": {
      "type": "object",
      "additionalProperties": false,
      "required": ["source", "app", "events"],
      "properties": {
        "source": true,
        "app": {"$ref": "#/$defs/slack_app"},
        "events": {
          "type": "array",
          "minItems": 1,
          "uniqueItems": true,
          "items": {"enum": ["app_mention", "message.channels", "message.groups", "message.im"]}
        },
        "filter": {
          "type": "object",
          "additionalProperties": false,
          "required": ["channels"],
          "properties": {"channels": {"type": "array", "minItems": 1, "uniqueItems": true, "items": {"$ref": "#/$defs/config_ref"}}}
        }
      },
      "if": {"required": ["events"], "properties": {"events": {"items": {"const": "message.im"}}}},
      "then": {"properties": {"filter": false}},
      "else": {"required": ["filter"]}
    },
    "github_trigger": {
      "type": "object",
      "additionalProperties": false,
      "required": ["source", "events", "filter"],
      "properties": {
        "source": true,
        "events": {
          "type": "array",
          "minItems": 1,
          "uniqueItems": true,
          "items": {"type": "string", "maxLength": 100, "pattern": "^[a-z][a-z_]*(\\.[a-z][a-z_]*)?$"}
        },
        "filter": {
          "type": "object",
          "additionalProperties": false,
          "required": ["repositories"],
          "properties": {"repositories": {"type": "array", "minItems": 1, "uniqueItems": true, "items": {"$ref": "#/$defs/repository"}}}
        }
      }
    },
    "jira_trigger": {
      "type": "object",
      "additionalProperties": false,
      "required": ["source", "events", "filter"],
      "properties": {
        "source": true,
        "events": {
          "type": "array",
          "minItems": 1,
          "uniqueItems": true,
          "items": {"type": "string", "maxLength": 100, "pattern": "^(jira:)?[a-z][a-z_]*$"}
        },
        "filter": {
          "type": "object",
          "additionalProperties": false,
          "required": ["projects"],
          "properties": {"projects": {"type": "array", "minItems": 1, "uniqueItems": true, "items": {"$ref": "#/$defs/config_ref"}}}
        }
      }
    },
    "schedule_trigger": {
      "type": "object",
      "additionalProperties": false,
      "required": ["source", "name", "cron", "timezone", "missed_run"],
      "properties": {
        "source": true,
        "name": {"$ref": "#/$defs/slug"},
        "cron": {"type": "string", "maxLength": 100, "pattern": "^[0-9A-Z*,/-]+( [0-9A-Z*,/-]+){4}$"},
        "timezone": {"type": "string", "maxLength": 64, "pattern": "^(UTC|[A-Z][A-Za-z_]+(/[A-Z][A-Za-z0-9_+-]*){1,2})$"},
        "missed_run": {"enum": ["skip", "run_once"]},
        "post_to": {
          "type": "object",
          "additionalProperties": false,
          "required": ["app", "channel"],
          "properties": {"app": {"$ref": "#/$defs/slack_app"}, "channel": {"$ref": "#/$defs/config_ref"}}
        }
      }
    },
    "button_trigger": {
      "type": "object",
      "additionalProperties": false,
      "required": ["source", "app", "action_ids"],
      "properties": {
        "source": true,
        "app": {"$ref": "#/$defs/slack_app"},
        "action_ids": {"type": "array", "minItems": 1, "uniqueItems": true, "items": {"$ref": "#/$defs/name"}}
      }
    }
  }
}
```

## 부록 B. 예시 정의

- #3에서 좁힌 것: `search_docs`는 제공처가 없어 등록부에 없고, `promote_deploy`와 `create_issue`는 ontology 정의의 `proposers.bots`에 예시 봇이 없음. 셋 모두 `[]`로 바꿈

`examples/bots/doc-answer/bot.yaml`

```yaml
id: doc-answer
owner: docs-team
tier: domain
enabled: true
kind: declarative
triggers:
  - source: slack
    app: chat
    events: [app_mention]
    filter:
      channels: [config.doc_answer_rooms]
  - source: slack
    app: chat
    events: [message.im]
prompt:
  file: prompt.md
models:
  - provider: example-provider
    name: example-model
tools: []
actions: []
output:
  publish: origin
  max_chars: 4000
  link_hosts: [github.com]
data_scope: internal
budget:
  max_concurrency: 4
  max_runs_per_day: 500
  max_tokens_per_run: 60000
  timeout: 2m
  max_cost_per_day: 20
```

`examples/bots/deploy-verify/bot.yaml`

```yaml
id: deploy-verify
owner: platform-team
tier: core
enabled: true
kind: handler
entry: deploy-verify
triggers:
  - source: github
    events: [push]
    filter:
      repositories: [config.deploy_config_repositories]
  - source: schedule
    name: weekly-report
    cron: "0 9 * * 1"
    timezone: Asia/Seoul
    missed_run: skip
    post_to:
      app: notify
      channel: config.deploy_report_room
models: []
tools: []
actions: []
output:
  publish: origin
  max_chars: 2000
  link_hosts: [github.com]
data_scope: internal
budget:
  max_concurrency: 2
  max_runs_per_day: 200
  max_tokens_per_run: 0
  timeout: 15m
  max_cost_per_day: 0
```

`examples/bots/code-research/bot.yaml`

```yaml
id: code-research
owner: platform-team
tier: domain
enabled: true
kind: agent
triggers:
  - source: slack
    app: chat
    events: [app_mention]
    filter:
      channels: [config.code_research_rooms]
prompt:
  file: prompt.md
agent:
  cli: claude-code
  sandbox_policy: read-only-repo
models:
  - provider: example-provider
    name: example-model
tools: [read_pull_request]
actions: []
output:
  publish: origin
  max_chars: 4000
  link_hosts: [github.com]
data_scope: internal
budget:
  max_concurrency: 1
  max_runs_per_day: 30
  max_tokens_per_run: 400000
  timeout: 20m
  max_cost_per_day: 30
```
