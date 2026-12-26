//go:build integration

package inbox

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// upTo는 처음부터 next까지 읽은 Page다.
func upTo(next int64) Page { return Page{Next: next, bound: next} }

func putMany(t *testing.T, s *Store, n int) {
	t.Helper()
	for i := range n {
		put(t, s, received(fmt.Sprint("k", i+1)), Stored)
	}
}

func readPage(t *testing.T, s *Store, after int64, limit int) Page {
	t.Helper()
	page, err := s.Read(t.Context(), after, limit)
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func advance(t *testing.T, s *Store, consumer string, next int64) {
	t.Helper()
	if err := s.Advance(t.Context(), consumer, upTo(next)); err != nil {
		t.Fatal(err)
	}
}

func wantCursor(t *testing.T, s *Store, consumer string, want int64) {
	t.Helper()
	if got, err := s.Cursor(t.Context(), consumer); err != nil || got != want {
		t.Errorf("%s 커서 %d, %v. 기대값 %d", consumer, got, err, want)
	}
}

func TestAdvance_RejectsBackward(t *testing.T) {
	s := open(t, as("runtime", database(t)))
	putMany(t, s, 5)
	wantCursor(t, s, ConsumerDispatcher, 0)
	advance(t, s, ConsumerDispatcher, 5)
	advance(t, s, ConsumerDispatcher, 5)
	for _, next := range []int64{4, 0, -1} {
		if err := s.Advance(t.Context(), ConsumerDispatcher, upTo(next)); !errors.Is(err, ErrCursorBackward) {
			t.Errorf("5 -> %d: 오류 %v, 기대값 ErrCursorBackward", next, err)
		}
	}
	wantCursor(t, s, ConsumerDispatcher, 5)
	wantCursor(t, s, ConsumerOntology, 0)
}

// 레플리카 둘이 같은 커서를 옮기면 뒤늦게 끝난 쪽이 앞선 값을 덮지 않는다.
func TestAdvance_ConcurrentKeepsHighest(t *testing.T) {
	db := database(t)
	s := open(t, as("runtime", db))
	first, observer := connect(t, as("runtime", db)), connect(t, as("runtime", db))
	putMany(t, s, 10)
	execSQL(t, first, "BEGIN")
	execSQL(t, first, "UPDATE inbox_cursor SET last_id = 10 WHERE consumer = 'dispatcher'")
	done := make(chan error, 1)
	go func() { done <- s.Advance(t.Context(), ConsumerDispatcher, upTo(7)) }()
	waitBlocked(t, observer, first)
	execSQL(t, first, "COMMIT")
	if err := <-done; !errors.Is(err, ErrCursorBackward) {
		t.Errorf("오류 %v, 기대값 ErrCursorBackward", err)
	}
	wantCursor(t, s, ConsumerDispatcher, 10)
}

// Read가 돌려준 범위 밖의 값은 뒤에 행이 있어도 거부하고 읽지 않은 이벤트를 남긴다.
func TestAdvance_RejectsBeyondRead(t *testing.T) {
	db := database(t)
	s, owner := open(t, as("runtime", db)), connect(t, as("runtime", db))
	day := daysAgo(40)
	addOldPartition(t, owner, day)
	for _, key := range []string{"read", "unread", "last"} {
		putAt(t, s, key, day)
	}
	read := readPage(t, s, 0, 1)
	if read.Next != 1 || len(read.Rows) != 1 {
		t.Fatalf("첫 페이지 %+v, 기대값은 1번 하나", read)
	}
	next := func(page Page, value int64) Page {
		page.Next = value
		return page
	}
	for name, page := range map[string]Page{
		"읽지 않은 다음 행":       next(read, 2),
		"저장된 가장 큰 id":      next(read, 3),
		"저장된 적 없는 id":      next(read, 1<<40),
		"읽은 값보다 작은 값":      next(read, 0),
		"Read를 거치지 않은 값":   {Next: 1},
		"커서를 건너뛰어 읽은 행":    readPage(t, s, 1, 1),
		"커서를 건너뛰어 읽은 빈 결과": readPage(t, s, 1<<40, 1),
	} {
		for _, consumer := range []string{ConsumerDispatcher, ConsumerOntology} {
			if err := s.Advance(t.Context(), consumer, page); !errors.Is(err, ErrCursorBeyondRead) {
				t.Errorf("%s: 오류 %v, 기대값 ErrCursorBeyondRead", name, err)
			}
			wantCursor(t, s, consumer, 0)
		}
	}
	if got := clean(t, s); got.Dropped != nil || len(got.Blocked) != 1 {
		t.Errorf("정리 결과 %+v, 기대값은 읽지 않은 파티션이 막힘", got)
	}

	for _, page := range []Page{read, readPage(t, s, 1, 5), readPage(t, s, 3, 5)} {
		if err := s.Advance(t.Context(), ConsumerDispatcher, page); err != nil {
			t.Errorf("읽은 만큼 %d로 옮기기: %v", page.Next, err)
		}
	}
	wantCursor(t, s, ConsumerDispatcher, 3)
}

// Go를 쓰지 않는 소비자의 UPDATE도 저장된 가장 큰 id를 넘지 못한다.
func TestCursor_UpdateBeyondStoredIsRejected(t *testing.T) {
	db := database(t)
	s, conn := open(t, as("runtime", db)), connect(t, as("runtime", db))
	const update = "UPDATE inbox_cursor SET last_id = $1 WHERE consumer = 'ontology'"
	reject := func(next int64) {
		t.Helper()
		_, err := conn.Exec(t.Context(), update, next)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.ConstraintName != "inbox_cursor_upper" {
			t.Errorf("%d로 옮기기 오류 %v, 기대값은 inbox_cursor_upper 위반", next, err)
		}
	}
	reject(1)
	putMany(t, s, 2)
	last := lastID(t, conn)
	reject(last + 1)
	wantCursor(t, s, ConsumerOntology, 0)
	execSQL(t, conn, update, last)

	// 정리로 행이 모두 지워진 뒤에도 같은 값은 다시 쓸 수 있다.
	execSQL(t, conn, "DELETE FROM inbox")
	execSQL(t, conn, update, last)
	wantCursor(t, s, ConsumerOntology, last)
}

func TestCursor_UnknownConsumer(t *testing.T) {
	s := open(t, as("runtime", database(t)))
	if _, err := s.Cursor(t.Context(), "typo"); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("없는 소비자의 커서 읽기 오류 %v", err)
	}
	if err := s.Advance(t.Context(), "typo", upTo(1)); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("없는 소비자의 커서 옮기기 오류 %v", err)
	}
}

