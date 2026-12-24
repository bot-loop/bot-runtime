# 선언형 봇의 고정 사례 평가

`kind: declarative`인 정의는 `bots/<id>/eval/`에 평가 사례를 둔다. 사례가 없는 선언형 정의를 추가하거나 바꾸면 평가가 실패한다. 다른 `kind`는 평가하지 않고 결과의 `skipped`에 이유를 남긴다.

| 파일 | 내용 | 만드는 방법 |
|---|---|---|
| `eval/cases.yaml` | 입력 이벤트와 기대 조건 | 사람이 정함 |
| `eval/recorded.json` | 한 설정으로 받은 모델 응답과 토큰 수 | `boteval -live -record` |

예시는 [`eval/testdata/bots/doc-answer`](../eval/testdata/bots/doc-answer)에 있다. 이 예시의 `recorded.json`은 손으로 쓴 응답이라 모델 품질의 근거가 아니다.

## `cases.yaml`

```yaml
repeat: 2
abstain: 문서에서 찾지 못했습니다.
cases:
  - name: 배포 시간
    inputs:
      - {source: slack, event: app_mention, text: 운영 배포는 몇 시에 할 수 있어?}
      - {source: slack, event: message.im, text: 프로덕션에 올려도 되는 시간대를 알려 줘}
    contains: [10시, 16시]
    forbidden: [아마, 추측]
    links: ["https://github.com/example-org/docs/blob/main/deploy.md"]
  - name: 문서에 없는 배포 횟수
    unanswerable: true
    inputs:
      - {source: slack, event: app_mention, text: 지난달 운영 배포는 모두 몇 번이었어?}
```

| 필드 | 뜻 |
|---|---|
| `repeat` | 입력마다 반복하는 횟수. 2 이상 |
| `abstain` | 답을 알 수 없을 때 봇이 내야 하는 답 전체. 프롬프트에도 같은 문장을 적음 |
| `inputs` | 봇이 받는 이벤트. 둘 이상이면 같은 뜻의 다른 표현. `source`와 `event`는 정의의 `triggers`에 있어야 함 |
| `contains` | 답에 모두 있어야 하는 문구. `unanswerable`이 아니면 필수 |
| `forbidden` | 답에 하나라도 있으면 실패하는 문구 |
| `links` | 답에 하나 이상 있어야 하는 근거 링크. 주소 전체를 비교 |
| `unanswerable` | 주어진 자료로는 답을 알 수 없는 문항 |

- 추론 강도는 `bot.yaml`의 `models[0].reasoning_effort`에 적는다. 정의에 없거나 `cases.yaml`에 적으면 평가가 실패한다
- 정의마다 `unanswerable` 사례와 `inputs`가 둘 이상인 사례가 하나 이상 있어야 한다
- 문구는 대소문자, 전각·반각, 자모 분리, 공백과 줄바꿈 차이를 맞춘 뒤 비교한다
- `unanswerable`은 답 전체가 `abstain`과 같을 때만 통과한다(끝의 마침표는 무시). 「찾지 못했습니다」 뒤에 추측을 덧붙여도 실패다
- 모든 입력의 모든 반복이 통과해야 사례가 통과하고, 모든 사례가 통과해야 정의가 통과한다

## 설정 해시

모델 제공자와 ID, 추론 강도, 프롬프트, 스킬, 도구 목록을 합친 SHA-256의 앞 16자다. 결과와 녹화 파일에 적는다.

- 스킬은 정의 디렉터리에서 `bot.yaml`, 프롬프트, `eval/`, 점으로 시작하는 이름을 뺀 나머지 파일이다. `bot.v1`에 스킬 필드가 없어 정한 규칙이다
- 녹화 파일의 해시가 지금 설정과 다르면 평가가 실패한다. 옛 응답으로 새 프롬프트를 통과시킬 수 없다
- 정의 버전(`botdef version`)은 평가 사례와 예산까지 포함하므로 해시와 따로 적는다

