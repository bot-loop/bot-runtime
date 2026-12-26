# inbox 읽기와 트리거 라우팅

- 작업: `rt.route.impl`(#16)
- 앞 계약: [봇 정의 bot.v1](rt-def-schema.md), [event.v1과 inbox](rt-inbox.md), [소비자 커서](rt-dedupe.md#소비자-커서), [task.v1](rt-task.md)
- 코드: `dispatch/index.go`(정의와 설정 읽기, 색인), `dispatch/route.go`(이벤트를 작업으로), `cmd/dispatcher/main.go`(`preview`)

## 범위 밖

| 항목 | 맡는 이슈 |
|---|---|
| 워크플로 시작, 커서 옮기기, Temporal이 멈췄을 때의 대기 | #17. [계약](rt-wfid.md) |
| 작업 큐 이름 | #18 |
| 128KiB를 넘는 본문 | #20 |
| 예약, 버튼 트리거 | #31, #33 |
| 디스패처 배포(차트, 설정 파일 넣기, 정의 갱신) | bot-deploy |

## 설정 파일

공개 저장소에 두지 않는 값을 JSON 파일 하나로 받음. 모르는 필드와 중복 키는 거부

```json
{
  "slack_apps": {"chat": "A0EXAMPLE", "notify": "A0EXAMPL2"},
  "values": {
    "doc_answer_rooms": ["C0EXAMPLE"],
    "deploy_config_repositories": ["example-org/deploy"],
    "deploy_report_room": ["C0REPORT"]
  }
}
```

- `slack_apps`: 정의의 `app`(용도 이름) → Slack 앱 id. 이벤트의 `app`과 비교
- `values`: 정의의 `config.<이름>` → 값 목록. `filter`, `post_to.channel`, `output.link_hosts`에 적용
  - `config.` 뒤에 점이 더 있으면 호스트 이름으로 봄(`config.example.com`)
- 켜진 정의가 쓰는 이름이 설정에 없거나 `post_to.channel`의 값이 하나가 아니면 읽기 실패. 꺼진 정의는 확인하지 않음
- 빈 목록은 받을 방이 없다는 뜻

## 이벤트를 나누는 순서

1. 색인에서 출처, Slack 앱 id, 타입이 맞는 트리거를 찾음. 꺼진 정의는 색인에 없음
   - GitHub 이벤트 이름만 적은 트리거(`pull_request`)는 모든 동작을 받음
2. 봇이 쓴 글이면 버림
3. 트리거의 `filter`에 이벤트의 방·저장소·프로젝트가 있는지 확인. 저장소만 대소문자를 구분하지 않음
   - 방을 읽지 못하면 맞지 않는 것으로 봄
   - `filter`가 없는 트리거는 스키마가 `message.im`만 있을 때 허용한 것뿐. `message.im`을 다른 이벤트와 함께 적으면 개인 메시지도 `filter`를 거침
4. 맞는 봇마다 `task.FromEvent`로 작업을 만듦. 트리거 여럿에 맞아도 봇마다 하나

### 봇이 쓴 글

| 출처 | 판단 | 방·저장소·프로젝트 |
|---|---|---|
| Slack | `event`, `event.message`, `event.previous_message` 중 하나에 `bot_id`가 있거나 `user`가 `USLACKBOT` | `event.channel` |
| GitHub | `comment.user`나 `review.user`의 `type`이 `Bot`. 본문에 `issue`, `pull_request`, `discussion`이 있으면 `sender.type`이 `Bot`인 것도 포함 | `repository.full_name` |
| Jira | `user.accountType`이나 `comment.author.accountType`이 `app` | `issue.fields.project.key` |

- 봇 글에 링크 미리보기가 붙거나 봇이 글을 고치면 Slack이 `message_changed`를 따로 보냄. 안쪽 글까지 봐야 자기 글에 다시 반응하지 않음
- GitHub의 `push`, `workflow_run`처럼 글이 없는 이벤트는 봇이 일으켜도 받음. 이미지 태그 커밋을 봇이 올리는 저장소에서 `deploy-verify`가 돌아야 함
- 사람 계정으로 도는 봇은 구분하지 못함(GitHub `type: User`, Jira `accountType: atlassian`). Jira 서버판 웹훅에 `accountType`이 있는지는 [미확인]

### 작업에 넣는 값

- `deadline`은 `received_at` + 1시간(`MaxWait`) + 정의의 `timeout`. 1시간은 설계 값이고 측정값이 아님. 실행은 `deadline` − `timeout`까지 [자리를 기다림](rt-slots.md#대기)
- `traceparent`는 이벤트의 값 그대로. 관문이 남기지 않은 이벤트는 새로 만들어 같은 이벤트의 봇들이 함께 씀
  - 앞 계약은 디스패처 span의 값을 정했지만 디스패처가 span을 내보내지 않음. 없는 span을 부모로 적지 않으려고 관문 span을 그대로 이음

## 작업이 되지 않은 이벤트

| 로그 | 뜻 | 필드 |
|---|---|---|
| `unrouted` | 맞는 봇이 없음. 정의의 이벤트 이름 오타도 여기에 나타남 | `source`, `type`, `count` |
| `bot_author` | 봇이 쓴 글이라 버림 | 같음 |
| `rejected`(`ERROR`) | 봇은 맞았지만 다시 해도 작업을 만들 수 없음(128KiB 초과, `task.v1` 위반, 본문 형식) | `inbox_id`, `bot_id`, `body_bytes`, `error` |

- 셋 모두 커서를 넘김. 한 이벤트의 거절이 다른 봇의 작업을 막지 않음
- 본문을 읽지 못한 이벤트는 방을 알 수 없어 출처·앱·타입이 맞는 봇이 모두 대상
  - 대상 봇의 등급과 관계없이 `error`에 본문의 값을 적지 않고 오류 종류만 적음(`필드 타입이 다름`, `필드 이름이 겹침`, `JSON 문법 오류`)
  - 조사는 `inbox_id`, `body_bytes`, 오류 종류로 함
- 본문을 읽은 이벤트는 대상 봇 가운데 하나라도 `customer`면 `internal` 봇의 기록까지 모두 `error`에 스키마 이름만 적음. 이유에 본문의 값이 들어갈 수 있음
- `Result.Log`는 커서를 옮긴 뒤에 부름. 먼저 부르면 다시 읽은 이벤트를 두 번 셈

## 정의 다시 읽기

- `preview`는 30초마다 `Reload`를 부름. 봇마다의 `botdef.Version`, `runtime.yaml`, 설정 파일이 모두 같으면 아무것도 하지 않음
- 다르면 `botdef.Lint`를 거쳐 색인을 새로 만듦. 하나라도 실패하면 이전 색인을 그대로 쓰고 오류를 기록. 고칠 때까지 30초마다 다시 기록됨
- 처음 읽기가 실패하면 시작하지 않음
- 색인을 만든 뒤 파일을 한 번 더 비교해 그 사이에 바뀌었으면 버림. 버전과 내용이 다른 정의로 실행이 기록되는 것을 막음
- `-bots` 경로의 마지막 디렉터리와 그 안에는 심볼릭 링크를 쓸 수 없음. 링크를 바꿔 끼우는 배포는 `<링크>/bots`처럼 링크의 하위 디렉터리를 넘김
- macOS에서는 링크를 바꿔 끼우는 순간의 읽기가 `invalid argument`(`EINVAL`)로 실패할 때가 있음. 이때도 오류를 돌려주고 이전 색인을 유지함. 테스트는 이 오류를 macOS에서만 허용함
- 정의 300개 기준 바뀐 것이 없을 때 81ms, 있을 때 285ms(2026-12-24, Apple M3 Pro, macOS, `go test ./dispatch -run '^$' -bench Reload300`)

## `dispatcher preview`

```sh
DATABASE_URL=<접속 문자열> go run ./cmd/dispatcher preview -bots bots -settings <설정 파일>
```

- 저장된 커서 뒤의 이벤트를 나눈 결과를 로그로 냄. 작업을 시작하지 않고 커서도 옮기지 않아 켜 두어도 이벤트를 잃지 않음
- 정의를 켜기 전에 실제 이벤트가 어느 봇으로 가는지 볼 때 씀. 본문은 로그에 남기지 않음
- 필요한 DB 권한은 `inbox`와 `inbox_cursor`의 `SELECT`

## 안전장치별 테스트

| 안전장치 | 테스트 |
|---|---|
| 봇 글 무시 | `TestRoute_IgnoresBotAuthor` |
| 꺼진 정의 무시 | `TestRoute_300Definitions`, `TestOpenDefinitions_DisabledNeedsNoSettings` |
| 정의에 없는 방·저장소·프로젝트 거부 | `TestRoute_300Definitions`, `TestRoute_Places` |
| 읽기 실패 때 이전 정의 유지 | `TestReload`, `TestReload_WhileSwapping`, `TestFollow` |
| 읽는 도중 바뀐 정의 거부 | `TestReload_WhileSwapping` |
| 설정에 없는 이름 거부 | `TestOpenDefinitions_Rejects` |
| 봇마다 한 번 | `TestRoute_OncePerBot` |
| `customer` 본문의 값을 기록하지 않음 | `TestRoute_RejectedHidesCustomerBody`, `TestRoute_Rejected` |
| 읽지 못한 본문의 값을 기록하지 않음 | `TestRoute_RejectedUnreadableBody` |
| `preview`가 커서를 옮기지 않음 | `TestPreview_ReadsAfterCursorAndLeavesIt`(통합) |

## 남은 것

- `unrouted` 수를 표나 지표로 모으는 일. 지금은 로그뿐
- Slack `message_changed`, `channel_join`처럼 새 글이 아닌 `message` 이벤트. 사람이 일으킨 것은 `message.channels`를 받는 봇에 그대로 감. 정의에 `subtype`을 고르는 필드가 없음
- 실제 Slack·GitHub·Jira 본문으로 봇 글 판단 확인
