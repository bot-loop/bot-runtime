// Package codec은 Temporal 페이로드를 AES-256-GCM으로 암호화한다.
// 형식과 키 교체 순서는 docs/design/tasks/rt-codec.md에 있다.
package codec

import (
	"crypto/cipher"
	"errors"
	"fmt"
	"maps"
	"slices"

	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/converter"
	"google.golang.org/protobuf/proto"
)

const (
	Encoding       = "binary/aes256gcm-v1"
	MetadataKeyID  = "encryption-key-id"
	KeyringFileEnv = "TEMPORAL_CODEC_KEYRING_FILE"

	// MaxRequestBytes는 Codec Server가 받는 요청 본문의 상한이다.
	MaxRequestBytes = 8 << 20
)

var (
	ErrNotEncrypted   = errors.New("codec: 암호화되지 않은 페이로드")
	ErrAuthentication = errors.New("codec: 페이로드 인증 실패")
	ErrConverterSet   = errors.New("codec: DataConverter나 FailureConverter가 이미 있음")
	ErrForbidden      = errors.New("codec: 권한 없음")
)

// UnknownKeyError는 키 파일에 없는 키로 암호화된 페이로드를 만났을 때의 오류다.
type UnknownKeyError struct{ KeyID string }

func (e *UnknownKeyError) Error() string { return fmt.Sprintf("codec: 모르는 키 %.64q", e.KeyID) }

// Codec은 converter.PayloadCodec이다. 여러 고루틴이 함께 쓸 수 있다. 빈 값은 암호화도 복호화도 하지 않고 오류를 돌려준다.
type Codec struct {
	write string
	keys  map[string]cipher.AEAD
}

// Encode는 페이로드마다 쓰는 키로 암호화한 새 목록을 돌려준다.
func (c *Codec) Encode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	key, ok := c.keys[c.write]
	if !ok {
		return nil, &UnknownKeyError{c.write}
	}
	out := make([]*commonpb.Payload, len(payloads))
	for i, p := range payloads {
		plain, err := proto.Marshal(p)
		if err != nil {
			return nil, fmt.Errorf("codec: 페이로드 직렬화: %w", err)
		}
		out[i] = &commonpb.Payload{
			Metadata: map[string][]byte{
				converter.MetadataEncoding: []byte(Encoding),
				MetadataKeyID:              []byte(c.write),
			},
			Data: key.Seal(nil, nil, plain, additionalData(c.write)),
		}
	}
	return out, nil
}

// Decode는 이 형식으로 암호화된 페이로드만 받는다. 오류는 워크플로 실행 대신 워크플로 태스크를 실패시켜 재시도하게 한다.
func (c *Codec) Decode(payloads []*commonpb.Payload) ([]*commonpb.Payload, error) {
	out := make([]*commonpb.Payload, len(payloads))
	for i, p := range payloads {
		plain, err := c.open(p)
		if err != nil {
			return nil, converter.NewWorkflowTaskFailureError(err)
		}
		out[i] = plain
	}
	return out, nil
}

func (c *Codec) open(p *commonpb.Payload) (*commonpb.Payload, error) {
	if !encrypted(p) {
		return nil, ErrNotEncrypted
	}
	id := string(p.GetMetadata()[MetadataKeyID])
	key, ok := c.keys[id]
	if !ok {
		return nil, &UnknownKeyError{id}
	}
	plain, err := key.Open(nil, nil, p.GetData(), additionalData(id))
	if err != nil {
		return nil, fmt.Errorf("%w: 키 %q", ErrAuthentication, id)
	}
	out := &commonpb.Payload{}
	if err := proto.Unmarshal(plain, out); err != nil {
		return nil, fmt.Errorf("codec: 복호화한 값이 Payload가 아님: %w", err)
	}
	return out, nil
}

func encrypted(p *commonpb.Payload) bool {
	return string(p.GetMetadata()[converter.MetadataEncoding]) == Encoding
}

func additionalData(id string) []byte { return []byte("bot-loop/temporal-payload/v1\x00" + id) }

// Format은 모든 서식에서 키 id만 쓴다. 값과 포인터 모두에 적용되도록 값 리시버로 둔다.
func (c Codec) Format(f fmt.State, _ rune) {
	_, _ = fmt.Fprintf(f, "codec(write=%q keys=%q)", c.write, slices.Sorted(maps.Keys(c.keys)))
}
