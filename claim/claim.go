// Package claim은 큰 값을 객체 저장소에 두고 Temporal 히스토리에는 참조만 남긴다.
// 계약은 docs/design/tasks/rt-claim.md.
package claim

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/jackc/pgx/v5/pgxpool"
	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"google.golang.org/protobuf/proto"

	"github.com/bot-loop/bot-runtime/codec"
	"github.com/bot-loop/bot-runtime/task"
)

// MaxInline은 히스토리에 그대로 두는 값의 상한이다. 작업에 바로 넣는 이벤트 본문과 같다.
const MaxInline = task.MaxBodyBytes

// 다시 시도하지 않는 ApplicationError의 종류
const (
	ErrTypeURI      = "claim_uri"      // 이 저장소의 버킷에 쓴 객체가 아님
	ErrTypeMismatch = "claim_mismatch" // 읽은 값이 참조를 만들 때의 값과 다름
)

// ErrOutsideActivity는 활동의 ctx가 아닐 때의 오류다.
var ErrOutsideActivity = errors.New("claim: 활동 안에서만 읽고 쓸 수 있음")

// Ref는 객체의 위치와, 암호화하기 전 값의 해시와 크기다.
type Ref struct {
	URI    string `json:"uri"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// Value는 활동의 인자와 결과로 쓴다. 둘 중 하나만 있다.
type Value struct {
	Inline []byte `json:"inline,omitzero"` // omitempty는 빈 값도 지운다
	Ref    *Ref   `json:"ref,omitempty"`
}

// Bucket은 S3 호환 저장소의 버킷 하나다. 경로에 버킷 이름을 넣는 방식으로 부른다.
type Bucket struct {
	Endpoint  string // http://<호스트>:<포트>
	Region    string // 서명에 쓴다. SeaweedFS는 아무 값이나 받는다
	Name      string
	AccessKey string
	SecretKey string
}

// Store는 값을 버킷에 쓰고 읽는다. 여러 고루틴이 함께 쓸 수 있다.
type Store struct {
	pool   *pgxpool.Pool
	codec  *codec.Codec
	s3     *s3.Client
	bucket string
}

// Open은 DB와 버킷에 연결되는지 확인한다.
func Open(ctx context.Context, connString string, c *codec.Codec, b Bucket) (*Store, error) {
	pool, err := pgxpool.New(ctx, connString)
	if err != nil {
		return nil, fmt.Errorf("claim: DB 연결 설정: %w", err)
	}
	s := &Store{pool: pool, codec: c, s3: newClient(b), bucket: b.Name}
	if err := s.check(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return s, nil
}

func newClient(b Bucket) *s3.Client {
	return s3.New(s3.Options{
		BaseEndpoint: aws.String(b.Endpoint),
		Region:       b.Region,
		Credentials:  credentials.NewStaticCredentialsProvider(b.AccessKey, b.SecretKey, ""),
		UsePathStyle: true,
		// 값은 Get이 SHA-256으로 확인한다. 기본값은 S3 호환 저장소가 받지 못할 수 있는 체크섬을 붙인다.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	})
}

func (s *Store) check(ctx context.Context) error {
	var migrated bool
	err := s.pool.QueryRow(ctx, "SELECT to_regclass('claim_object') IS NOT NULL").Scan(&migrated)
	if err == nil && !migrated {
		err = errors.New("마이그레이션이 적용되지 않음")
	}
	if err != nil {
		return fmt.Errorf("claim: claim_object 확인: %w", err)
	}
	if _, err := s.s3.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: &s.bucket}); err != nil {
		return fmt.Errorf("claim: 버킷 %s 확인: %w", s.bucket, err)
	}
	return nil
}

// Close는 DB 연결을 닫는다.
func (s *Store) Close() { s.pool.Close() }

// Put은 data가 MaxInline을 넘으면 암호화해 버킷에 쓰고 참조를 돌려준다.
// 객체는 이 활동을 부른 워크플로의 히스토리보다 7일 더 남는다. 참조를 다른 워크플로에 넘기면 그 전에 지워질 수 있다.
func (s *Store) Put(ctx context.Context, data []byte) (Value, error) {
	if !activity.IsActivity(ctx) {
		return Value{}, ErrOutsideActivity
	}
	if len(data) <= MaxInline {
		if data == nil {
			data = []byte{}
		}
		return Value{Inline: data}, nil
	}
	sealed, err := s.seal(data)
	if err != nil {
		return Value{}, err
	}
	key := "claim/" + rand.Text()
	info := activity.GetInfo(ctx)
	// 객체보다 먼저 적는다. 순서를 바꾸면 그 사이에 죽었을 때 아무도 지우지 않는 객체가 남는다.
	if _, err := s.pool.Exec(ctx, "INSERT INTO claim_object (key, namespace, workflow_id) VALUES ($1, $2, $3)",
		key, info.Namespace, info.WorkflowExecution.ID); err != nil {
		return Value{}, fmt.Errorf("claim: 객체 기록: %w", err)
	}
	if _, err := s.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: &s.bucket, Key: &key, Body: bytes.NewReader(sealed)}); err != nil {
		return Value{}, fmt.Errorf("claim: 객체 쓰기: %w", err)
	}
	return Value{Ref: &Ref{URI: "s3://" + s.bucket + "/" + key, SHA256: digest(data), Size: int64(len(data))}}, nil
}

// Get은 Put에 넘긴 값을 돌려준다. 참조면 버킷에서 읽어 크기와 해시를 확인한다.
func (s *Store) Get(ctx context.Context, v Value) ([]byte, error) {
	if !activity.IsActivity(ctx) {
		return nil, ErrOutsideActivity
	}
	if (v.Inline == nil) == (v.Ref == nil) {
		return nil, mismatch("inline과 ref 중 하나만 있어야 함")
	}
	if v.Ref == nil {
		return v.Inline, nil
	}
	key, err := s.key(v.Ref.URI)
	if err != nil {
		return nil, err
	}
	object, err := s.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: &key})
	if err != nil {
		return nil, fmt.Errorf("claim: 객체 읽기: %w", err)
	}
	defer object.Body.Close() //nolint:errcheck // 읽기만 해서 닫기 오류로 잃는 값이 없다
	// 바뀐 객체가 커도 참조에 적힌 만큼만 메모리에 올린다. 잘린 값은 복호화되지 않는다.
	sealed, err := io.ReadAll(io.LimitReader(object.Body, v.Ref.Size+sealOverhead))
	if err != nil {
		return nil, fmt.Errorf("claim: 객체 읽기: %w", err)
	}
	return s.unseal(sealed, *v.Ref)
}

var objectKey = regexp.MustCompile(`^claim/[A-Z2-7]{26}$`)

// key는 이 저장소가 쓴 객체의 uri만 받는다.
func (s *Store) key(uri string) (string, error) {
	key, ok := strings.CutPrefix(uri, "s3://"+s.bucket+"/")
	if !ok || !objectKey.MatchString(key) {
		return "", temporal.NewNonRetryableApplicationError("claim: 허용한 버킷의 객체가 아님", ErrTypeURI, nil)
	}
	return key, nil
}

// sealOverhead는 암호화하며 늘어나는 크기의 상한이다. nonce와 태그 28바이트, 64자까지인 키 id, encoding과 protobuf 태그가 들어간다.
const sealOverhead = 1 << 10

// seal은 Temporal 페이로드와 같은 키와 형식으로 암호화한다.
func (s *Store) seal(data []byte) ([]byte, error) {
	sealed, err := s.codec.Encode([]*commonpb.Payload{{
		Metadata: map[string][]byte{converter.MetadataEncoding: []byte(converter.MetadataEncodingBinary)},
		Data:     data,
	}})
	if err != nil {
		return nil, fmt.Errorf("claim: 암호화: %w", err)
	}
	return proto.Marshal(sealed[0])
}

func (s *Store) unseal(sealed []byte, ref Ref) ([]byte, error) {
	p := &commonpb.Payload{}
	if err := proto.Unmarshal(sealed, p); err != nil {
		return nil, mismatch("객체가 Payload가 아님")
	}
	opened, err := s.codec.Decode([]*commonpb.Payload{p})
	if _, ok := errors.AsType[*codec.UnknownKeyError](err); ok {
		return nil, fmt.Errorf("claim: 복호화: %w", err) // 키 파일을 바로잡으면 읽을 수 있어 다시 시도하게 둔다
	}
	if err != nil {
		return nil, mismatch(err.Error())
	}
	data := opened[0].GetData()
	if int64(len(data)) != ref.Size {
		return nil, mismatch("크기가 다름")
	}
	if digest(data) != ref.SHA256 {
		return nil, mismatch("SHA-256이 다름")
	}
	return data, nil
}

func mismatch(reason string) error {
	return temporal.NewNonRetryableApplicationError("claim: 저장한 값이 아님: "+reason, ErrTypeMismatch, nil)
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
