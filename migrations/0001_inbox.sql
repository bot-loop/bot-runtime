-- 관문이 ack 전에 이벤트를 남기는 표. 열 이름은 schema/event.v1.json의 필드 이름과 같다.
-- 적용은 마이그레이션 역할이 하고 서비스 역할은 DDL 권한이 없다.
CREATE TABLE inbox (
    id          bigint      GENERATED ALWAYS AS IDENTITY,
    received_at timestamptz NOT NULL,
    state       text        NOT NULL CHECK (state IN ('stored', 'rejected_size', 'rejected_body')),
    source      text        NOT NULL,
    app         text,
    dedupe_key  text        NOT NULL,
    tenant      text        NOT NULL,
    type        text        NOT NULL,
    body_role   text        NOT NULL,
    body_origin text        NOT NULL,
    traceparent text,
    body        jsonb,
    PRIMARY KEY (id, received_at),
    CHECK ((state = 'stored') = (body IS NOT NULL))
) PARTITION BY RANGE (received_at);

-- 파티션 표의 고유 제약은 파티션 키를 포함해야 해서 날짜가 다른 재전송을 막지 못한다. 중복은 이 표가 막는다.
CREATE TABLE inbox_dedupe (
    source      text        NOT NULL,
    dedupe_key  text        NOT NULL,
    received_at timestamptz NOT NULL,
    PRIMARY KEY (source, dedupe_key)
);

-- UTC 하루치 파티션을 만든다. 이미 있으면 아무것도 하지 않는다.
-- PARTITION OF는 inbox에 ACCESS EXCLUSIVE 잠금을 걸어 수신을 막으므로 표를 따로 만들어 붙인다.
CREATE FUNCTION inbox_add_partition(day date) RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
    name  text := 'inbox_' || to_char(day, 'YYYYMMDD');
    today date := (now() AT TIME ZONE 'UTC')::date;
BEGIN
    IF day IS NULL OR day < today - 1 OR day > today + 7 THEN
        RAISE EXCEPTION '파티션을 만들 수 없는 날짜: %', day;
    END IF;
    PERFORM pg_advisory_xact_lock(1768841839, 2);
    IF to_regclass('public.' || name) IS NOT NULL THEN
        RETURN;
    END IF;
    EXECUTE format('CREATE TABLE public.%I (LIKE public.inbox INCLUDING CONSTRAINTS)', name);
    EXECUTE format('ALTER TABLE public.inbox ATTACH PARTITION public.%I FOR VALUES FROM (%L) TO (%L)',
        name, day::text || ' 00:00:00+00', (day + 1)::text || ' 00:00:00+00');
END
$$;
REVOKE ALL ON FUNCTION inbox_add_partition(date) FROM PUBLIC;
