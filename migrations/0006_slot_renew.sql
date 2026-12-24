-- 실행 중인 자리의 임대를 늘리고, 늘렸는지 돌려준다. 끝난 임대는 행이 남아 있어도 늘리지 않는다.
-- Go가 아닌 워커(ui-qa)도 부른다. 그 역할은 slot 표의 권한 없이 이 함수의 실행 권한만 받는다.
CREATE FUNCTION slot_renew(who text, lease interval) RETURNS boolean
LANGUAGE sql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
    WITH renewed AS (
        UPDATE public.slot SET expires_at = now() + lease
         WHERE holder = who AND running AND expires_at > now()
        RETURNING 1
    )
    SELECT EXISTS (SELECT FROM renewed)
$$;
REVOKE ALL ON FUNCTION slot_renew(text, interval) FROM PUBLIC;
