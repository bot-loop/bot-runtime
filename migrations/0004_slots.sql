-- 실행 중이거나 자리를 기다리는 실행. 실행 수는 따로 적지 않고 running인 행을 센다. expires_at이 지난 행은 회수한다.
CREATE TABLE slot (
    holder     text        PRIMARY KEY,
    bot_id     text        NOT NULL,
    running    boolean     NOT NULL,
    expires_at timestamptz NOT NULL
);
CREATE INDEX slot_running ON slot (bot_id) WHERE running;
CREATE INDEX slot_expires_at ON slot (expires_at);

-- 두 상한에 모두 여유가 있으면 자리를 주고 아니면 대기로 적는다. 자리를 가졌는지 돌려준다.
-- 잠금을 먼저 잡아야 다음 문장이 앞선 호출의 커밋을 본다. 같은 holder로 다시 부르면 가진 자리를 유지한다.
CREATE FUNCTION slot_acquire(bot text, who text, bot_limit integer, total_limit integer, lease interval) RETURNS boolean
LANGUAGE plpgsql AS $$
DECLARE
    granted boolean;
BEGIN
    PERFORM pg_advisory_xact_lock(1768841839, 3);
    DELETE FROM slot WHERE expires_at <= now();
    INSERT INTO slot AS mine (holder, bot_id, running, expires_at)
    SELECT who, bot,
           count(*) < total_limit AND count(*) FILTER (WHERE s.bot_id = bot) < bot_limit,
           now() + lease
      FROM slot s WHERE s.running
    ON CONFLICT (holder) DO UPDATE
       SET running = mine.running OR EXCLUDED.running, expires_at = EXCLUDED.expires_at
    RETURNING mine.running INTO granted;
    RETURN granted;
END
$$;
