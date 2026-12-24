-- 객체 저장소에 쓴 claim-check 객체. 객체를 쓰기 전에 행을 넣고 객체를 지운 뒤에 행을 지운다.
CREATE TABLE claim_object (
    key          text        PRIMARY KEY,
    namespace    text        NOT NULL CHECK (namespace <> ''),
    workflow_id  text        NOT NULL CHECK (workflow_id <> ''),
    written_at   timestamptz NOT NULL DEFAULT now(),
    history_gone boolean     NOT NULL DEFAULT false, -- 히스토리가 지워진 것을 정리 작업이 확인함
    check_at     timestamptz NOT NULL DEFAULT now()  -- 정리 작업이 다음에 볼 시각
);
CREATE INDEX claim_object_check_at ON claim_object (namespace, check_at);
