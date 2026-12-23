-- 관문이 받은 요청과 envelope의 하루 수. day는 받은 시각의 UTC 날짜.
-- 관문 프로세스마다 자기 행에 누적값을 덮어쓰므로 같은 값을 다시 보내도 수가 늘지 않는다.
CREATE TABLE gateway_receipt (
    day     date   NOT NULL,
    source  text   NOT NULL,
    result  text   NOT NULL CHECK (result IN ('stored', 'duplicate', 'rejected_signature', 'rejected_size',
                                              'rejected_body', 'forwarded', 'ignored', 'error')),
    process text   NOT NULL,
    count   bigint NOT NULL,
    PRIMARY KEY (day, source, result, process)
);