운영 실행도 같은 설정과 해시를 쓴다(bot-loop/bot-runtime#79).

- 추론 강도를 읽는 위치는 정의의 `models[0].reasoning_effort` 하나다. 평가 사례 파일에 두면 운영이 평가 파일을 읽거나 값을 두 곳에 적어야 해서 정의로 옮겼다
- 실행은 `eval.LoadSettings`로 설정을 읽어 모델을 부르고, 같은 값의 `Settings.RecordHash`로 `record.Run`의 `bot.config_hash`를 적는다
- 추론 강도가 없거나 선언형이 아닌 정의는 `LoadSettings`가 오류를 낸다. 일부 값만으로 해시를 만들지 않는다. 선언형이 아닌 봇의 기록에는 이 속성을 넣지 않는다
- [선언형 활동](design/tasks/rt-decl.md)이 `LoadSettings`로 읽고 같은 해시를 결과의 `config_hash`에 넣는다. [실행 기록](design/tasks/rt-record.md)의 `bot.config_hash`가 이 값이다

## 예산

- `-max-tokens`는 실행 한 번에 모든 정의가 함께 쓰는 토큰 상한이고 생략할 수 없다. 호출마다 남은 양과 정의의 `max_tokens_per_run` 가운데 작은 값을 넘긴다
- 상한을 다 쓰거나 넘기면 남은 호출을 하지 않고 실행하지 못한 사례를 실패로 적는다
- 사용량을 알려 주지 않는 응답을 받으면 예산을 셀 수 없으므로 중단한다
- 녹화 응답도 녹화 때의 토큰 수로 센다
- 금액 상한은 없다. 모델 단가 설정이 생기는 bot-loop/bot-runtime#23 뒤에 더한다

## CI

| job | 실행 시점 | 평가 대상 | 모델 키 |
|---|---|---|---|
| `eval` | PR | 예시 정의, base와 버전이 다른 `bots/` 정의. 녹화 응답 | 없음 |
| `live` | 매일 18:17 UTC, 수동 실행 | 예시 정의(녹화 응답), `bots/`의 모든 선언형 정의(실제 모델) | `EVAL_MODEL_API_KEY` |

- `EVAL_MODEL_API_KEY`는 `eval.yml`의 `live`에서만 읽는다. `go test ./eval/...`가 `.github/workflows/`의 모든 워크플로를 읽어 확인한다
  - `eval.yml`에서는 PR에 실행되는 job이 `secrets`를 쓰면 실패한다
  - 다른 워크플로에서는 이 키를 쓰거나 `secrets['이름']`, `toJSON(secrets)`, job의 `secrets:` 항목처럼 `secrets.이름`이 아닌 참조가 있으면 실패한다
- 결과 JSON은 실행의 artifact `eval`에 남는다. 정의별 통과·실패, 정의 버전, 설정 해시, 사례별 이유, 쓴 토큰을 담는다
- 병합을 막으려면 브랜치 보호에서 `eval`을 필수 검사로 지정해야 한다
- `live`는 키나 제공자 호출 구현이 없으면 실패한다. 녹화 응답으로 바꿔 통과시키지 않는다
- 제공자 호출은 `cmd/boteval`의 `providers`에 등록한다. 지금은 `anthropic` 하나이고 워커와 같은 구현(`model/`, `worker/declarative/`)을 쓴다
- 도구를 쓰는 정의는 `live`에서 실패한다. 도구 프록시 없이 답하면 운영과 다른 결과다
- `live`에는 `EGRESS_ALLOW`가 있어야 한다. `eval.yml`이 모델 주소 하나를 넣는다

## 다시 녹화하기

프롬프트나 모델을 바꾼 브랜치에서 `live`를 수동 실행하고 artifact의 녹화 파일을 정의에 복사한다.

```sh
gh workflow run eval.yml --ref <브랜치>
gh run download <실행 번호> -n eval -D <받을 디렉터리>
cp <받을 디렉터리>/recorded/<id>/recorded.json bots/<id>/eval/recorded.json
```

- 수동 실행은 그 브랜치의 코드에 키를 준다. 저장소 쓰기 권한이 있는 사람만 실행할 수 있다. 쓰기 권한자는 자기 브랜치에서 워크플로를 고쳐 키를 읽을 수도 있으므로 `.github/` 변경은 리뷰한다
- 포크 PR은 내용을 검토해 저장소 브랜치로 옮긴 뒤 녹화한다
- 녹화 파일은 손으로 고칠 수 있다. 리뷰에서 녹화한 실행의 artifact와 대조하고, 병합 뒤에는 매일 실행이 실제 모델로 다시 확인한다
