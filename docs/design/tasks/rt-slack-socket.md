# Slack Socket Mode 수신

- 작업: `rt.slack-socket.impl`(#9)
- 앞 계약: [수신 이벤트 event.v1과 inbox 계약](rt-inbox.md), [중복 키](rt-dedupe.md), [웹훅 관문](rt-github.md), [bot-deploy 아웃바운드](https://github.com/bot-loop/bot-deploy/blob/main/docs/design/egress.md)
- 코드: `gateway/slack/`, `gateway/slack/slacktest/`(가짜 Socket Mode 서버), `cmd/gateway/slack.go`

## 처리 순서

1. envelope을 읽고 `type`을 봄. 프레임 상한은 8MiB
2. `events_api`의 `payload`에서 `team_id`, `api_app_id`, `event_id`, `event.type`, `event.channel_type`을 읽음. 본문은 `payload` 바이트 그대로
3. `inbox.Put`. 크기 상한(2MiB)과 중복 판정은 여기서 함
4. 커밋된 뒤 `{"envelope_id": ...}`로 ack

| 상황 | ack | inbox |
|---|---|---|
| 저장, 중복, 2MiB를 넘는 본문, `jsonb`가 거부한 본문 | 함 | `Put`의 결과대로 |
| `Put` 오류, 2초 초과 | 안 함 | 커밋 여부를 모를 수 있음. 다시 오면 `stored`나 `duplicate` |
| 읽지 못한 envelope이나 `payload` | 안 함 | 없음 |
| `interactive` | [버튼 계약](rt-slack-interact.md)대로 | 기록 버튼만 |
| `slash_commands` 등 다른 `type` | 안 함 | 없음 |
| 8MiB를 넘는 프레임 | 안 함 | 없음. 연결이 끊기고 다시 연결 |

- ack하지 않은 이유는 `envelope_id`와 함께 로그에 남음

## 결정

### 시간

- 저장 2초, ack 쓰기 1초. 합이 [Events API](https://docs.slack.dev/apis/events-api/)의 3초를 넘지 않음. [Socket Mode 문서](https://docs.slack.dev/apis/events-api/using-socket-mode)에는 ack 기한이 없어 Events API 기준을 씀
- 2초는 envelope을 읽은 때부터 셈. 저장할 자리를 기다린 시간도 포함
- 연결 하나가 동시에 저장하는 envelope은 16개. 측정값이 아니며 #12의 부하 테스트 뒤에 다시 봄

### 연결

- 관문 프로세스마다 앱당 연결 하나. Slack의 상한이 앱당 10개라 관문 레플리카는 10개 이하로 둠
  - 교체하는 동안 한 프로세스의 연결이 둘이 됨. 레플리카가 정확히 10개면 이때 새 연결이 거절될 수 있어 9개 이하를 권함
- `disconnect`를 받으면 이유와 관계없이 새 연결을 바로 열고, 이전 연결은 Slack이 끊을 때까지 최대 30초 더 받음. 먼저 끊으면 그 사이의 이벤트가 재전송을 기다림
- 30초마다 ping을 보내고 10초 안에 답이 없으면 끊고 다시 연결. 상대가 사라진 연결에서는 읽기가 끝나지 않음
- 주소 발급부터 `hello`까지 10초
- 첫 재연결은 바로, 그 뒤로는 1초부터 두 배씩 30초까지. 절반은 무작위. 연결을 연 뒤 30초가 지나면 처음으로 돌아감. HTTP 429의 `Retry-After`가 더 길면 그만큼 기다림
- 토큰이 폐기돼도 프로세스는 끝나지 않고 계속 시도함. 다른 앱과 웹훅 수신을 함께 멈추지 않기 위함

### 재연결 기록

| 로그 | 필드 |
|---|---|
| `Slack 연결` | `app`(앱 id), `reconnects`(프로세스가 뜬 뒤 다시 연결한 횟수), `num_connections`(Slack이 알려 준 앱의 연결 수) |
| `Slack 다시 연결` | `token_file`, `reason`, `wait` |

- envelope마다의 span과 수는 [수신 기록](rt-gw-record.md). 재연결 횟수는 로그에만 남음

### 종료

- 새 envelope을 받지 않고, 저장하던 것은 저장과 ack까지 마친 뒤 연결을 닫음. 받지 않은 envelope은 ack하지 않았으므로 Slack의 재전송을 기다림

### 비밀값

- 앱 수준 토큰(`xapp-`)만 받음. 봇 토큰을 넣으면 시작하지 않음. 봇 토큰은 게시기만 가짐
- WebSocket 주소의 `ticket`도 비밀값. `net/http`의 오류에는 요청 주소가 들어 있어 원인만 남기고 뺌

### 아웃바운드 프록시

- 주소 발급과 WebSocket이 [`netout`](rt-egress.md)의 클라이언트 하나를 같이 씀. `EGRESS_ALLOW`, `HTTPS_PROXY`, `NO_PROXY`를 따름
- `EGRESS_ALLOW`에 `slack.com`이 없거나 `HTTPS_PROXY`가 `http://<호스트>` 형식이 아니면 시작하지 않음
- WebSocket 호스트는 Slack이 연결할 때 정하므로 시작할 때 검사하지 못함. 목록에 없으면 프록시에 보내지 않고 `Slack 다시 연결`의 `reason`에 호스트를 남긴 뒤 재연결 간격대로 다시 시도함
- 프록시의 거부(4xx)도 끝내지 않고 다시 시도함. 토큰 폐기와 같은 이유
- slack-go의 `socketmode`는 `*http.Client`를 받지 않고 저장 뒤 ack와 연결 교체를 직접 정해야 해서 쓰지 않음. WebSocket은 `github.com/coder/websocket`

### Slack 설정은 선택

- `GATEWAY_SLACK_APP_TOKEN_FILES`가 비면 Slack을 받지 않고, 시작 로그의 `slack_apps`가 0. Slack 앱이 아직 없음(#6)

## 안전장치별 테스트

| 안전장치 | 테스트 |
|---|---|
| 저장 전 ack 금지 | `TestApp_AcksOnlyAfterPut`, `TestRun_SlackEvents` |
| 저장 기한 2초 | `TestApp_PutDeadline`, `TestApp_DeadlineIncludesQueueing`, `TestRun_SlackEvents` |
| 토큰과 `ticket`의 로그 노출 금지 | `TestApp_LogsNoSecrets`, `TestNew_RejectsOtherTokens` |
| 봇 토큰 거부 | `TestNew_RejectsOtherTokens`, `TestLoadConfig_RejectsSlack` |
| 이전 연결을 둔 채 교체 | `TestApp_ReplacesConnectionOnDisconnect` |
| 응답 없는 연결 교체 | `TestApp_ReplacesSilentConnection` |
| 재연결 간격 | `TestApp_BacksOff`, `TestApp_RetryAfter` |
| 종료 때 저장하던 이벤트 | `TestApp_ShutdownFinishesInFlight` |
| 프록시 경유 | `TestSlack_SocketModeThroughProxy`, `TestLoadConfig_RejectsSlack` |
| 허용 호스트 검사 | `TestSlack_RefusesWebSocketHostOutsideAllowlist`, `TestLoadConfig_RejectsSlack` |

- `gateway/slack`의 테스트는 `testing/synctest`의 가짜 시계로 돌아 실제로 기다리지 않음
- 실제 Postgres를 쓰는 `TestRun_SlackEvents`는 `cmd/gateway`에 있고 `make itest`가 실행

## 남은 것

- 실제 Slack 앱으로 확인(#6). ack하지 않은 envelope의 재전송 간격과 횟수, `disconnect` 뒤 이전 연결이 살아 있는 시간은 문서에 없음
- 차트와 Compose의 `gateway` 서비스와 토큰 파일. bot-deploy
