package inbox

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"
)

// inbox를 읽는 소비자. 행은 migrations/0002_inbox_cursor.sql이 만든다.
const (
	ConsumerDispatcher = "dispatcher"
	ConsumerOntology   = "ontology"
)

// ErrCursorBackward는 저장된 커서보다 앞의 값으로 옮기려 할 때의 오류다.
// 같은 소비자의 다른 프로세스가 먼저 옮긴 것이므로 Cursor로 다시 읽고 이어 간다.
var ErrCursorBackward = errors.New("inbox: 커서를 되돌릴 수 없음")

// ErrCursorBeyondRead는 Read가 돌려준 범위 밖으로 커서를 옮기려 할 때의 오류다.
// 읽지 않은 행을 지나치면 보관 기간 뒤에 지워지므로 커서를 그대로 둔다.
var ErrCursorBeyondRead = errors.New("inbox: 읽지 않은 이벤트를 지나 커서를 옮길 수 없음")

// Cursor는 소비자가 처리를 마친 위치다. Read의 after에 넘긴다.
func (s *Store) Cursor(ctx context.Context, consumer string) (int64, error) {
	var last int64
	if err := s.pool.QueryRow(ctx, "SELECT last_id FROM inbox_cursor WHERE consumer = $1", consumer).Scan(&last); err != nil {
		return 0, fmt.Errorf("inbox: 소비자 %q의 커서 읽기: %w", consumer, err)
	}
	return last, nil
}

// Advance는 커서를 page.Next로 옮긴다. Read가 돌려준 page를 모두 처리한 뒤에 부른다.
// Next를 바꾼 page나 저장된 커서보다 뒤에서 읽기 시작한 page는 ErrCursorBeyondRead로 거부한다.
func (s *Store) Advance(ctx context.Context, consumer string, page Page) error {
	if page.Next != page.bound {
		return fmt.Errorf("%w: 소비자 %q, 값 %d, 읽은 상한 %d", ErrCursorBeyondRead, consumer, page.Next, page.bound)
	}
	tag, err := s.pool.Exec(ctx, "UPDATE inbox_cursor SET last_id = $2 WHERE consumer = $1 AND last_id >= $3",
		consumer, page.bound, page.after)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.ConstraintName == "inbox_cursor_forward" {
		return fmt.Errorf("%w: 소비자 %q, 값 %d", ErrCursorBackward, consumer, page.bound)
	}
	if err != nil {
		return fmt.Errorf("inbox: 소비자 %q의 커서 옮기기: %w", consumer, err)
	}
	if tag.RowsAffected() == 0 {
		last, err := s.Cursor(ctx, consumer) // 없는 소비자면 여기서 오류가 난다
		if err != nil {
			return err
		}
		return fmt.Errorf("%w: 소비자 %q, 커서 %d, 읽기 시작한 위치 %d", ErrCursorBeyondRead, consumer, last, page.after)
	}
	return nil
}
