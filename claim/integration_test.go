//go:build integration

package claim

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/jackc/pgx/v5"
	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/api/serviceerror"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/bot-loop/bot-runtime/internal/testenv"
)

const (
	queue     = "claim"
	retention = 24 * time.Hour // testenv가 등록하는 네임스페이스의 보관 기간
	marker    = "표시본문"
)

// TestMain은 서버가 없으면 run.sh로 띄우고 이 테스트 바이너리를 그 안에서 다시 실행한다.
func TestMain(m *testing.M) {
	if os.Getenv("ITEST_POSTGRES_URL") != "" {
		os.Exit(m.Run())
	}
	cmd := exec.Command("../internal/testenv/run.sh", os.Args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// env는 새 DB, 버킷, 네임스페이스를 쓰는 저장소와 워커 하나다.
type env struct {
	*testing.T
	db, namespace string
	bucket        Bucket
	store         *Store
	temporal      client.Client
}

// toolOutput은 size바이트의 도구 출력이다.
func toolOutput(size int) []byte { return bytes.Repeat([]byte(marker), size/len(marker)+1)[:size] }

// useTool은 도구 출력을 다음 활동에 넘기고, 신호를 받을 때까지 기다린다.
func useTool(ctx workflow.Context, size int, wait bool) (int, error) {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute})
	var v Value
	if err := workflow.ExecuteActivity(ctx, "tool", size).Get(ctx, &v); err != nil {
		return 0, err
	}
	var read int
	if err := workflow.ExecuteActivity(ctx, "read", v, size).Get(ctx, &read); err != nil {
		return 0, err
	}
	if wait {
		workflow.GetSignalChannel(ctx, "finish").Receive(ctx, nil)
	}
	return read, nil
}

func newEnv(t *testing.T) env {
	t.Helper()
	o := testenv.TemporalOptions(t)
	b := testenv.S3(t)
	e := env{T: t, db: testenv.Postgres(t, "../migrations"), namespace: o.Namespace, bucket: Bucket{
		Endpoint: b.Endpoint, Region: "us-east-1", Name: b.Name, AccessKey: b.AccessKey, SecretKey: b.SecretKey,
	}}
	c := loadCodec(t, "k")
	var err error
	if e.store, err = Open(t.Context(), e.db, c, e.bucket); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.store.Close)
	if e.temporal, err = c.Dial(t.Context(), os.Getenv, o); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.temporal.Close)

	w := worker.New(e.temporal, queue, worker.Options{})
	w.RegisterWorkflow(useTool)
	w.RegisterActivityWithOptions(func(ctx context.Context, size int) (Value, error) {
		return e.store.Put(ctx, toolOutput(size))
	}, activity.RegisterOptions{Name: "tool"})
	w.RegisterActivityWithOptions(func(ctx context.Context, v Value, size int) (int, error) {
		data, err := e.store.Get(ctx, v)
		if err == nil && !bytes.Equal(data, toolOutput(size)) {
			err = errors.New("읽은 값이 다름")
		}
		return len(data), err
	}, activity.RegisterOptions{Name: "read"})
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Stop)
	return e
}

func (e env) start(id string, size int, wait bool) client.WorkflowRun {
	e.Helper()
	run, err := e.temporal.ExecuteWorkflow(e.Context(), client.StartWorkflowOptions{
		ID: id, TaskQueue: queue, WorkflowExecutionTimeout: time.Minute,
	}, useTool, size, wait)
	if err != nil {
		e.Fatal(err)
	}
	return run
}

// finish는 id 실행이 크기 size인 출력을 끝까지 다룰 때까지 기다린다.
func (e env) finish(run client.WorkflowRun, size int) {
	e.Helper()
	var read int
	if err := run.Get(e.Context(), &read); err != nil || read != size {
		e.Fatalf("읽은 크기 %d, 오류 %v. 기대값 %d", read, err, size)
	}
}

func (e env) describe(id string) (*client.WorkflowExecutionDescription, error) {
	return e.temporal.DescribeWorkflow(e.Context(), id, "")
}

// info는 id 실행의 상태다.
func (e env) info(id string) *workflowpb.WorkflowExecutionInfo {
	e.Helper()
	d, err := e.describe(id)
	if err != nil {
		e.Fatal(err)
	}
	return d.RawResponse.GetWorkflowExecutionInfo()
}

func (e env) sql(query string, args ...any) pgx.Rows {
	e.Helper()
	rows, err := e.store.pool.Query(e.Context(), query, args...)
	if err != nil {
		e.Fatal(err)
	}
	return rows
}

func (e env) exec(query string, args ...any) {
	e.Helper()
	if tag, err := e.store.pool.Exec(e.Context(), query, args...); err != nil || tag.RowsAffected() == 0 {
		e.Fatalf("%s: %d행, 오류 %v", query, tag.RowsAffected(), err)
	}
}

