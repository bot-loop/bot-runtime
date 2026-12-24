-- 봇 하나나 모든 봇('*')에 건 차단. 풀어도 행을 지우지 않아 누가 언제 걸고 풀었는지 남는다.
CREATE TABLE bot_block (
    id          bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    bot_id      text        NOT NULL CHECK (bot_id <> ''),
    scope       text        NOT NULL CHECK (scope IN ('start', 'unapproved')), -- 새 실행, 사람 승인이 없는 동작
    reason      text        NOT NULL CHECK (reason <> ''),
    blocked_by  text        NOT NULL CHECK (blocked_by <> ''), -- 하루 비용 상한에 닿아 멈춘 것은 'budget'
    blocked_at  timestamptz NOT NULL,
    until       timestamptz, -- 없으면 풀 때까지
    released_by text        CHECK (released_by <> ''),
    released_at timestamptz,
    CHECK ((released_by IS NULL) = (released_at IS NULL))
);
CREATE INDEX bot_block_unreleased ON bot_block (bot_id, scope) WHERE released_at IS NULL;

-- moment에 걸려 있는 차단. 디스패처와 예산이 같은 조건을 쓴다.
CREATE FUNCTION bot_block_active(moment timestamptz) RETURNS SETOF bot_block
LANGUAGE sql STABLE AS $$
    SELECT * FROM bot_block WHERE released_at IS NULL AND (until IS NULL OR until > moment)
$$;

-- 진행 중인 실행을 취소한 기록
CREATE TABLE bot_cancel (
    id          bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    bot_id      text        NOT NULL CHECK (bot_id <> ''),
    reason      text        NOT NULL CHECK (reason <> ''),
    canceled_by text        NOT NULL CHECK (canceled_by <> ''),
    canceled_at timestamptz NOT NULL
);
