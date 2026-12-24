-- 봇의 UTC 하루 사용량. 비용의 단위는 1e-9 USD다.
CREATE TABLE budget_day (
    bot_id    text    NOT NULL,
    day       date    NOT NULL,
    runs      integer NOT NULL DEFAULT 0,
    tokens    bigint  NOT NULL DEFAULT 0, -- 정산한 호출만
    cost_nano bigint  NOT NULL DEFAULT 0, -- 정산하지 않은 호출은 예약한 값
    PRIMARY KEY (bot_id, day)
);

-- day는 실행을 시작한 날이다.
CREATE TABLE budget_run (
    bot_id text NOT NULL,
    run_id text NOT NULL,
    day    date NOT NULL,
    PRIMARY KEY (bot_id, run_id)
);

-- 모델 호출 하나. 보내기 전에 상한을 예약하고 사용량을 받으면 그 값으로 바꾼다.
-- 사용량을 받지 못한 호출은 예약한 값을 그대로 쓴 것으로 친다. day는 예약한 날이다.
CREATE TABLE budget_call (
    bot_id    text    NOT NULL,
    run_id    text    NOT NULL,
    call_id   text    NOT NULL,
    day       date    NOT NULL,
    provider  text    NOT NULL,
    model     text    NOT NULL,
    tokens    bigint  NOT NULL,
    cost_nano bigint  NOT NULL,
    settled   boolean NOT NULL DEFAULT false,
    PRIMARY KEY (bot_id, run_id, call_id),
    FOREIGN KEY (bot_id, run_id) REFERENCES budget_run ON DELETE CASCADE
);

-- 담당 팀에 알릴 초과. 기본 키가 같은 날 같은 이유를 한 번만 남긴다.
CREATE TABLE budget_notice (
    bot_id     text        NOT NULL,
    day        date        NOT NULL,
    reason     text        NOT NULL CHECK (reason IN ('daily_runs', 'daily_cost', 'usage_spike',
                                                      'run_steps', 'run_tokens', 'run_cost')),
    created_at timestamptz NOT NULL DEFAULT now(),
    sent_at    timestamptz,
    PRIMARY KEY (bot_id, day, reason)
);