type row struct {
	Key         string
	Namespace   string
	WorkflowID  string
	HistoryGone bool
	CheckAt     time.Time
}

func (e env) rows() []row {
	e.Helper()
	rows, err := pgx.CollectRows(e.sql("SELECT key, namespace, workflow_id, history_gone, check_at FROM claim_object ORDER BY key"),
		pgx.RowToStructByPos[row])
	if err != nil {
		e.Fatal(err)
	}
	return rows
}

func (e env) onlyRow() row {
	e.Helper()
	rows := e.rows()
	if len(rows) != 1 {
		e.Fatalf("행 %v, 기대값 하나", rows)
	}
	return rows[0]
}

func (e env) hasObject(key string) bool {
	e.Helper()
	_, err := e.store.s3.HeadObject(e.Context(), &s3.HeadObjectInput{Bucket: &e.bucket.Name, Key: &key})
	if _, missing := errors.AsType[*types.NotFound](err); missing {
		return false
	}
	if err != nil {
		e.Fatal(err)
	}
	return true
}

// clean은 확인할 때가 된 것으로 만든 뒤 정리한다.
func (e env) clean(want int) {
	e.Helper()
	e.exec("UPDATE claim_object SET check_at = now()")
	e.cleanNow(want)
}

func (e env) cleanNow(want int) {
	e.Helper()
	if got, err := e.store.Clean(e.Context(), e.temporal, e.namespace); err != nil || got != want {
		e.Fatalf("지운 객체 %d, 오류 %v. 기대값 %d", got, err, want)
	}
}

func (e env) wantNextCheck(r row, want time.Time) {
	e.Helper()
	if d := r.CheckAt.Sub(want).Abs(); d > time.Minute {
		e.Errorf("다음 확인 %s, 기대값 %s", r.CheckAt, want)
	}
}

// deleteHistory는 보관 기간이 지났을 때처럼 실행을 지우고 사라질 때까지 기다린다.
func (e env) deleteHistory(id string) {
	e.Helper()
	execution := &commonpb.WorkflowExecution{WorkflowId: id}
	if _, err := e.temporal.WorkflowService().DeleteWorkflowExecution(e.Context(), &workflowservice.DeleteWorkflowExecutionRequest{
		Namespace: e.namespace, WorkflowExecution: execution,
	}); err != nil {
		e.Fatal(err)
	}
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(50 * time.Millisecond) {
		_, err := e.describe(id)
		if _, gone := errors.AsType[*serviceerror.NotFound](err); gone {
			return
		}
		if time.Now().After(deadline) {
			e.Fatalf("히스토리가 지워지지 않음: %v", err)
		}
	}
}

// 이슈의 완료 조건이다. 1MB를 다루고도 히스토리는 참조만큼만 커진다.
func TestHistoryHoldsOnlyRef(t *testing.T) {
	e := newEnv(t)
	const size = 1 << 20
	e.finish(e.start("large", size, false), size)
	if got := e.info("large").GetHistorySizeBytes(); got > 16<<10 {
		t.Errorf("히스토리 %d바이트, 기대값 16KiB 이하", got)
	}

	r := e.onlyRow()
	if r.Namespace != e.namespace || r.WorkflowID != "large" {
		t.Errorf("기록한 실행 %s/%s", r.Namespace, r.WorkflowID)
	}
	object, err := e.store.s3.GetObject(t.Context(), &s3.GetObjectInput{Bucket: &e.bucket.Name, Key: &r.Key})
	if err != nil {
		t.Fatal(err)
	}
	var stored bytes.Buffer
	if _, err := stored.ReadFrom(object.Body); err != nil {
		t.Fatal(err)
	}
	if stored.Len() < size || strings.Contains(stored.String(), marker) {
		t.Errorf("객체 %d바이트, 평문 포함 %v", stored.Len(), strings.Contains(stored.String(), marker))
	}

	e.finish(e.start("small", MaxInline, false), MaxInline)
	if rows := e.rows(); len(rows) != 1 {
		t.Errorf("기준 크기의 값도 저장소에 씀: %v", rows)
	}
}

// 쓰다 실패한 객체도 정리 작업이 찾을 수 있어야 한다.
func TestPut_RecordsBeforeWriting(t *testing.T) {
	e := newEnv(t)
	broken := *e.store
	b := e.bucket
	b.SecretKey = "wrong"
	broken.s3 = newClient(b)
	inActivity(t, func(ctx context.Context) {
		if v, err := broken.Put(ctx, toolOutput(MaxInline+1)); err == nil {
			t.Errorf("쓰지 못했는데 %v를 돌려줌", v)
		}
	})
	e.onlyRow()
}

