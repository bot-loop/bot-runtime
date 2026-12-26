# 출력 검사와 Slack·GitHub 게시

- 작업: `rt.publish.impl`(#28)
- 앞 계약: [작업 메시지 task.v1과 output.v1](rt-task.md), [트리거 라우팅](rt-route.md), [무승인 동작 권한 회수](rt-killswitch.md#무승인-동작-권한-회수), [외부로 나가는 HTTP](rt-egress.md), [페이로드 암호화](rt-codec.md), [승인 문서 v2](https://github.com/bot-loop/bot-approval)
- 코드: `publish/`, `cmd/publisher/main.go`, `migrations/0009_publication.sql`

## 범위 밖

| 항목 | 맡는 이슈 |
|---|---|
| 활동을 부르는 워크플로 | 아래 「남은 것」 |
| 제안 제출, 승인 결과를 받아 `publish.approved`를 부르는 일 | #29 |
| 기록을 내보내는 일 | [실행 기록](rt-record.md)(#30). 게시기는 리뷰의 id를 넘김 |
| `dismiss_review_comment`(되돌리기) | 아래 「남은 것」 |
| 배포 차트, `publication` 표의 `GRANT` | bot-deploy |

## 두 활동

`cmd/publisher`가 `publisher` 큐에서 받음. 모델을 부르지 않고, 워커는 게시 토큰을 갖지 않음

| 활동 | 받는 값 | 승인 문서 | 올리는 곳 |
|---|---|---|---|
| `publish.output` | `task.Task`, `task.Output` | 필요 없음 | 작업을 부른 Slack 방·스레드, GitHub 이슈·PR의 댓글 |
| `publish.approved` | `publish.Approved` | v2 봉투가 있어야 함 | PR 리뷰 하나(`post_review_comment`) |

```go
ctx = workflow.WithActivityOptions(ctx, publish.Options())
err := workflow.ExecuteActivity(ctx, publish.OutputActivity, t, output).Get(ctx, &receipt)     // publish.Receipt
err = workflow.ExecuteActivity(ctx, publish.ApprovedActivity, approved).Get(ctx, &receipt)
```

- `Receipt.Run`은 실행 기록에 더할 값. 아래 「리뷰 id의 기록」
- `Receipt.Ref`는 Slack이면 `<방>/<ts>`, GitHub이면 댓글이나 리뷰의 id. 본문이나 게시 대상이 없어 올리지 않았으면 빈 값

## 게시 대상

- 활동이 받은 작업의 `reply_to`를 쓰지 않음. `event_ref`로 inbox의 이벤트나 정의의 예약을 찾아 라우팅을 다시 하고, `task_id`와 봇이 같은 작업의 대상에 올림
- 다시 만든 작업과 출력을 `task.CheckOutput`으로 비교함. 다른 방·스레드·저장소·PR이나 지워진 출처 표시는 `place` 거부
- 워커가 작업과 출력을 함께 꾸며도 대상은 이벤트가 정한 자리로 남음
- 켜진 정의가 없는 봇은 `bot` 거부. 실행 중에 정의가 바뀌면 지금 정의의 `max_chars`와 `link_hosts`를 씀

## 글 검사

순서대로 적용함. 거부는 아무것도 올리지 않는 것이고, 제거는 그 자리에 「(링크 제거됨)」 같은 글을 남기고 올리는 것

| 검사 | 처리 |
|---|---|
| 정의의 `max_chars`(글자 수) | 넘으면 거부 |
| 보이지 않는 제어·서식 문자 | 지운 뒤 나머지를 검사. 비밀값을 나눠 적는 것을 막음 |
| 비밀값 형식, `password=` 같은 이름 뒤의 값 | 거부 |
| 퍼센트, 16진수, base64로 적은 비밀값 | 풀어서 찾으면 거부 |
| Markdown 이스케이프(`\_`)나 굵게·링크 표시로 나뉜 비밀값 | 이스케이프를 푼 글과 화면에 보이는 글도 같은 규칙으로 검사해 찾으면 거부 |
| 내용을 모르는 긴 인코딩 문자열 | 40자부터, URL의 `?`나 `#` 뒤는 32자부터 거부 |
| `link_hosts` 밖의 링크, `https`가 아닌 주소, 포트나 사용자 이름이 붙은 주소 | 제거. 하위 도메인은 따로 적어야 함 |
| `link_hosts` 밖 호스트의 메일 주소 | 제거. `a@evil\.example`, `a@evil_x.example`, `저장소#1@evil.example`처럼 GitHub이 메일 링크로 만드는 글을 포함 |
| 이미지 | 허용 도메인이어도 제거 |
| 멘션 | Slack의 사용자·그룹·`<!channel>` 문법은 제거. 글자로 적은 `@here`, `@channel`, `@everyone`과 GitHub의 `@이름`은 `@`만 지움. `_@이름_`처럼 앞이 `_`여도 지움 |
| 다른 Slack 방, 다른 저장소의 참조(`소유자/저장소#번호`, `소유자/저장소/issues/번호`, `/pull/번호`, `/discussions/번호`, `소유자/저장소GH-번호`, `@SHA`, 링크) | 제거. GitHub 글은 이스케이프를 섞어 적은 `소유자/저장소\#번호`와 앞뒤에 강조 표시가 붙은 `_소유자/저장소@SHA_`도 제거 |
| 포크 참조 | GitHub 글의 `소유자@SHA`는 제거. `소유자#번호`는 `소유자 #번호`로 띄워 이 저장소의 번호로 바꿈. `PR#12` 같은 글이 흔해 지우지 않음 |
| HTML, 문자 엔티티 | 글자 그대로 보이게 바꿈 |
| 서비스 상한(Slack 40,000자, GitHub 65,536자) | 바꾼 뒤의 길이가 넘으면 거부 |

- GitHub 글은 코드 블록과 인라인 코드 안을 바꾸지 않음. 비밀값은 코드 안에서도 찾음
- 수식은 코드로 보지 않고 멘션, 참조, 주소를 지움. GitHub이 수식 안에서 멘션과 참조를 찾아 링크로 만들기 때문임
  - 대상은 언어가 `math`인 코드 블록과, 한 줄에서 `` $` ``로 열고 `` `$ ``로 닫은 구간. 구간 사이의 글과 다른 인라인 코드도 GitHub이 같은 수식으로 읽음
  - 수식 안에서는 허용한 주소도 지움. 링크가 되지 않고 주소 안의 멘션과 참조가 링크가 됨
  - 구간은 글자만 보고 정함. `` a$`@이름`$ ``처럼 GitHub이 수식으로 읽지 않는 글에서도 코드 안의 `@`가 지워질 수 있음
- `소유자/저장소GH-번호`는 대소문자를 구분하지 않음. `docs/high-1.md`처럼 `gh-숫자`가 든 경로도 GitHub이 `docs/hi`의 이슈로 읽을 수 있어 제거함. 인라인 코드로 적으면 남음
- GitHub 글은 바꾼 뒤 Markdown으로 다시 해석해 링크, 이미지, HTML, 멘션, 다른 저장소 참조가 남았으면 `residue` 거부. 참조형 링크(`[글][a]`)가 여기에 걸림. 이스케이프와 엔티티를 푼 글에서도 같은 것을 찾음
- GitHub 글의 맨 주소는 다음 공백이나 `<`까지를 한 구간으로 검사함. `https`의 대소문자는 구분하지 않음
  - 허용하는 글자는 RFC 3986의 글자에서 대괄호를 뺀 것, `"`, 공백이 아닌 ASCII 밖의 글자. `|`, `>`, `]`, `` ` ``, `\`처럼 다른 글자가 구간 안에 섞이면 구간을 모두 지움. `[글](주소)`와 `<주소>`의 주소도 같은 글자만 받음
  - 구간 끝에 붙은 문장 부호는 주소로 보지 않고 남김
  - 공백 없이 쓴 표의 칸(`|주소|설명|`)이나 `[주소]를`처럼 허용하지 않는 글자 뒤에 글이 붙으면 그 글도 함께 지워짐
- `github.com` 주소는 `//`가 있으면 제거하고 `%2F`를 `/`로 보지 않음. 브라우저가 `..`을 푼 결과와 같게 하기 위함
- GitHub은 링크가 되지 않은 괄호나 코드 표시 뒤까지 주소로 읽음. 허용한 주소가 호스트로 끝나면 `/`를 붙이고, 주소 뒤에 코드나 `/..`이 붙으면 띄움
- 짝이 없는 `` ` ``, 여러 줄에 걸친 인라인 코드, 표의 줄처럼 보이는 곳에서 `|`가 든 인라인 코드는 `` ` ``를 이스케이프하고 보통 글로 검사함. GitHub이 코드의 경계를 다르게 볼 수 있는 자리임
- GitHub 규칙은 강조 표시, 이스케이프, 경계 글자를 앞뒤와 안쪽에 넣은 글과 조각을 무작위로 이은 글을 `POST /markdown`(gfm)으로 그려 확인함. GitHub이 그리는 방식을 바꾸면 다시 확인해야 함
- 32, 40, 64자 16진수는 커밋, trace id, 해시로 보고 통과시킴. 그 길이에 맞춘 16진수 값은 비밀값 형식으로 풀리지 않는 한 찾지 못함
- 오류 문구에 본문의 값을 넣지 않음. 문구가 Temporal 이력에 남음
- 40자와 32자는 설계 값이고 측정값이 아님

### Slack 요청

- `unfurl_links`, `unfurl_media`, `link_names`를 `false`로, `parse`를 `none`으로 보냄. 미리보기는 사람이 누르지 않아도 주소로 요청을 보내므로 비밀값을 붙인 주소가 그대로 새어 나감
- 검사가 만든 링크 밖의 `<`, `>`, `&`는 모두 이스케이프함

## 승인된 리뷰

`publish.approved`가 게시 전에 확인하는 것

1. 봉투의 서명, 만료, 승인 시각부터 30분 상한, 카드 해시, `(action, version)`. bot-approval의 `signature.Verifier`를 씀
2. 액션이 `post_review_comment`이고 봇의 켜진 정의가 `actions`에 갖고 있음
3. 승인자. `task.CheckApprovers`가 외부 글을 읽은 실행의 규칙으로 봄
4. `pr`이 문서의 `target`과, `head_sha`가 `bound_sha`와 같음. 리뷰의 `commit_id`는 `bound_sha`
5. 첨부가 `comments` 하나이고 크기와 SHA-256이 문서와 같음. 줄 지적 30개까지, 모르는 필드가 있으면 거부
6. 제안한 실행을 부른 PR과 문서의 PR이 같음. 작업(`Approved.Task`)을 비울 수 있는 것은 GitHub Actions에서 도는 봇뿐이고, 이때는 서명 전에 확인하는 `pr_of_run` 규칙만 남음
7. 요약과 줄 지적마다 글 검사. 링크는 `github.com`의 같은 저장소만
8. `Blocks.CheckApproval`

- 올린 뒤 리뷰를 다시 읽어 상태, 커밋, 요약, 줄 지적 수를 비교함. 다르면 `publish_readback`, 읽지 못하면 `publish_unconfirmed`
- 허용하는 액션과 버전은 `publish.ReviewDefinition`에 고정함. 발급 쪽이 보낸 정의를 쓰면 카드에 보인 설명과 실행이 달라질 수 있음. `registry/actions.json`의 버전과 다르면 `TestReviewDefinition_Registered`가 실패하고, 그때 두 곳을 함께 고침
- 첨부는 GitHub 리뷰 생성 API의 `comments` 배열 JSON. 필드는 `path`, `start_line`, `start_side`, `line`, `side`, `body`

## 리뷰 id의 기록

`publish.approved`가 실행 기록에 더하는 속성. ontology의 `review_of_pr` 규칙은 이 id와 제안으로 `dismiss_review_comment`의 리뷰를 확인함

| 속성 | 값 |
|---|---|
| `bot.external_ref` | 올린 리뷰의 id. 규칙이 `review_id`와 글자 그대로 비교하므로 문자열. bot-guard의 실행 기록과 같은 이름이고 bot-record 스키마에는 없음 |
| `bot.proposal_id` | 승인 문서의 `proposal_id` |

```go
err := runrecord.Execute(ctx, t, func(ctx workflow.Context) (jsontext.Value, error) {
	var receipt publish.Receipt
	err := workflow.ExecuteActivity(ctx, publish.ApprovedActivity, approved).Get(ctx, &receipt)
	return receipt.Run, err
})
```

- 다시 읽기에 실패하면 오류 details로 넘김. 다음 시도가 리뷰를 읽기 전에 멈춰도 같음. 리뷰는 올라가 있으므로 실패한 실행의 기록에도 id가 남음
- 이미 올린 제안을 다시 부르면 `publication`의 id를 같은 속성으로 넘김
- 올리지 못했거나 올렸는지 모르면 넘기지 않음. 올린 뒤 `publication`에 남기지 못한 때는 `publish_unknown`의 문구에만 id가 있음

## 한 번만 올리기

- 보내기 전에 `publication`에 행을 넣음. 키는 `output:<task_id>`나 `proposal:<proposal_id>`이고 승인 문서의 `nonce`도 고유함. 행을 넣은 시도만 보냄
- Slack과 GitHub의 게시 API에는 중복을 막는 키가 없음. 응답을 받지 못하면 올라갔는지 알 수 없으므로 다시 보내지 않고 사람이 확인함

| 결과 | 행 | 다음 시도 |
|---|---|---|
| 올림 | `external_ref`와 `sent_at`을 채움 | 보내지 않고 같은 `Ref`를 돌려줌. 리뷰는 다시 읽기만 함 |
| 리뷰를 올렸지만 다시 읽지 못함(4xx, 5xx, 연결 실패) | 위와 같음 | 위와 같음. 다시 시도하는 실패는 아래 「다시 읽기의 실패」 |
| 보내지 않은 것이 확실함(보내기의 연결 실패, 속도 제한, 4xx) | 지움 | 다시 보낼 수 있음 |
| 모름(보내기의 5xx, 응답 끊김, 도중에 죽음, 기록 실패) | `external_ref`가 빈 채로 남김 | `publish_unknown` |

- 결과를 모르는 행은 방이나 PR을 보고 정리함. 올라가 있으면 `external_ref`와 `sent_at`을 채우고, 없으면 행을 지운 뒤 활동을 다시 부름

```sql
SELECT key, bot_id, claimed_at FROM publication WHERE external_ref IS NULL AND claimed_at < now() - interval '10 minutes';
```

## 오류

| 종류 | 뜻 | 재시도 |
|---|---|---|
| `publish_rejected` | 검사에 걸림. 문구에 규칙 이름이 있음 | 안 함 |
| `publish_refused` | Slack이나 GitHub이 보내기를 거부함(권한 없음, 없는 방, diff 밖의 줄). 올라간 것이 없음 | 안 함 |
| `publish_not_sent` | 보내지 못함. 속도 제한 포함 | 함 |
| `publish_unknown` | 올라갔는지 모름 | 안 함 |
| `publish_readback` | 올린 리뷰가 보낸 것과 다름 | 안 함 |
| `publish_unconfirmed` | 리뷰를 올렸지만 다시 읽지 못함. 문구에 리뷰 id가 있음 | 실패에 따라 다름 |
| `publish_unavailable` | 게시 전의 DB나 GitHub 읽기 실패 | 함 |

- 속도 제한은 429, 403(`Retry-After`, 남은 수 0, secondary rate limit), Slack의 `ratelimited`. 서비스가 알려 준 시간 뒤에 다시 시도함. 알려 주지 않으면 재시도 정책의 간격
- 최대 6회 시도, 한 번에 3분까지

### 다시 읽기의 실패

| 다시 읽기의 응답 | 재시도 |
|---|---|
| 404 | 함. 올린 직후에는 잠시 뒤 풀릴 수 있음 |
| 속도 제한, 401, 5xx, 연결 실패 | 함 |
| 권한 없는 403, 422 같은 나머지 4xx | 안 함 |

- 어느 쪽이든 끝내 읽지 못하면 `publish_unconfirmed`. 리뷰가 이미 있으므로 다시 승인하지 않고 문구의 id로 PR의 리뷰를 확인함
- 올린 리뷰의 id와 기록은 활동의 heartbeat로 다음 시도에 넘김. 기다리는 사이 승인이 만료되거나 권한이 회수되면 리뷰를 읽지 못하고 끝나지만, 이때도 `publish_rejected` 대신 `publish_unconfirmed`이고 id가 남음

## 설정

환경 변수는 README의 [게시기](../../../README.md#게시기). 정의, 설정, 승인 키는 시작할 때 한 번 읽음. 게시 토큰은 요청마다 파일을 다시 읽어 재시작 없이 교체됨

## 권한

| 대상 | 권한 |
|---|---|
| `publication` | `SELECT`, `INSERT`, `UPDATE`, `DELETE` |
| `inbox`, `bot_block` | `SELECT` |
| Slack 봇 토큰 | `chat:write` |
| GitHub 토큰 | 이슈와 PR의 쓰기 |

## 안전장치별 테스트

| 안전장치 | 테스트 |
|---|---|
| 서명 없는 게시 액션 거부 | `TestPublishApproved_Unsigned`, `TestPublishApproved_Vectors`(공용 벡터 59개) |
| 만료 상한과 `(action, version)` 목록 | `TestNewVerifier`, `TestReviewDefinition_Registered` |
| 다른 방·PR 거부 | `TestPublishOutput_OtherPlace`, `TestPublishOutput_Schedule`, `TestPublishApproved_PullRequestOfRun` |
| 허용 도메인 밖 링크, 이미지, 멘션, 참조 제거 | `TestCheck_Slack`, `TestCheck_GitHub`, `TestCheck_GitHubEvasion`, `TestCheck_GitHubResidue`, `FuzzCheck_Slack` |
| 비밀값과 인코딩된 긴 문자열 거부 | `TestCheck_Secrets`, `TestCheck_NotSecrets`(흔한 긴 글자는 통과) |
| 길이 상한 | `TestCheck_Length` |
| 미리보기 끄기 | `TestSlack_Request` |
| 1회 실행 | `TestPublishApproved_Once`, `TestPublishApproved_NonceOnce`, `TestOnce_Outcomes`, `TestOnce_RecordsAfterCancel`, `TestOnce_OneClaims`(통합), `TestPublishApproved_NonceOncePostgres`(통합), `TestPublishOutput_Postgres`(통합) |
| 첨부 해시와 개수 | `TestPublishApproved_Attachment`, `TestPublishApproved_Rules` |
| 올린 리뷰의 id를 실행 기록에 남김. 다시 읽기에 실패한 실행도 같음 | `TestPublishApproved_RecordsReviewID` |
| 다시 읽기 | `TestGitHub_Readback`, `TestPublishApproved_ReadbackMismatch` |
| 다시 읽기의 실패를 보내기의 거부와 나눔 | `TestPublishApproved_ReadbackFailure`, `TestPublishApproved_ReadbackRecovers`, `TestPublishApproved_PostRefused` |
| 올린 뒤의 시도가 막혀도 리뷰 id를 남김 | `TestPublishApproved_BlockedAfterPost`, `TestPublishApproved_HeartbeatTemporal`(통합) |
| 속도 제한 | `TestSlack_Failures`, `TestGitHub_Failures`, `TestActivities_ErrorTypes` |
| 권한 회수 | `TestPublishOutput_ChecksBody`, `TestPublishApproved_BotAndRevoked`, `TestPublishOutput_Postgres`(통합) |

## 남은 것

- 활동을 부르는 워크플로가 없음. 처리기, 선언형, 게시 활동을 잇는 `task.v1` 워크플로는 [처리기 계약](rt-handler.md#남은-것)의 남은 일과 같음
- 한 실행에서 워커의 기록과 게시의 기록을 합치는 일. `runrecord.Execute`는 기록을 하나만 받으므로 두 활동을 잇는 워크플로가 합쳐야 함
- 온톨로지 `Execution` 객체. ontology에 실행 기록을 받는 API가 없어 `bot.external_ref`가 `Execution.external_ref`로 옮겨지지 않음. 그때까지 `review_of_pr`은 모든 제안을 거부함
- 알림 게시. 초과와 멈춤 알림(`budget_notice`), 버튼 거부 이유를 `response_url`로 보여 주는 일은 이 활동의 입력(`output.v1`)이 아니라 따로 만들어야 함
- 워커가 예약 시각을 꾸미면 새 `task_id`가 되어 예약의 방에 한 번 더 올릴 수 있음. 방은 바뀌지 않음
- `head_sha`가 PR의 지금 head인지는 서명 전에만 확인함. 서명 뒤 새 커밋이 올라오면 리뷰는 승인한 커밋에 달림
- `dismiss_review_comment` 실행. `registry/actions.json`에는 있고 게시기에는 없음
- 두 번 겹쳐 인코딩한 비밀값, 형식이 알려지지 않은 짧은 비밀값은 찾지 못함
