package codec

import (
	"context"
	"errors"

	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// DataConverter는 값을 암호화한 페이로드로 바꾼다. 재생기처럼 client.Client를 거치지 않는 곳에서 쓴다.
func (c *Codec) DataConverter() converter.DataConverter {
	return dataConverter{converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), c)}
}

// FailureConverter는 오류 문구와 스택까지 암호화한다. DataConverter와 함께 쓴다.
func (c *Codec) FailureConverter() converter.FailureConverter {
	return temporal.NewDefaultFailureConverter(temporal.DefaultFailureConverterOptions{
		DataConverter:          c.DataConverter(),
		EncodeCommonAttributes: true,
	})
}

// Dial은 두 변환기를 채워 Temporal에 연결한다. getenv에 TEMPORAL_TLS_* 설정이 있으면 mTLS를 쓴다.
func (c *Codec) Dial(ctx context.Context, getenv func(string) string, o client.Options) (client.Client, error) {
	if o.DataConverter != nil || o.FailureConverter != nil {
		return nil, ErrConverterSet
	}
	o.DataConverter, o.FailureConverter = c.DataConverter(), c.FailureConverter()
	tlsConfig, err := tlsConfig(getenv)
	if err != nil {
		return nil, err
	}
	if tlsConfig != nil {
		o.ConnectionOptions.TLS = tlsConfig
	}
	return client.DialContext(ctx, o)
}

type dataConverter struct{ converter.DataConverter }

var (
	_ workflow.ContextAware          = dataConverter{}
	_ converter.PayloadCodecProvider = dataConverter{}
)

// Codec은 SDK가 추적 헤더에도 이 코덱을 쓰게 한다.
func (d dataConverter) Codec() converter.PayloadCodec {
	return d.DataConverter.(converter.PayloadCodecProvider).Codec()
}

func (d dataConverter) WithWorkflowContext(workflow.Context) converter.DataConverter {
	return workflowConverter{d}
}

func (d dataConverter) WithContext(context.Context) converter.DataConverter { return d }

// workflowConverter는 모르는 키를 만나면 panic으로 워크플로 태스크를 실패시킨다.
// 오류로 돌려주면 SDK가 해석하지 못한 신호를 버려서 승인 결과가 사라진다.
type workflowConverter struct{ dataConverter }

func (w workflowConverter) FromPayload(p *commonpb.Payload, to any) error {
	return panicOnUnknownKey(w.dataConverter.FromPayload(p, to))
}

func (w workflowConverter) FromPayloads(p *commonpb.Payloads, to ...any) error {
	return panicOnUnknownKey(w.dataConverter.FromPayloads(p, to...))
}

func panicOnUnknownKey(err error) error {
	if _, ok := errors.AsType[*UnknownKeyError](err); ok {
		panic(err) // 감싼 오류 그대로여야 SDK가 코덱이 요청한 태스크 실패로 다룬다
	}
	return err
}
