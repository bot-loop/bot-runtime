# 웹훅 관문과 GitHub 수신

- 작업: `rt.github.impl`(#10)
- 앞 계약: [수신 이벤트 event.v1과 inbox 계약](rt-inbox.md), [중복 키](rt-dedupe.md), [bot-deploy 웹훅 인바운드](https://github.com/bot-loop/bot-deploy/blob/main/docs/design/ingress.md)
- 코드: `gateway/server.go`(출처 공통), `gateway/github/`, `cmd/gateway/`, `tools/replay/`

## 처리 순서

1. 본문을 2MiB(`inbox.MaxBodyBytes`)까지 읽음
2. 서명 확인. 여기까지 본문을 해석하지 않음
3. `ping` 응답, 저장소 허용 목록 확인, `event.Received` 만들기
4. `inbox.Put`. 4초 안에 커밋되지 않으면 오류
5. 응답

| 상황 | 응답 | inbox |
|---|---|---|
| 저장, 중복, `jsonb`가 거부한 본문 | 202 `stored`, `duplicate`, `rejected_body` | `Put`의 결과대로 |
| `ping` | 202 `pong` | 없음 |
| 허용 목록 밖 저장소, `repository`가 없는 이벤트(조직·설치 이벤트) | 202 `ignored: ...` | 없음 |
| JSON이 아닌 본문, `X-GitHub-Event` 없음 | 400 | 없음 |
| 서명이 없거나 틀림 | 401 | 없음 |
| 본문이 2MiB 초과 | 413 | 없음 |
| `Put` 오류, 4초 초과 | 503 | 커밋 여부를 모를 수 있음. 다시 보내면 `stored`나 `duplicate` |

- 응답 문구는 GitHub의 전송 기록에 남음. 허용 목록에 저장소를 빠뜨렸는지 거기서 확인
- JSON이 아닌 본문은 저장소 이름을 읽을 수 없어 `rejected_body` 행 대신 400. 웹훅의 Content type을 폼으로 둔 설정 실수가 이 경우이고 GitHub 전송 기록에 실패로 보임
- 503을 받은 delivery를 GitHub은 스스로 다시 보내지 않음. GitHub의 전송 기록에서 다시 보내면 delivery id가 같아 중복 판정이 맞음
- 요청마다 span 하나와 결과별 수를 남김([수신 기록](rt-gw-record.md))

## 결정

### 시간

- 본문 읽기 5초, 저장 4초. GitHub과 경계 프록시가 모두 10초에 끊으므로 그 전에 503으로 답함. 측정값이 아니며 #12의 부하 테스트 뒤에 다시 봄
- 쉬는 연결은 2시간. Envoy의 기본값 [1시간](https://www.envoyproxy.io/docs/envoy/latest/faq/configuration/timeouts)보다 길게 둠. 관문이 먼저 닫는 순간에 프록시가 보낸 웹훅은 실패하고 다시 오지 않음

### 저장소 허용 목록

- `소유자/저장소`를 정확히 적음. 와일드카드는 거부하고, 목록이 비면 시작하지 않음
- 대소문자는 가리지 않음

### 비밀값

- 파일로만 받음. 비어 있으면 시작하지 않음. 빈 비밀값의 서명은 누구나 만들 수 있음
- 비밀값은 하나. 바꿀 때는 관문과 GitHub 설정을 바꾸는 사이의 delivery가 401이 되므로 GitHub의 전송 기록에서 다시 보냄

### DB 접속

- 비밀번호는 파일, 나머지는 libpq 환경 변수(`PGHOST` 등). bot-deploy의 마이그레이션 Job과 같은 방식

## 출처를 더할 때

- `gateway.Webhook`에 경로 이름, 서명 헤더, 비밀값, 본문 해석 함수를 채워 `cmd/gateway`의 `loadConfig`가 목록에 더함. 크기 상한, 서명 확인, 저장 뒤 응답은 `gateway/server.go`가 함
- 서명은 `sha256=<16진수>`만 받음. Jira의 `X-Hub-Signature`도 같은 형식([Jira 웹훅 수신](rt-jira.md))
- 출처가 응답 코드로 성공이나 재시도를 가르면 `AcceptedStatus`(기본 202)와 `IncompleteStatus`(기본 400)를 바꿈. 재시도 횟수를 헤더로 보내면 `RetryHeader`에 적어 로그에 남김

## 안전장치별 테스트

| 안전장치 | 테스트 |
|---|---|
| 서명 확인, 확인 전 본문 해석 금지 | `TestServer_RejectsBadSignature`, `TestWebhook_NotStored` |
| 상수 시간 비교 | `TestSigned_ConstantTime`. 걸린 시간 대신 `hmac.Equal`을 쓰는지 소스로 확인 |
| 저장소 허용 목록 | `TestWebhook_NotStored`, `TestWebhook_RejectsBadAllowlist` |
| 저장 전 2xx 금지 | `TestServer_AnswersAfterPut`, `TestServer_PutTimeout`, `TestRun_StalledDatabaseIsNotAcknowledged` |
| 본문 상한 | `TestServer_BodyLimit` |
| 본문을 보내다 멈춘 연결에 10초 안에 응답 | `TestServer_ReadTimeout` |
| 쉬는 연결을 1시간까지 먼저 닫지 않음 | `TestServer_KeepsIdleConnection` |
| 빈 비밀값 거부 | `TestNewServer_RejectsEmptySecret`, `TestLoadConfig_Rejects` |
| 기본 주소 `127.0.0.1` | `TestLoadConfig` |

- 실제 Postgres를 쓰는 테스트(`TestRun_`으로 시작)는 `cmd/gateway`에 있고 `make itest`가 실행

## 남는 위험

- GitHub 서명은 본문만 덮음. 서명된 요청을 손에 넣은 쪽은 `X-GitHub-Event`와 `X-GitHub-Delivery`를 바꿔 다시 보낼 수 있음. 경계 프록시의 발신 IP 검사가 앞에서 막음

## 남은 것

- 차트와 Compose의 `gateway` 서비스, `bot_runtime` 역할의 표 권한. bot-deploy
- 상태 확인 주소. 배포 쪽에서 필요한 형식이 정해지면 더함
- 비밀값 두 개를 함께 받는 무중단 교체
