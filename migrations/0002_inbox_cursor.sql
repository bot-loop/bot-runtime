-- 소비자가 어디까지 읽었는지. 늦은 커서가 있으면 아직 읽지 않은 파티션을 지우지 않는다.
CREATE TABLE inbox_cursor (
    consumer text   PRIMARY KEY,
    last_id  bigint NOT NULL DEFAULT 0 CHECK (last_id >= 0)
);
-- 한 번도 읽지 않은 소비자도 정리를 막아야 하므로 처음부터 행을 둔다. 소비자를 더하거나 빼는 일은 마이그레이션으로 한다.
INSERT INTO inbox_cursor (consumer) VALUES ('dispatcher'), ('ontology');

-- Go를 쓰지 않는 소비자도 있어 역행은 DB가 거부한다.
CREATE FUNCTION inbox_cursor_backward() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, pg_temp AS $$
BEGIN
    RAISE EXCEPTION '커서를 되돌릴 수 없음: % % -> %', OLD.consumer, OLD.last_id, NEW.last_id
        USING ERRCODE = 'check_violation', CONSTRAINT = TG_NAME;
END
$$;
CREATE TRIGGER inbox_cursor_forward BEFORE UPDATE ON inbox_cursor
    FOR EACH ROW WHEN (NEW.last_id < OLD.last_id) EXECUTE FUNCTION inbox_cursor_backward();

-- 중복으로 버린 수. day는 UTC 날짜다.
CREATE TABLE inbox_duplicate (
    day    date   NOT NULL,
    source text   NOT NULL,
    count  bigint NOT NULL,
    PRIMARY KEY (day, source)
);

-- 모든 행이 30일을 넘긴 파티션과, 그 안에 읽지 않은 행이 있는 소비자.
-- MATERIALIZED가 없으면 날짜 계산이 조인보다 먼저 돌아 다른 표의 이름에서 실패할 수 있다.
CREATE FUNCTION inbox_expired_partitions() RETURNS TABLE (day date, blocked_by text[])
LANGUAGE sql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
    WITH p AS MATERIALIZED (
        SELECT to_date(right(t.relname, 8), 'YYYYMMDD') AS day
          FROM pg_inherits h JOIN pg_class t ON t.oid = h.inhrelid
         WHERE h.inhparent = 'public.inbox'::regclass
    )
    SELECT p.day, ARRAY(
               SELECT c.consumer FROM public.inbox_cursor c
                WHERE EXISTS (SELECT FROM public.inbox i
                               WHERE i.id > c.last_id
                                 AND i.received_at >= p.day::timestamp AT TIME ZONE 'UTC'
                                 AND i.received_at < (p.day + 1)::timestamp AT TIME ZONE 'UTC')
                ORDER BY c.consumer)
      FROM p
     WHERE p.day < (now() AT TIME ZONE 'UTC')::date - 30
     ORDER BY p.day
$$;
REVOKE ALL ON FUNCTION inbox_expired_partitions() FROM PUBLIC;

-- 파티션 하나를 지우고 지웠는지 돌려준다. 30일이 지나지 않았거나 읽지 않은 행이 있으면 지우지 않는다.
-- inbox를 먼저 잠가야 커밋 전인 넣기가 끝난 뒤에 확인한다. 순서를 바꾸면 확인한 뒤에 커밋된 행이 함께 지워진다.
CREATE FUNCTION inbox_drop_partition(target date) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
BEGIN
    LOCK TABLE ONLY public.inbox IN ACCESS EXCLUSIVE MODE;
    IF NOT EXISTS (SELECT FROM public.inbox_expired_partitions() e
                    WHERE e.day = target AND e.blocked_by = '{}') THEN
        RETURN false;
    END IF;
    EXECUTE format('DROP TABLE public.%I', 'inbox_' || to_char(target, 'YYYYMMDD'));
    RETURN true;
END
$$;
REVOKE ALL ON FUNCTION inbox_drop_partition(date) FROM PUBLIC;

-- 30일이 지난 중복 키를 지우고 지운 수를 돌려준다. '30 days'는 세션 시간대의 일광 절약 시간에 따라 길이가 달라진다.
CREATE FUNCTION inbox_delete_expired_keys() RETURNS bigint
LANGUAGE sql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
    WITH gone AS (
        DELETE FROM public.inbox_dedupe WHERE received_at < now() - interval '720 hours' RETURNING 1
    )
    SELECT count(*) FROM gone
$$;
REVOKE ALL ON FUNCTION inbox_delete_expired_keys() FROM PUBLIC;
