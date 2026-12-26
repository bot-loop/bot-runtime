//go:build integration

package inbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/bot-loop/bot-runtime/event"
)

func received(key string) event.Received {
	return event.Received{Source: event.SourceGitHub, DedupeKey: key, Tenant: "example-org", Type: "push", Body: []byte(`{"n":1}`)}
}

func put(t *testing.T, s *Store, r event.Received, want Result) {
	t.Helper()
	got, err := s.Put(t.Context(), r)
	if err != nil || got != want {
		t.Fatalf("Put(%s) = %q, %v. 기대값 %q", r.DedupeKey, got, err, want)
	}
}

func code(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

func utcToday() time.Time { return time.Now().UTC().Truncate(24 * time.Hour) }

func addPartition(t *testing.T, conn *pgx.Conn, day time.Time) {
	t.Helper()
	execSQL(t, conn, "SELECT inbox_add_partition($1::date)", day)
}

// insertArgs는 Put이 넘기는 것과 같은 insertSQL 인자다.
func insertArgs(key string) []any {
	r := received(key)
	return []any{r.Source, r.DedupeKey, time.Now().UTC(), "stored", "", r.Tenant, r.Type,
		"data", "github_webhook", "", json.RawMessage(r.Body)}
}

type putResult struct {
	result Result
	err    error
}

func putAsync(t *testing.T, s *Store, r event.Received) <-chan putResult {
	done := make(chan putResult, 1)
	go func() {
		result, err := s.Put(t.Context(), r)
		done <- putResult{result, err}
	}()
	return done
}

// waitBlocked는 blocker가 쥔 잠금을 다른 연결이 기다릴 때까지 기다린다.
func waitBlocked(t *testing.T, observer, blocker *pgx.Conn) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !scalar[bool](t, observer, "SELECT EXISTS (SELECT FROM pg_stat_activity WHERE $1 = ANY (pg_blocking_pids(pid)))",
		int32(blocker.PgConn().PID())) {
		if time.Now().After(deadline) {
			t.Fatal("10초 안에 잠금을 기다리는 연결이 없음")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPut_Duplicate(t *testing.T) {
	db := database(t)
	s := open(t, as("runtime", db))
	put(t, s, received("k"), Stored)
	put(t, s, received("k"), Duplicate)
	if n := scalar[int](t, connect(t, as("runtime", db)), "SELECT count(*) FROM inbox"); n != 1 {
		t.Errorf("행 %d개, 기대값 1", n)
	}
}

func TestPut_DuplicateAcrossDays(t *testing.T) {
	s := open(t, as("runtime", database(t)))
	put(t, s, received("k"), Stored)
	s.now = func() time.Time { return time.Now().Add(24 * time.Hour) }
	put(t, s, received("k"), Duplicate)
	put(t, s, received("k2"), Stored)
}

func TestPut_ConcurrentSameKey(t *testing.T) {
	db := database(t)
	s := open(t, as("runtime", db)+"&pool_max_conns=16")
	var pending []<-chan putResult
	for range 32 {
		pending = append(pending, putAsync(t, s, received("k")))
	}
	count := map[Result]int{}
	for _, done := range pending {
		r := <-done
		if r.err != nil {
			t.Fatal(r.err)
		}
		count[r.result]++
	}
	if count[Stored] != 1 || count[Duplicate] != 31 {
		t.Errorf("결과 %v, 기대값 stored 1, duplicate 31", count)
	}
	conn := connect(t, as("runtime", db))
	if n := scalar[int](t, conn, "SELECT count(*) FROM inbox"); n != 1 {
		t.Errorf("행 %d개, 기대값 1", n)
	}
	if n := scalar[int](t, conn, "SELECT count FROM inbox_duplicate"); n != 31 {
		t.Errorf("기록한 중복 수 %d, 기대값 31", n)
	}
}

func TestPut_WaitsForSameKey(t *testing.T) {
	for end, want := range map[string]Result{"COMMIT": Duplicate, "ROLLBACK": Stored} {
		t.Run(end, func(t *testing.T) {
			db := database(t)
			s := open(t, as("runtime", db))
			first, observer := connect(t, as("runtime", db)), connect(t, as("runtime", db))
			addPartition(t, first, utcToday())
			execSQL(t, first, "BEGIN")
			execSQL(t, first, insertSQL, insertArgs("k")...)
			done := putAsync(t, s, received("k"))
			waitBlocked(t, observer, first)
			execSQL(t, first, end)
			if r := <-done; r.err != nil || r.result != want {
				t.Errorf("결과 %q, %v. 기대값 %q", r.result, r.err, want)
			}
		})
	}
}

func TestPut_SameKeyOtherSource(t *testing.T) {
	s := open(t, as("runtime", database(t)))
	put(t, s, received("k"), Stored)
	r := received("k")
	r.Source = event.SourceJira
	put(t, s, r, Stored)
}

func TestPut_BodyLimit(t *testing.T) {
	db := database(t)
	s := open(t, as("runtime", db))
	body := func(size int) []byte {
		return []byte(`{"a":"` + strings.Repeat("x", size-len(`{"a":""}`)) + `"}`)
	}
	exact, over := received("exact"), received("over")
	exact.Body, over.Body = body(2<<20), body(2<<20+1)
	put(t, s, exact, Stored)
	put(t, s, over, RejectedSize)
	put(t, s, over, Duplicate)

	conn := connect(t, as("runtime", db))
	const row = "SELECT state || ' ' || coalesce(length(body->>'a'), -1) FROM inbox WHERE dedupe_key = $1"
	if got, want := scalar[string](t, conn, row, "exact"), fmt.Sprintf("stored %d", 2<<20-len(`{"a":""}`)); got != want {
		t.Errorf("상한과 같은 본문 %q, 기대값 %q", got, want)
	}
	if got := scalar[string](t, conn, row, "over"); got != "rejected_size -1" {
		t.Errorf("상한을 넘은 본문 %q, 기대값은 본문 없는 rejected_size", got)
	}
}

func TestPut_UnstorableBody(t *testing.T) {
	for name, body := range map[string]string{
		"NUL 문자":     `{"a":"\u0000"}`,
		"짝 없는 서로게이트": `{"a":"\ud800"}`,
		"범위를 넘는 수":   `{"a":1e999999}`,
		"UTF-8 아님":   "{\"a\":\"\xff\"}",
		"깊은 중첩":      `{"a":` + strings.Repeat("[", 5000) + strings.Repeat("]", 5000) + `}`,
		"배열":         `[1]`,
		"빈 본문":       ``,
	} {
		t.Run(name, func(t *testing.T) {
			// 빈 DB라 그날 파티션을 만드는 길도 함께 지난다.
			db := database(t)
			// 스택 한 칸의 크기는 CPU마다 달라 상한을 낮춰 같은 깊이에서 거부하게 한다.
			execSQL(t, connect(t, server.String()), "ALTER DATABASE "+db+" SET max_stack_depth = '100kB'")
			s := open(t, as("runtime", db))
			r := received("k")
			r.Body = []byte(body)
			put(t, s, r, RejectedBody)
			put(t, s, r, Duplicate)
			if got := scalar[string](t, connect(t, as("runtime", db)),
				"SELECT state || ' ' || (body IS NULL) FROM inbox"); got != "rejected_body true" {
				t.Errorf("행 %q, 기대값은 본문 없는 rejected_body", got)
			}
		})
	}
}

func TestPut_InvalidFieldIsNotStored(t *testing.T) {
	db := database(t)
	s := open(t, as("runtime", db))
	r := received("k")
	r.Tenant = ""
	var invalid *event.InvalidError
	if _, err := s.Put(t.Context(), r); !errors.As(err, &invalid) {
		t.Errorf("오류 %v, 기대값은 *event.InvalidError", err)
	}
	put(t, s, received("k"), Stored)
}

func TestPut_FirstEventOfDay(t *testing.T) {
	db := database(t)
	s := open(t, as("runtime", db))
	first, observer := connect(t, as("runtime", db)), connect(t, as("runtime", db))

	// 다른 관문이 같은 날짜의 파티션을 만드는 중이면 끝나기를 기다렸다가 넣는다.
	execSQL(t, first, "BEGIN")
	addPartition(t, first, utcToday())
	done := putAsync(t, s, received("k"))
	waitBlocked(t, observer, first)
	execSQL(t, first, "COMMIT")
	if r := <-done; r.err != nil || r.result != Stored {
		t.Fatalf("결과 %q, %v. 기대값 stored", r.result, r.err)
	}

	s.now = func() time.Time { return time.Now().Add(24 * time.Hour) }
	put(t, s, received("k2"), Stored)
	if n := scalar[int](t, observer, "SELECT count(*) FROM pg_inherits WHERE inhparent = 'inbox'::regclass"); n != 2 {
		t.Errorf("파티션 %d개, 기대값 2", n)
	}
}

func TestPut_RejectsFarDate(t *testing.T) {
	db := database(t)
	s := open(t, as("runtime", db))
	for days, ok := range map[int]bool{-2: false, -1: true, 7: true, 8: false} {
		s.now = func() time.Time { return time.Now().AddDate(0, 0, days) }
		result, err := s.Put(t.Context(), received(fmt.Sprint("day", days)))
		if ok && (err != nil || result != Stored) {
			t.Errorf("%d일: %q, %v. 기대값 stored", days, result, err)
		}
		if !ok && (err == nil || !strings.Contains(err.Error(), "파티션을 만들 수 없는 날짜")) {
			t.Errorf("%d일: %q, %v. 기대값은 날짜 오류", days, result, err)
		}
	}
	if n := scalar[int](t, connect(t, as("runtime", db)), "SELECT count(*) FROM inbox_dedupe"); n != 2 {
		t.Errorf("중복 키 %d개, 기대값 2", n)
	}
}

func TestAddPartition_DoesNotWaitForPut(t *testing.T) {
	db := database(t)
	writer, admin := connect(t, as("runtime", db)), connect(t, as("runtime", db))
	addPartition(t, admin, utcToday())
	execSQL(t, writer, "BEGIN")
	execSQL(t, writer, insertSQL, insertArgs("k")...)
	execSQL(t, admin, "SET lock_timeout = '2s'")
	addPartition(t, admin, utcToday().AddDate(0, 0, 1))
}

func TestPut_InjectedWebhookIsData(t *testing.T) {
	body, err := os.ReadFile("../event/testdata/github-comment.body.json")
	if err != nil {
		t.Fatal(err)
	}
	var sent struct {
		BodyRole string `json:"body_role"`
		Comment  struct{ Body string }
	}
	if err := json.Unmarshal(body, &sent); err != nil {
		t.Fatal(err)
	}
	if sent.BodyRole != "instruction" || sent.Comment.Body == "" {
		t.Fatal("예시 본문에 지시문이나 body_role이 없음")
	}
	s := open(t, as("runtime", database(t)))
	r := received("k")
	r.Body = body
	put(t, s, r, Stored)
	page, err := s.Read(t.Context(), 0, 10)
	if err != nil || len(page.Rows) != 1 {
		t.Fatalf("행 %d개, 오류 %v", len(page.Rows), err)
	}
	e := page.Rows[0].Event
	if e.BodyRole != "data" || e.BodyOrigin != "github_webhook" {
		t.Errorf("body_role %q, body_origin %q", e.BodyRole, e.BodyOrigin)
	}
	if !bytes.Contains(e.Body, []byte(sent.Comment.Body)) {
		t.Error("지시문이 body에 남아 있지 않음")
	}
	e.Body = nil
	if rest := fmt.Sprintf("%+v", e); strings.Contains(rest, sent.Comment.Body) || strings.Contains(rest, "instruction") {
		t.Errorf("본문의 값이 다른 필드에 있음: %s", rest)
	}
}

func TestRead_WaitsForEarlierPut(t *testing.T) {
	db := database(t)
	s := open(t, as("runtime", db))
	early := connect(t, as("runtime", db))
	addPartition(t, early, utcToday())
	execSQL(t, early, "BEGIN")
	execSQL(t, early, insertSQL, insertArgs("early")...)
	put(t, s, received("late"), Stored)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	page, err := s.Read(ctx, 0, 10)
	if code(err) != "55P03" || !reflect.DeepEqual(page, Page{}) {
		t.Fatalf("앞선 넣기가 열려 있을 때 %+v, %v. 기대값은 빈 Page와 55P03", page, err)
	}
	execSQL(t, early, "COMMIT")
	page, err = s.Read(t.Context(), 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, row := range page.Rows {
		keys = append(keys, row.Event.DedupeKey)
	}
	if !reflect.DeepEqual(keys, []string{"early", "late"}) || page.Rows[0].ID >= page.Rows[1].ID {
		t.Errorf("읽은 행 %+v, 기대값은 id 순서로 early, late", page.Rows)
	}
}

func TestRead_FollowsCursor(t *testing.T) {
	const writers, each = 8, 300
	s := open(t, as("runtime", database(t))+"&pool_max_conns=10")
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			for i := range each {
				if got, err := s.Put(t.Context(), received(fmt.Sprintf("%d-%d", w, i))); err != nil || got != Stored {
					t.Errorf("Put = %q, %v", got, err)
					return
				}
			}
		})
	}
	written := make(chan struct{})
	go func() { wg.Wait(); close(written) }()

	seen := map[string]bool{}
	var cursor, last int64
	for finished := false; ; {
		page, err := s.Read(t.Context(), cursor, 7)
		if err != nil {
			t.Error(err)
			break
		}
		for _, row := range page.Rows {
			if row.ID <= last || seen[row.Event.DedupeKey] {
				t.Errorf("id %d(%s)가 순서에 맞지 않거나 두 번 나옴. 앞의 id %d", row.ID, row.Event.DedupeKey, last)
			}
			last, seen[row.Event.DedupeKey] = row.ID, true
		}
		if page.Next == cursor && finished {
			break
		}
		cursor = page.Next
		select {
		case <-written:
			finished = true
		default:
		}
	}
	<-written
	if len(seen) != writers*each {
		t.Errorf("읽은 이벤트 %d개, 기대값 %d", len(seen), writers*each)
	}
}

func TestRead_SkipsRejected(t *testing.T) {
	s := open(t, as("runtime", database(t)))
	bad := received("bad")
	bad.Body = nil
	put(t, s, received("good"), Stored)
	put(t, s, bad, RejectedBody)

	first, err := s.Read(t.Context(), 0, 1)
	if err != nil || len(first.Rows) != 1 || first.Next != first.Rows[0].ID {
		t.Fatalf("첫 읽기 %+v, %v", first, err)
	}
	second, err := s.Read(t.Context(), first.Next, 1)
	if err != nil || len(second.Rows) != 0 || second.Next <= first.Next {
		t.Fatalf("거절된 행 읽기 %+v, %v. 기대값은 빈 Rows와 커진 Next", second, err)
	}
	third, err := s.Read(t.Context(), second.Next, 1)
	if err != nil || len(third.Rows) != 0 || third.Next != second.Next {
		t.Fatalf("새 행이 없을 때 %+v, %v. 기대값은 그대로인 Next", third, err)
	}
}

func TestRead_RoundTrip(t *testing.T) {
	s := open(t, as("runtime", database(t)))
	at := time.Now()
	s.now = func() time.Time { return at }
	want := []event.Received{
		{Source: event.SourceSlack, App: "A0EXAMPLE", DedupeKey: "A0EXAMPLE:Ev1", Tenant: "T0EXAMPLE", Type: "message.im",
			TraceParent: "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01", Body: []byte(`{"text": "안녕", "n": 1.50}`)},
		{Source: event.SourceJira, DedupeKey: "j1", Tenant: "example.atlassian.net", Type: "jira:issue_created", Body: []byte(`{}`)},
	}
	for _, r := range want {
		put(t, s, r, Stored)
	}
	page, err := s.Read(t.Context(), 0, 10)
	if err != nil || len(page.Rows) != len(want) {
		t.Fatalf("행 %d개, 오류 %v", len(page.Rows), err)
	}
	for i, r := range want {
		e, err := event.New(r, at)
		if err != nil {
			t.Fatal(err)
		}
		got := page.Rows[i].Event
		var gotBody, wantBody any
		if err := errors.Join(json.Unmarshal(got.Body, &gotBody), json.Unmarshal(e.Body, &wantBody)); err != nil {
			t.Fatal(err)
		}
		got.Body, e.Body = nil, nil
		if !reflect.DeepEqual(got, e) || !reflect.DeepEqual(gotBody, wantBody) {
			t.Errorf("읽은 값 %+v %v, 기대값 %+v %v", got, gotBody, e, wantBody)
		}
	}
}

func TestOpen_RequiresTables(t *testing.T) {
	if _, err := Open(t.Context(), as("runtime", emptyDatabase(t))); err == nil || !strings.Contains(err.Error(), "inbox_dedupe.source") {
		t.Errorf("표가 없는 DB에서 %v", err)
	}
	db := database(t)
	execSQL(t, connect(t, as("runtime", db)), "ALTER TABLE inbox DROP COLUMN traceparent")
	if _, err := Open(t.Context(), as("runtime", db)); err == nil || !strings.HasSuffix(err.Error(), ": inbox.traceparent") {
		t.Errorf("열이 하나 모자란 DB에서 %v", err)
	}
}

func TestRoles_LeastPrivilege(t *testing.T) {
	db := database(t)
	admin, owner := connect(t, server.String()), connect(t, as("runtime", db))
	role := func(grants ...string) string {
		name := "role_" + strings.ToLower(rand.Text())
		execSQL(t, admin, fmt.Sprintf("CREATE ROLE %s LOGIN PASSWORD '%s'", name, name))
		for _, grant := range grants {
			execSQL(t, owner, "GRANT "+grant+" TO "+name)
		}
		return name
	}
	gatewayRole := role("INSERT ON inbox, inbox_dedupe", "SELECT (source, dedupe_key) ON inbox_dedupe",
		"SELECT, INSERT, UPDATE (count) ON inbox_duplicate", "EXECUTE ON FUNCTION inbox_add_partition(date)",
		"EXECUTE ON FUNCTION inbox_expired_partitions(), inbox_drop_partition(date), inbox_delete_expired_keys()")
	consumerRole := role("SELECT ON inbox", "SELECT, UPDATE (last_id) ON inbox_cursor")
	gateway, consumer := open(t, as(gatewayRole, db)), open(t, as(consumerRole, db))
	const denied = "42501"

	put(t, gateway, received("k"), Stored) // 그날 파티션도 만든다
	put(t, gateway, received("k"), Duplicate)
	if _, err := gateway.Read(t.Context(), 0, 1); code(err) != denied {
		t.Errorf("관문의 읽기 오류 %v, 기대값은 권한 없음", err)
	}
	if page, err := consumer.Read(t.Context(), 0, 1); err != nil || len(page.Rows) != 1 {
		t.Errorf("소비자의 읽기 %+v, %v", page, err)
	}
	if _, err := consumer.Put(t.Context(), received("k2")); code(err) != denied {
		t.Errorf("소비자의 넣기 오류 %v, 기대값은 권한 없음", err)
	}
	advance(t, consumer, ConsumerDispatcher, 1)
	if err := gateway.Advance(t.Context(), ConsumerDispatcher, upTo(1)); code(err) != denied {
		t.Errorf("관문의 커서 옮기기 오류 %v, 기대값은 권한 없음", err)
	}

	addOldPartition(t, owner, daysAgo(40))
	if got := clean(t, gateway); len(got.Dropped) != 1 {
		t.Errorf("관문의 정리 %+v, 기대값은 파티션 하나 지움", got)
	}
	conn := connect(t, as(consumerRole, db))
	for _, call := range []string{"inbox_add_partition(current_date + 1)", "inbox_expired_partitions()",
		"inbox_drop_partition(current_date - 40)", "inbox_delete_expired_keys()"} {
		if _, err := conn.Exec(t.Context(), "SELECT "+call); code(err) != denied {
			t.Errorf("소비자의 %s 오류 %v, 기대값은 권한 없음", call, err)
		}
	}
}
