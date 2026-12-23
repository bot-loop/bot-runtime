# Slack 버튼 수신과 승인 전달

- 작업: `rt.slack-interact.impl`(#33)
- 앞 계약: [Slack Socket Mode 수신](rt-slack-socket.md), [event.v1과 inbox](rt-inbox.md), [중복 키](rt-dedupe.md), [승인 게이트 API](https://github.com/bot-loop/bot-approval/blob/main/docs/gate-api.md)
- 코드: `gateway/slack/interactive.go`(버튼 분류, 기록 버튼), `gateway/slack/approvalgate/`(승인 게이트 호출). 설정은 `cmd/gateway/slack.go`, 연결 자리는 `gateway/slack/conn.go`

## 버튼이 가는 곳

`interactive` envelope의 `payload.type`이 `block_actions`이고 `actions`가 하나일 때만 `action_id`로 나눔

| `action_id` | 가는 곳 | ack |
|---|---|---|
| `approval.approve`, `approval.reject` | 승인 게이트 `POST /v1/interactions`. inbox에는 넣지 않음 | 게이트가 누른 결정을 반영했다고 답한 뒤 |
| `GATEWAY_SLACK_RECORD_ACTIONS`에 적은 것 | event.v1로 inbox | 커밋된 뒤 |
| 그 밖 | 없음 | 안 함 |

- `view_submission` 같은 다른 상호작용, `actions`가 없거나 둘 이상인 payload도 어디에도 보내지 않고 ack하지 않음
- 승인 버튼의 이름은 bot-approval의 `card` 패키지에서 가져옴. 기록 버튼의 이름은 정의의 `button.action_ids`와 같은 형식(`^[a-z][a-z0-9_]{0,63}$`)이라 승인 버튼을 기록 버튼으로 적으면 시작하지 않음
- 버튼마다 span 하나와 결과를 남김. 승인 버튼을 넘긴 것은 `forwarded`, ack하지 않은 버튼은 `error`([수신 기록](rt-gw-record.md#결과))
- 어느 앱에서 온 승인 버튼인지는 관문이 보지 않음. 게이트가 `api_app_id`를 승인 앱과 비교해 403 `wrong_app`으로 거부
- 링크 버튼도 누르면 `block_actions`가 옴. 게시기가 `action_id`를 붙인 버튼은 모두 목록에 있어야 함

## 승인 전달

- 본문은 받은 `payload` 바이트 그대로. 누른 사람은 게이트가 `payload.user.id`에서 읽음. 버튼 값이나 다른 필드의 사용자 ID는 쓰지 않음
- 서명은 bot-approval `reqauth`. 호출자 `runtime`
- 다시 시도하지 않음. 사람이 다시 누름

| 게이트의 답 | ack |
|---|---|
| 200 `recorded`, `signed`, `rejected` | 함 |
| 200 `refused`, `duplicate_click` | 함. 그 사람의 승인이 이미 기록돼 있음 |
| 200 `refused`의 나머지(`self_approval`, `rejected`, `already_executed` 등), `failed` | 안 함 |
| 200인데 읽을 수 없거나 모르는 `outcome` | 안 함 |
| 200이 아닌 응답, 리다이렉트, 연결 실패, 2초 초과 | 안 함 |

- 거부와 실패를 ack하지 않는 이유: ack만 보내면 누른 사람에게 아무것도 보이지 않고, 3초 안에 ack하지 않으면 Slack이 오류를 보여 줌([Slack 문서](https://docs.slack.dev/interactivity/handling-user-interaction)). 이유 문구를 보낼 게시기가 아직 없어(#28) 이것이 지금의 오류 응답
- `already_executed`를 성공으로 보지 않는 이유: 거절 버튼에도 나오고, 게이트가 커밋 응답을 잃은 제안도 이 코드로 끝나 새 제안이 필요함

### 시간

- 게이트를 2초까지 기다림. ack 쓰기 1초와 합쳐 Slack의 3초를 넘지 않음
- 게이트는 관문이 끊어도 10초까지 처리를 마침. 오류가 보였지만 승인은 반영됐을 수 있음. 다시 누르면 `duplicate_click`(ack)이나 `already_executed`(오류, 관문 로그에 코드)

### 연결

- `https`만 받음. 루프백 주소만 `http` 허용. 사내 CA는 `GATEWAY_APPROVAL_CA_FILE`
- 내부 서비스라 `HTTPS_PROXY`를 거치지 않고 `EGRESS_ALLOW`에도 적지 않음
- 게이트용 HTTP 클라이언트는 `gateway/slack/approvalgate`에만 있음. [`netout` 밖에서 클라이언트를 만드는 것을 막는 검사](rt-egress.md)에서 이 폴더만 예외(`netout/usage_test.go`의 `internalOnly`). `gateway/slack`의 나머지는 `slack.com`을 부르므로 계속 검사함
- 이 패키지는 클라이언트를 밖에 내주지 않고 설정한 게이트 주소로만 보냄
- 리다이렉트를 따라가지 않음. 서명한 요청이 다른 주소로 감
- 주소를 비우면 승인 버튼을 ack하지 않고 `승인 게이트 설정이 없음` 로그를 남김

## 기록 버튼의 event.v1

| 필드 | 값 |
|---|---|
| `source`, `body_origin` | `slack`, `slack_event`. 스키마는 바꾸지 않음 |
| `type` | `block_actions.<action_id>` |
| `app` | `payload.api_app_id` |
| `tenant` | `payload.team.id`. 조직에 설치한 앱은 `team`이 null이라 `payload.user.team_id` |
| `dedupe_key` | `<api_app_id>:<팀>:<user.id>:<action_id>:<action_ts>`. 상호작용에는 `event_id`가 없음 |
| `body` | `payload` 그대로 |

- `api_app_id`, 팀, `user.id`, `action_ts` 가운데 하나라도 비면 저장하지 않고 ack하지 않음
- 크기 상한을 넘거나 `jsonb`가 거부한 본문은 다른 이벤트처럼 거절로 기록하고 ack
- 본문에 `response_url`이 들어 있음. 이 주소를 아는 쪽은 받은 때부터 30분 동안 5번까지 그 자리에 글을 올릴 수 있음. 이 값을 쓰는 것은 게시기뿐이고 관문은 로그에 남기지 않음

## 안전장치별 테스트

| 안전장치 | 테스트 |
|---|---|
| 모르는 `action_id` 거부 | `TestInteractive_RejectsUnknown` |
| 게이트 실패를 ack하지 않음 | `TestInteractive_AcksOnlyAppliedDecision`, `TestInteractive_GateUnreachable`, `TestInteractive_ApprovalWithoutGate` |
| 게이트 기한 2초 | `TestInteractive_GateDeadline` |
| 게이트가 답하기 전 ack 금지, payload를 고치지 않음 | `TestInteractive_ApprovalGoesToGate` |
| 저장 전 ack 금지 | `TestInteractive_RecordNotAckedWithoutPut` |
| 승인 버튼은 게이트로만, 기록 버튼은 inbox로만 | `TestInteractive_ApprovalGoesToGate`, `TestInteractive_RecordGoesToInbox`, `TestRun_SlackButtons` |
| 인증서 확인, 리다이렉트와 프록시를 쓰지 않음 | `TestInteractive_GateConnection`(`approvalgate`) |
| 게이트 밖을 부르는 코드는 `netout`의 클라이언트만 씀 | `TestExternalClientsComeFromThisPackage`(`netout`) |
| 평문 주소, 빈 키, 잘못된 버튼 이름 | `TestNewInteractive_Rejects`, `TestLoadConfig_SlackInteractive` |

- `TestRun_SlackButtons`는 실제 Postgres를 쓰고 `make itest`가 실행

## 남은 것

- 거부 이유, 승인 진행 수, 처리 결과를 `response_url`로 보여 주는 일. 게시기(#28)가 하고, 관문이 결과를 게시기에 넘기는 방법도 거기서 정함. 지금은 결과가 관문 로그(`승인 버튼 전달`, `버튼을 처리하지 못해 ack하지 않음`)와 게이트의 기록에만 남음
- 정의의 `button` 트리거로 봇을 시작하는 일. 디스패처와 `task.v1`의 `trigger`가 바뀌어야 함. 지금은 맞는 봇이 없는 이벤트가 됨
- `approval-gate`는 TLS를 직접 받지 않음. 다른 호스트에 두면 앞에 TLS를 푸는 프록시가 필요. bot-deploy
- 실제 Slack 앱으로 확인(#6). ack하지 않은 `interactive` envelope을 Slack이 다시 보내는지, Socket Mode에서도 3초 뒤 오류가 보이는지는 문서에 없음
