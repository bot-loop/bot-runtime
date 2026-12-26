-- 저장된 적 없는 id까지 커서를 옮기면 나중에 들어올 행까지 읽은 것으로 처리되어 지워질 수 있다.
-- DB는 소비자가 어디까지 읽었는지 모르므로 저장된 가장 큰 id까지만 막는다. 읽은 상한은 Go의 Advance가 막는다.
-- 커서보다 뒤의 행은 정리가 지우지 않으므로 소비자가 읽은 행은 커서를 옮길 때 남아 있다.
CREATE FUNCTION inbox_cursor_beyond() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, pg_temp AS $$
BEGIN
    IF NOT EXISTS (SELECT FROM public.inbox WHERE id >= NEW.last_id) THEN
        RAISE EXCEPTION '저장된 이벤트보다 뒤로 커서를 옮길 수 없음: % % -> %', OLD.consumer, OLD.last_id, NEW.last_id
            USING ERRCODE = 'check_violation', CONSTRAINT = TG_NAME;
    END IF;
    RETURN NEW;
END
$$;
CREATE TRIGGER inbox_cursor_upper BEFORE UPDATE ON inbox_cursor
    FOR EACH ROW WHEN (NEW.last_id > OLD.last_id) EXECUTE FUNCTION inbox_cursor_beyond();
