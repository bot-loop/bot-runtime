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

// Cursor는 소비자가 처리를 마친 위치다. Read의 after에 넘긴다.
func (s *Store) Cursor(ctx context.Context, consumer string) (int64, error) {
	var last int64
	if err := s.pool.QueryRow(ctx, "SELECT last_id FROM inbox_cursor WHERE consumer = $1", consumer).Scan(&last); err != nil {
		return 0, fmt.Errorf("inbox: 소비자 %q의 커서 읽기: %w", consumer, err)
	}
	return last, nil
}

// Advance는 커서를 Page.Next로 옮긴다. 그 Page를 모두 처리한 뒤에 부른다.
// 다른 값을 넘기면 늦게 커밋된 행을 건너뛸 수 있고, 건너뛴 행은 보관 기간 뒤에 지워진다.
func (s *Store) Advance(ctx context.Context, consumer string, next int64) error {
	tag, err := s.pool.Exec(ctx, "UPDATE inbox_cursor SET last_id = $2 WHERE consumer = $1", consumer, next)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.ConstraintName == "inbox_cursor_forward" {
		return fmt.Errorf("%w: 소비자 %q, 값 %d", ErrCursorBackward, consumer, next)
	}
	if err != nil {
		return fmt.Errorf("inbox: 소비자 %q의 커서 옮기기: %w", consumer, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("inbox: 없는 소비자 %q", consumer)
	}
	return nil
}
