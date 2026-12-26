//go:build integration

package inbox

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func daysAgo(n int) time.Time { return utcToday().AddDate(0, 0, -n) }

// addOldPartition은 inbox_add_partition이 받지 않는 지난 날짜의 파티션을 만든다.
func addOldPartition(t *testing.T, owner *pgx.Conn, day time.Time) {
	t.Helper()
	name := "inbox_" + day.Format("20060102")
	execSQL(t, owner, "CREATE TABLE "+name+" (LIKE inbox INCLUDING CONSTRAINTS)")
	execSQL(t, owner, "ALTER TABLE inbox ATTACH PARTITION "+name+" FOR VALUES FROM ('"+
		day.Format(time.DateOnly)+" 00:00:00+00') TO ('"+day.AddDate(0, 0, 1).Format(time.DateOnly)+" 00:00:00+00')")
}

func putAt(t *testing.T, s *Store, key string, at time.Time) {
	t.Helper()
	now := s.now
	s.now = func() time.Time { return at }
	defer func() { s.now = now }()
	put(t, s, received(key), Stored)
}

func lastID(t *testing.T, conn *pgx.Conn) int64 {
	t.Helper()
	return scalar[int64](t, conn, "SELECT coalesce(max(id), 0) FROM inbox")
}

func clean(t *testing.T, s *Store) Cleanup {
	t.Helper()
	got, err := s.Clean(t.Context(), slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func partitions(t *testing.T, conn *pgx.Conn) string {
	t.Helper()
	return scalar[string](t, conn, `SELECT coalesce(string_agg(right(inhrelid::regclass::text, 8), ' ' ORDER BY 1), '')
		FROM (SELECT inhrelid FROM pg_inherits WHERE inhparent = 'inbox'::regclass ORDER BY inhrelid::regclass::text) p`)
}

func compact(days ...time.Time) string {
	var names []string
	for _, day := range days {
		names = append(names, day.Format("20060102"))
	}
	return strings.Join(names, " ")
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

// recentDST는 15일 전에 일광 절약 시간이 시작된 시간대다. 실행 날짜와 관계없이 '30 days'가 719시간이 된다.
func recentDST() string {
	rule := func(day time.Time) int { // 윤일을 세지 않는 POSIX의 Jn
		return time.Date(2001, day.Month(), day.Day(), 0, 0, 0, 0, time.UTC).YearDay()
	}
	return fmt.Sprintf("STD0DST,J%d,J%d", rule(daysAgo(15)), rule(daysAgo(15-180)))
}

func TestClean_ExpiredKeyIsStoredAgain(t *testing.T) {
	db := database(t)
	s, owner := open(t, as("runtime", db)), connect(t, as("runtime", db))
	// 일광 절약 시간이 있는 시간대에서도 30일은 720시간이다.
	execSQL(t, owner, "ALTER DATABASE "+db+" SET TimeZone = '"+recentDST()+"'")
	s.pool.Reset()
	var hours int
	if err := s.pool.QueryRow(t.Context(), "SELECT extract(epoch FROM now() - (now() - interval '30 days'))::int / 3600").Scan(&hours); err != nil {
		t.Fatal(err)
	}
	if hours != 719 {
		t.Fatalf("세션 시간대의 30일이 %d시간, 기대값 719", hours)
	}
	const age = "UPDATE inbox_dedupe SET received_at = now() - $2::interval WHERE dedupe_key = $1"
	for key, old := range map[string]string{"expired": "720 hours 1 minute", "kept": "719 hours 59 minutes"} {
		put(t, s, received(key), Stored)
		execSQL(t, owner, age, key, old)
		put(t, s, received(key), Duplicate)
	}
	if got := clean(t, s); got.Keys != 1 {
		t.Errorf("지운 키 %d개, 기대값 1", got.Keys)
	}
	put(t, s, received("expired"), Stored)
	put(t, s, received("kept"), Duplicate)
}

func TestClean_DropsOnlyExpiredPartitions(t *testing.T) {
	db := database(t)
	s, owner := open(t, as("runtime", db)), connect(t, as("runtime", db))
	// 30일 전 날짜의 늦은 시각에 받은 행은 아직 30일이 지나지 않았다.
	expired, kept := daysAgo(31), daysAgo(30)
	addOldPartition(t, owner, expired)
	addOldPartition(t, owner, kept)
	putAt(t, s, "expired", kept.Add(-time.Microsecond))
	putAt(t, s, "kept", kept)
	advance(t, s, ConsumerDispatcher, lastID(t, owner))
	advance(t, s, ConsumerOntology, lastID(t, owner))

	if scalar[bool](t, owner, "SELECT inbox_drop_partition($1)", kept) {
		t.Error("30일이 지나지 않은 파티션을 지움")
	}
	got := clean(t, s)
	if !reflect.DeepEqual(got.Dropped, []time.Time{expired}) || got.Blocked != nil {
		t.Errorf("결과 %+v, 기대값은 %s만 지움", got, expired)
	}
	if got, want := partitions(t, owner), compact(kept, daysAgo(-1)); got != want {
		t.Errorf("파티션 %s, 기대값은 남은 날과 다음 날 %s", got, want)
	}
	if n := scalar[int](t, owner, "SELECT count(*) FROM pg_class WHERE relname = 'inbox_' || $1", compact(expired)); n != 0 {
		t.Error("파티션을 떼기만 하고 표를 지우지 않음")
	}
}

func TestClean_SlowCursorBlocks(t *testing.T) {
	db := database(t)
	s, owner := open(t, as("runtime", db)), connect(t, as("runtime", db))
	older, newer := daysAgo(40), daysAgo(35)
	addOldPartition(t, owner, older)
	addOldPartition(t, owner, newer)
	putAt(t, s, "older", older)
	read := lastID(t, owner)
	putAt(t, s, "newer", newer)
	last := lastID(t, owner)
	both := []string{ConsumerDispatcher, ConsumerOntology}

	if got := clean(t, s); got.Dropped != nil || !reflect.DeepEqual(got.Blocked, []Blocked{{older, both}, {newer, both}}) {
		t.Errorf("아무도 읽지 않았을 때 %+v, 기대값은 둘 다 막힘", got)
	}

	advance(t, s, ConsumerDispatcher, last)
	advance(t, s, ConsumerOntology, read)
	if scalar[bool](t, owner, "SELECT inbox_drop_partition($1)", newer) {
		t.Error("가장 느린 커서보다 새 파티션을 지움")
	}
	log := captureLog(t)
	got := clean(t, s)
	if !reflect.DeepEqual(got.Dropped, []time.Time{older}) ||
		!reflect.DeepEqual(got.Blocked, []Blocked{{newer, []string{ConsumerOntology}}}) {
		t.Errorf("결과 %+v, 기대값은 %s 지움, %s 막힘", got, older, newer)
	}
	if line := log.String(); !strings.Contains(line, "경보") || !strings.Contains(line, "level=ERROR") ||
		!strings.Contains(line, "day="+newer.Format(time.DateOnly)) || !strings.Contains(line, "consumers=[ontology]") {
		t.Errorf("경보 로그 %q", line)
	}
	if page, err := s.Read(t.Context(), read, 10); err != nil || len(page.Rows) != 1 || page.Rows[0].Event.DedupeKey != "newer" {
		t.Errorf("느린 소비자가 읽을 행 %+v, %v. 기대값 newer", page.Rows, err)
	}

	advance(t, s, ConsumerOntology, last)
	log.Reset()
	if got := clean(t, s); !reflect.DeepEqual(got.Dropped, []time.Time{newer}) || got.Blocked != nil || log.Len() != 0 {
		t.Errorf("커서가 따라잡은 뒤 %+v, 로그 %q. 기대값은 지움", got, log)
	}
}

// 확인하는 동안 커밋된 행이 있으면 지우지 않는다. 시계가 어긋난 관문이 지난 날짜로 넣는 경우다.
func TestClean_KeepsRowCommittedWhileWaiting(t *testing.T) {
	db := database(t)
	s := open(t, as("runtime", db))
	writer, observer := connect(t, as("runtime", db)), connect(t, as("runtime", db))
	day := daysAgo(40)
	addOldPartition(t, writer, day)
	args := insertArgs("late")
	args[2] = day
	execSQL(t, writer, "BEGIN")
	execSQL(t, writer, insertSQL, args...)
	type result struct {
		Cleanup
		err error
	}
	done := make(chan result, 1)
	go func() {
		got, err := s.Clean(t.Context(), slog.Default())
		done <- result{got, err}
	}()
	waitBlocked(t, observer, writer)
	execSQL(t, writer, "COMMIT")
	if got := <-done; got.err != nil || got.Dropped != nil {
		t.Errorf("결과 %+v, 기대값은 지우지 않음", got)
	}
	if n := scalar[int](t, observer, "SELECT count(*) FROM inbox"); n != 1 {
		t.Errorf("행 %d개, 기대값 1", n)
	}
}

// 통계가 있으면 플래너가 날짜 계산을 다른 표 이름에도 먼저 적용할 수 있다.
func TestClean_AfterAnalyze(t *testing.T) {
	db := database(t)
	s, owner := open(t, as("runtime", db)), connect(t, as("runtime", db))
	for n := range 40 {
		addOldPartition(t, owner, daysAgo(n))
	}
	execSQL(t, owner, "ANALYZE")
	if got := clean(t, s); len(got.Dropped) != 9 {
		t.Errorf("지운 파티션 %d개, 기대값은 31~39일 전의 9개", len(got.Dropped))
	}
}

func TestClean_DoesNotHoldUpPut(t *testing.T) {
	db := database(t)
	s := open(t, as("runtime", db))
	writer, owner := connect(t, as("runtime", db)), connect(t, as("runtime", db))
	day := daysAgo(40)
	addOldPartition(t, owner, day)
	putAt(t, s, "old", day)
	addPartition(t, owner, utcToday())
	execSQL(t, writer, "BEGIN")
	execSQL(t, writer, insertSQL, insertArgs("open")...)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	// 막힌 파티션은 잠그지 않는다.
	if got, err := s.Clean(ctx, slog.Default()); err != nil || len(got.Blocked) != 1 {
		t.Errorf("막힌 파티션만 있을 때 %+v, %v", got, err)
	}
	// 지울 파티션이 있어도 잠금을 1초 넘게 기다리지 않는다.
	id := scalar[int64](t, owner, "SELECT max(id) FROM inbox")
	advance(t, s, ConsumerDispatcher, id)
	advance(t, s, ConsumerOntology, id)
	if got, err := s.Clean(ctx, slog.Default()); code(err) != "55P03" || got.Dropped != nil {
		t.Errorf("넣기가 열려 있을 때 %+v, %v. 기대값 55P03", got, err)
	}
	execSQL(t, writer, "COMMIT")
	if got := clean(t, s); !reflect.DeepEqual(got.Dropped, []time.Time{day}) {
		t.Errorf("다음 정리 %+v, 기대값은 %s 지움", got, day)
	}
}

func TestClean_ConcurrentRuns(t *testing.T) {
	db := database(t)
	s, owner := open(t, as("runtime", db)+"&pool_max_conns=8"), connect(t, as("runtime", db))
	addOldPartition(t, owner, daysAgo(40))
	type result struct {
		Cleanup
		err error
	}
	results := make(chan result, 8)
	for range cap(results) {
		go func() {
			got, err := s.Clean(t.Context(), slog.Default())
			results <- result{got, err}
		}()
	}
	dropped := 0
	for range cap(results) {
		r := <-results
		if r.err != nil {
			t.Error(r.err)
		}
		dropped += len(r.Dropped)
	}
	if dropped != 1 {
		t.Errorf("지웠다고 한 횟수 %d, 기대값 1", dropped)
	}
}

func TestPut_CountsDuplicatesBySource(t *testing.T) {
	db := database(t)
	s := open(t, as("runtime", db))
	jira := received("k")
	jira.Source = "jira"
	put(t, s, received("k"), Stored)
	put(t, s, jira, Stored)
	put(t, s, received("k"), Duplicate)
	put(t, s, received("k"), Duplicate)
	put(t, s, jira, Duplicate)
	s.now = func() time.Time { return time.Now().Add(24 * time.Hour) }
	put(t, s, jira, Duplicate)
	const counts = "SELECT string_agg(concat_ws(' ', day - (now() AT TIME ZONE 'UTC')::date, source, count), ', ' ORDER BY day, source) FROM inbox_duplicate"
	if got := scalar[string](t, connect(t, as("runtime", db)), counts); got != "0 github 2, 0 jira 1, 1 jira 1" {
		t.Errorf("중복 수 %q", got)
	}
}
