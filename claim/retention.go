package claim

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/jackc/pgx/v5"
	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
)

// keepAfterHistory는 히스토리가 지워진 것을 확인한 뒤 객체를 더 두는 시간이다.
const keepAfterHistory = 7 * 24 * time.Hour

// Clean은 히스토리가 지워지고 7일이 지난 객체를 지우고 지운 수를 돌려준다. 하루에 한 번 이상 부른다.
// 오류면 그때까지 지운 수를 돌려준다. 남은 일은 다음에 부를 때 이어서 한다.
func (s *Store) Clean(ctx context.Context, c client.Client, namespace string) (deleted int, err error) {
	ns, err := c.WorkflowService().DescribeNamespace(ctx, &workflowservice.DescribeNamespaceRequest{Namespace: namespace})
	if err != nil {
		return 0, fmt.Errorf("claim: 네임스페이스 %s의 보관 기간: %w", namespace, err)
	}
	retention := ns.GetConfig().GetWorkflowExecutionRetentionTtl().AsDuration()
	for {
		var gone bool
		err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) (err error) {
			gone, err = s.cleanOne(ctx, tx, c, namespace, retention)
			return err
		})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return deleted, nil
		case err != nil:
			return deleted, fmt.Errorf("claim: 지난 객체 정리: %w", err)
		case gone:
			deleted++
		}
	}
}

// cleanOne은 확인할 때가 된 객체 하나를 지우거나 다음 확인 시각을 적는다. 없으면 pgx.ErrNoRows다.
// 행을 잠근 채로 하므로 여러 프로세스가 함께 불러도 된다.
func (s *Store) cleanOne(ctx context.Context, tx pgx.Tx, c client.Client, namespace string, retention time.Duration) (deleted bool, err error) {
	var key, workflowID string
	var historyGone bool
	if err := tx.QueryRow(ctx, `
SELECT key, workflow_id, history_gone FROM claim_object
 WHERE namespace = $1 AND check_at <= now()
 ORDER BY check_at LIMIT 1 FOR UPDATE SKIP LOCKED`, namespace).Scan(&key, &workflowID, &historyGone); err != nil {
		return false, err
	}
	// 실행 id를 비우면 가장 최근 실행이 나온다. Continue-As-New로 이어진 실행도 같은 워크플로 ID를 쓴다.
	d, err := c.WorkflowService().DescribeWorkflowExecution(ctx, &workflowservice.DescribeWorkflowExecutionRequest{
		Namespace: namespace, Execution: &commonpb.WorkflowExecution{WorkflowId: workflowID},
	})
	_, notFound := errors.AsType[*serviceerror.NotFound](err)
	switch {
	case notFound && historyGone:
		// 객체를 지우지 못하면 트랜잭션을 되돌려 행을 남긴다. 행이 없으면 객체를 다시 찾을 수 없다.
		if _, err := s.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.bucket, Key: &key}); err != nil {
			return false, err
		}
		_, err = tx.Exec(ctx, "DELETE FROM claim_object WHERE key = $1", key)
		return err == nil, err
	case notFound:
		_, err = tx.Exec(ctx, "UPDATE claim_object SET history_gone = true, check_at = now() + $2::interval WHERE key = $1",
			key, keepAfterHistory)
		return false, err
	case err != nil:
		return false, err
	}
	var closed *time.Time // 실행 중이면 nil
	if at := d.GetWorkflowExecutionInfo().GetCloseTime(); at != nil {
		closed = new(at.AsTime())
	}
	// 히스토리는 끝난 뒤 보관 기간이 지나야 지워지므로 그 전에는 다시 볼 일이 없다. 서버의 삭제가 밀리면 한 시간마다 본다.
	_, err = tx.Exec(ctx, `
UPDATE claim_object
   SET history_gone = false,
       check_at = greatest(coalesce($2::timestamptz, now()) + $3::interval, now() + interval '1 hour')
 WHERE key = $1`, key, closed, retention)
	return false, err
}