func TestClean_KeepsObjectUntilWeekAfterHistory(t *testing.T) {
	e := newEnv(t)
	const size = MaxInline + 1
	run := e.start("run", size, true)
	for deadline := time.Now().Add(time.Minute); len(e.rows()) == 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("객체를 쓰지 않음")
		}
	}
	key := e.onlyRow().Key

	e.clean(0)
	e.wantNextCheck(e.onlyRow(), time.Now().Add(retention))

	if err := e.temporal.SignalWorkflow(t.Context(), "run", "", "finish", nil); err != nil {
		t.Fatal(err)
	}
	e.finish(run, size)
	time.Sleep(time.Second) // 끝난 시각과 정리한 시각을 구분한다
	e.clean(0)
	want := e.info("run").GetCloseTime().AsTime().Add(retention)
	if r := e.onlyRow(); r.CheckAt.Sub(want).Abs() > time.Millisecond {
		t.Errorf("다음 확인 %s, 기대값은 끝난 시각 + 보관 기간인 %s", r.CheckAt, want)
	}

	e.deleteHistory("run")
	e.clean(0)
	if r := e.onlyRow(); !r.HistoryGone {
		t.Error("히스토리가 지워진 것을 적지 않음")
	} else {
		e.wantNextCheck(r, time.Now().Add(7*24*time.Hour))
	}
	e.cleanNow(0)
	if !e.hasObject(key) {
		t.Fatal("7일이 지나기 전에 객체를 지움")
	}

	// 객체를 지우지 못하면 행도 남겨 다음에 다시 지운다.
	b := e.bucket
	b.SecretKey = "wrong"
	broken := *e.store
	broken.s3 = newClient(b)
	e.exec("UPDATE claim_object SET check_at = now()")
	if n, err := broken.Clean(t.Context(), e.temporal, e.namespace); err == nil || n != 0 {
		t.Errorf("지운 객체 %d, 오류 %v", n, err)
	}
	e.onlyRow()

	e.clean(1)
	if rows := e.rows(); len(rows) != 0 || e.hasObject(key) {
		t.Errorf("남은 행 %v, 객체 %v", rows, e.hasObject(key))
	}
}

// 같은 ID의 실행이 다시 보이면 7일을 처음부터 센다.
func TestClean_HistoryBack(t *testing.T) {
	e := newEnv(t)
	const size = MaxInline + 1
	e.finish(e.start("run", size, false), size)
	e.exec("UPDATE claim_object SET history_gone = true")
	e.clean(0)
	if r := e.onlyRow(); r.HistoryGone || !e.hasObject(r.Key) {
		t.Errorf("행 %+v, 객체 %v", r, e.hasObject(r.Key))
	}
}

// 보관 기간이 지났는데 서버가 아직 지우지 않은 실행을 쉬지 않고 다시 묻지 않는다.
func TestClean_HistoryDeletionIsLate(t *testing.T) {
	e := newEnv(t)
	const size = MaxInline + 1
	e.finish(e.start("run", size, false), size)
	if err := pgx.BeginFunc(t.Context(), e.store.pool, func(tx pgx.Tx) error {
		_, err := e.store.cleanOne(t.Context(), tx, e.temporal, e.namespace, 0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	e.wantNextCheck(e.onlyRow(), time.Now().Add(time.Hour))
}

// 다른 네임스페이스의 실행은 이 네임스페이스에서 찾으면 없는 것으로 나온다.
func TestClean_OtherNamespace(t *testing.T) {
	e := newEnv(t)
	const size = MaxInline + 1
	e.finish(e.start("run", size, false), size)
	e.exec("UPDATE claim_object SET namespace = 'other', workflow_id = 'other', history_gone = true")
	e.clean(0)
	if r := e.onlyRow(); !e.hasObject(r.Key) {
		t.Error("다른 네임스페이스의 객체를 지움")
	}
	if n, err := e.store.Clean(t.Context(), e.temporal, "other"); err == nil || n != 0 {
		t.Errorf("없는 네임스페이스에서 지운 객체 %d, 오류 %v", n, err)
	}
	e.onlyRow()
}

func TestOpen_Rejects(t *testing.T) {
	e := newEnv(t)
	c := loadCodec(t, "k")
	b := e.bucket
	b.Name += "-missing"
	for name, tc := range map[string]struct {
		db     string
		bucket Bucket
		want   string
	}{
		"마이그레이션 없음": {testenv.Postgres(t, "../internal/testenv/testdata/migrations"), e.bucket, "마이그레이션"},
		"버킷 없음":     {e.db, b, b.Name},
	} {
		if s, err := Open(t.Context(), tc.db, c, tc.bucket); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, 기대값은 %q가 든 오류", name, err, tc.want)
			if s != nil {
				s.Close()
			}
		}
	}
}
