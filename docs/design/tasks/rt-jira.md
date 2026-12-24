# Jira 웹훅 수신

- 작업: `rt.jira.impl`(#11)
- 앞 계약: [웹훅 관문과 GitHub 수신](rt-github.md), [수신 이벤트 event.v1과 inbox 계약](rt-inbox.md), [중복 키](rt-dedupe.md)
- 코드: `gateway/jira/`, `cmd/gateway/jira.go`. 크기 상한, 서명 확인, 저장 뒤 응답은 `gateway/server.go`를 그대로 씀
- 근거: [Jira Cloud 웹훅 문서](https://developer.atlassian.com/cloud/jira/platform/webhooks/), [Data Center 웹훅 설정 문서](https://confluence.atlassian.com/adminjiraserver/managing-webhooks-938846912.html). 2026-12-24에 읽음

## 응답

| 상황 | 응답 | Jira Cloud의 재시도 | inbox |
|---|---|---|---|
| 저장, 중복, `jsonb`가 거부한 본문 | 200 `stored`, `duplicate`, `rejected_body` | 없음 | `Put`의 결과대로 |
| 허용 목록 밖 프로젝트, 프로젝트가 없는 이벤트 | 200 `ignored: ...` | 없음 | 없음 |
| JSON 객체가 아닌 본문, `webhookEvent` 없음 | 400 | 없음 | 없음 |
| 서명이 없거나 틀림 | 401 | 없음 | 없음 |
| 본문을 5초 안에 다 받지 못하거나 중간에 끊김 | 408 | 있음 | 없음 |
| 본문이 2MiB 초과 | 413 | 없음 | 없음 |
| `Put` 오류, 4초 초과 | 503 | 있음 | 커밋 여부를 모를 수 있음. 재시도는 `stored`나 `duplicate` |

- 성공은 202가 아니라 200. Jira 문서는 200이 아닌 응답을 모두 실패로 봄
- 본문을 다 받지 못한 요청은 GitHub 경로의 400 대신 408. Jira는 408, 409, 425, 429, 5xx와 연결 실패에만 다시 보내므로 400이면 이벤트를 잃음

## 서명

- `X-Hub-Signature: sha256=<본문의 HMAC-SHA256, 16진수>`. Cloud와 Data Center가 같은 형식
- Jira 문서는 해시 방식이 바뀔 수 있다고 적음. 바뀌면 401이 되고 다시 오지 않으므로 `gateway/server.go`를 먼저 고쳐야 함

## 재시도

- 중복 키는 `X-Atlassian-Webhook-Identifier`. 재시도에서도 같음
- 헤더가 없으면 본문의 SHA-256. Data Center 문서에는 이 헤더가 없음. 본문에 밀리초 `timestamp`가 있어 다른 이벤트는 해시가 다름
- 식별 값은 Jira 사이트 하나 안에서만 고유함. 관문 하나는 사이트 하나만 받음
- `X-Atlassian-Webhook-Retry`가 있는 요청은 관문 로그에 `retry`, `dedupe_key`, 결과를 남김
  - `재시도 수신`의 `result`가 `stored`면 앞선 전송을 저장하지 못한 것, `duplicate`면 저장한 뒤의 응답이 Jira에 닿지 않은 것
  - 저장에 실패한 재시도는 `저장 실패` 로그에 `retry`가 붙음
- 재시도 횟수를 inbox 열로 두지 않음. 중복으로 끝난 재시도는 행이 없어 열에 남길 수 없고, 읽을 소비자도 없음. 마이그레이션은 없음

## 프로젝트 허용 목록

- 본문의 `issue.fields.project.key`를 목록과 글자 그대로 비교. 목록이 비거나 키 형식(`^[A-Z][A-Z0-9_]+$`)이 아니면 시작하지 않음
- 이슈가 없는 이벤트(스프린트, 버전, 사용자, 이슈 연결 등)는 어느 프로젝트인지 확인할 수 없어 버림
- 다른 프로젝트의 이벤트는 웹훅의 JQL로 먼저 줄임. 허용 목록은 JQL이 빠졌을 때와 JQL이 적용되지 않는 이벤트를 막음

## 설정

| 환경 변수 | 값 |
|---|---|
| `GATEWAY_JIRA_SECRET_FILE` | 웹훅 비밀값 파일 |
| `GATEWAY_JIRA_SITE` | 사이트 호스트. `event.v1`의 `tenant`가 됨 |
| `GATEWAY_JIRA_PROJECTS` | 받을 프로젝트 키. 쉼표로 구분 |

- 셋 중 하나라도 비면 관문이 시작하지 않음. 빠진 설정으로 뜨면 Jira가 404를 받고 다시 보내지 않아 이벤트를 잃음
- Jira 웹훅의 `Exclude body`는 끔. 켜면 400
- 워크플로 전환에 붙인 웹훅은 본문에 `webhookEvent`가 없으면 400

## 안전장치별 테스트

| 안전장치 | 테스트 |
|---|---|
| HMAC 검증 | `TestWebhook_Rejects`, `TestServer_RejectsBadSignature`, `TestRun_JiraDelivery` |
| 프로젝트 허용 목록 | `TestWebhook_Allowlist`, `TestWebhook_RejectsBadConfig`, `TestLoadConfig_Rejects` |
| 재시도 중복 | `TestWebhook_StoresGoldenEventOnce`, `TestWebhook_WithoutIdentifier`, `TestRun_JiraDelivery` |
| Jira가 다시 보내는 응답 코드와 재시도 기록 | `TestWebhook_FailureIsRetried` |
| 200 응답 | `TestWebhook_StoresGoldenEventOnce`, `TestServer_StatusOverride` |

- `TestRun_JiraDelivery`는 실제 Postgres를 쓰고 `make itest`가 실행

## 남는 위험

- Jira Cloud의 재시도는 5~15분 간격으로 최대 5회. 관문이 그보다 오래 멈추면 이벤트를 잃음. 30분 넘게 실패가 이어지면 다시 성공할 때까지 이벤트마다 한 번만 보냄
- Data Center 문서에는 재시도 설명이 없음. 503을 받은 이벤트가 다시 온다고 볼 수 없음
- 서명은 본문만 덮음. 서명된 요청을 손에 넣은 쪽은 식별 헤더를 바꿔 다시 저장시킬 수 있음. 경계 프록시의 발신 IP 검사가 앞에서 막음
- Jira 관리 화면에서 응답 문구를 볼 수 있는지는 문서에 없음. 허용 목록에 프로젝트를 빠뜨리면 성공으로만 보임. 버린 수는 [수신 기록](rt-gw-record.md#결과)의 `ignored`

## 확인 못 한 것

- 실제 Jira Cloud와 Data Center의 웹훅. 댓글, 작업 기록, 첨부 이벤트의 본문에 `issue.fields.project.key`가 있는지는 문서에 없음. 없으면 허용 목록 밖으로 버려짐
