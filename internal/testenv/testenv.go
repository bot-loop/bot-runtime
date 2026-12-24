// Package testenv는 통합 테스트에 빈 DB, Temporal 네임스페이스, S3 버킷을 준다.
// 서버는 run.sh가 띄운다. 서버가 없으면 테스트를 건너뛰지 않고 실패로 끝낸다.
package testenv

import (
	"context"
	"crypto/rand"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/jackc/pgx/v5"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"google.golang.org/protobuf/types/known/durationpb"
)

const timeout = 30 * time.Second

// Postgres는 새 DB에 dir의 마이그레이션을 적용하고 접속 URL을 돌려준다.
// 역할은 DB 소유자이고 superuser가 아니다.
func Postgres(t testing.TB, dir string) string {
	t.Helper()
	server, migrate := setting(t, "ITEST_POSTGRES_URL"), setting(t, "ITEST_MIGRATE")
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()

	conn, err := pgx.Connect(ctx, server)
	if err != nil {
		t.Fatal(err)
	}
	name := uniqueName()
	_, err = conn.Exec(ctx, "CREATE DATABASE "+name)
	if closeErr := conn.Close(ctx); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}

	c := conn.Config()
	password := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(password, []byte(c.Password), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, migrate, "up", "-dir", dir)
	cmd.Env = append(os.Environ(),
		"MIGRATE_SERVICE=bot-runtime", "MIGRATE_RELEASE=itest", "MIGRATE_PASSWORD_FILE="+password,
		"PGHOST="+c.Host, "PGPORT="+strconv.Itoa(int(c.Port)), "PGUSER="+c.User,
		"PGDATABASE="+name, "PGSSLMODE=disable")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s 마이그레이션 실패: %v\n%s", dir, err, out)
	}

	u, err := url.Parse(server)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = name
	return u.String()
}

// Temporal은 새 네임스페이스에 연결한 클라이언트를 돌려준다. 테스트가 끝나면 연결을 닫는다.
func Temporal(t testing.TB) client.Client {
	t.Helper()
	o := TemporalOptions(t)
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	c := dial(ctx, t, o)
	t.Cleanup(c.Close)
	return c
}

// TemporalOptions는 새 네임스페이스를 등록하고 서버 주소와 그 이름을 채운 옵션을 돌려준다.
// 변환기를 더하거나 한 네임스페이스에 여러 번 연결하는 테스트가 쓴다.
func TemporalOptions(t testing.TB) client.Options {
	t.Helper()
	o := client.Options{HostPort: setting(t, "ITEST_TEMPORAL_ADDRESS"), Namespace: uniqueName()}
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	c := dial(ctx, t, o)
	defer c.Close()
	_, err := c.WorkflowService().RegisterNamespace(ctx, &workflowservice.RegisterNamespaceRequest{
		Namespace:                        o.Namespace,
		WorkflowExecutionRetentionPeriod: durationpb.New(24 * time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	return o
}

// S3Bucket은 버킷과 그 버킷을 쓰는 계정이다.
type S3Bucket struct{ Endpoint, Name, AccessKey, SecretKey string }

// S3는 새 버킷을 만들어 돌려준다.
func S3(t testing.TB) S3Bucket {
	t.Helper()
	b := S3Bucket{
		Endpoint: setting(t, "ITEST_S3_ENDPOINT"), Name: strings.ReplaceAll(uniqueName(), "_", "-"),
		AccessKey: setting(t, "ITEST_S3_ACCESS_KEY"), SecretKey: setting(t, "ITEST_S3_SECRET_KEY"),
	}
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	c := s3.New(s3.Options{
		BaseEndpoint: &b.Endpoint, Region: "us-east-1", UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider(b.AccessKey, b.SecretKey, ""),
	})
	if _, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(b.Name)}); err != nil {
		t.Fatalf("S3 %s에 버킷을 만들지 못함: %v", b.Endpoint, err)
	}
	return b
}

func dial(ctx context.Context, t testing.TB, o client.Options) client.Client {
	t.Helper()
	c, err := client.DialContext(ctx, o)
	if err != nil {
		t.Fatalf("Temporal %s 연결 실패: %v", o.HostPort, err)
	}
	return c
}

func setting(t testing.TB, key string) string {
	t.Helper()
	value := os.Getenv(key)
	if value == "" {
		t.Fatalf("%s가 비어 있음. make itest로 실행", key)
	}
	return value
}

func uniqueName() string { return "test_" + strings.ToLower(rand.Text()) }