func TestOpen_RequiresCursorTables(t *testing.T) {
	db := database(t)
	execSQL(t, connect(t, as("runtime", db)), "DROP TABLE inbox_cursor, inbox_duplicate")
	_, err := Open(t.Context(), as("runtime", db))
	if err == nil || !strings.Contains(err.Error(), "inbox_cursor.last_id") || !strings.Contains(err.Error(), "inbox_duplicate.count") {
		t.Errorf("0002를 적용하지 않은 DB에서 %v", err)
	}
}

// id를 먼저 받은 넣기가 나중에 커밋돼도 커서가 그 행을 건너뛰지 않는다.
func TestCursor_LateCommitIsNotSkipped(t *testing.T) {
	db := database(t)
	s := open(t, as("runtime", db))
	early, observer := connect(t, as("runtime", db)), connect(t, as("runtime", db))
	addPartition(t, early, utcToday())
	execSQL(t, early, "BEGIN")
	execSQL(t, early, insertSQL, insertArgs("early")...)
	put(t, s, received("late"), Stored)

	var keys []string
	// 소비자 한 주기. 커서부터 읽고 처리한 뒤 커서를 옮긴다.
	step := func() error {
		after, err := s.Cursor(t.Context(), ConsumerDispatcher)
		if err != nil {
			return err
		}
		page, err := s.Read(t.Context(), after, 10)
		if err != nil {
			return err
		}
		for _, row := range page.Rows {
			keys = append(keys, row.Event.DedupeKey)
		}
		return s.Advance(t.Context(), ConsumerDispatcher, page)
	}

	// 경합 재현: 보이는 행만 보고 커서를 옮기면 아직 안 보이는 작은 id를 지나친다.
	visible := scalar[int64](t, observer, "SELECT max(id) FROM inbox")
	if own := scalar[int64](t, early, "SELECT min(id) FROM inbox"); own >= visible {
		t.Fatalf("커밋 전 id %d, 보이는 id %d. 작은 id가 늦게 커밋되는 상황이 아님", own, visible)
	}
	if err := step(); code(err) != "55P03" {
		t.Errorf("앞선 넣기가 열려 있을 때 오류 %v, 기대값 55P03", err)
	}
	wantCursor(t, s, ConsumerDispatcher, 0)

	execSQL(t, early, "COMMIT")
	if err := step(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(keys, []string{"early", "late"}) {
		t.Errorf("처리한 이벤트 %q, 기대값 early, late", keys)
	}
	wantCursor(t, s, ConsumerDispatcher, visible)
}
