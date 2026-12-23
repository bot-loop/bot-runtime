//go:build integration

package inbox

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func advance(t *testing.T, s *Store, consumer string, next int64) {
	t.Helper()
	if err := s.Advance(t.Context(), consumer, next); err != nil {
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
	wantCursor(t, s, ConsumerDispatcher, 0)
	advance(t, s, ConsumerDispatcher, 5)
	advance(t, s, ConsumerDispatcher, 5)
	for _, next := range []int64{4, 0, -1} {
		if err := s.Advance(t.Context(), ConsumerDispatcher, next); !errors.Is(err, ErrCursorBackward) {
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
	execSQL(t, first, "BEGIN")
	execSQL(t, first, "UPDATE inbox_cursor SET last_id = 10 WHERE consumer = 'dispatcher'")
	done := make(chan error, 1)
	go func() { done <- s.Advance(t.Context(), ConsumerDispatcher, 7) }()
	waitBlocked(t, observer, first)
	execSQL(t, first, "COMMIT")
	if err := <-done; !errors.Is(err, ErrCursorBackward) {
		t.Errorf("오류 %v, 기대값 ErrCursorBackward", err)
	}
	wantCursor(t, s, ConsumerDispatcher, 10)
}

func TestCursor_UnknownConsumer(t *testing.T) {
	s := open(t, as("runtime", database(t)))
	if _, err := s.Cursor(t.Context(), "typo"); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("없는 소비자의 커서 읽기 오류 %v", err)
	}
	if err := s.Advance(t.Context(), "typo", 1); err == nil {
		t.Error("없는 소비자의 커서를 옮겼는데 오류가 없음")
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
		return s.Advance(t.Context(), ConsumerDispatcher, page.Next)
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
