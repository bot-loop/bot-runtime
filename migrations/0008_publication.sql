-- 게시 하나. 보내기 전에 넣어 같은 출력과 같은 승인 문서를 두 번 게시하지 않는다.
-- external_ref가 없는 행은 보내는 중이거나 결과를 모르는 게시다. 보내지 않은 것이 확실할 때만 행을 지운다.
CREATE TABLE publication (
    key          text        PRIMARY KEY, -- output:<task_id>, proposal:<proposal_id>
    nonce        text        UNIQUE,      -- 승인 문서의 nonce. 승인 없는 게시에는 없다
    bot_id       text        NOT NULL CHECK (bot_id <> ''),
    claimed_at   timestamptz NOT NULL DEFAULT now(),
    external_ref text        CHECK (external_ref <> ''), -- Slack 글의 <방>/<ts>, GitHub 댓글이나 리뷰의 id
    sent_at      timestamptz,
    CHECK ((external_ref IS NULL) = (sent_at IS NULL))
);
