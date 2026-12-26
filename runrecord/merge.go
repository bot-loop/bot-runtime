package runrecord

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"reflect"

	"github.com/bot-loop/bot-record/record"
)

// Attrs는 속성만 있는 기록이다. 문자열, 숫자, 불리언만 넣는다.
func Attrs(a record.Span) jsontext.Value {
	data, err := json.Marshal(record.Run{Attrs: a})
	if err != nil {
		// JSON이 아닌 값을 돌려줘야 Merge와 Execute가 오류로 끝난다. 비우면 속성이 말없이 빠진다.
		return jsontext.Value("runrecord: " + err.Error())
	}
	return data
}

// Merge는 활동 여럿의 기록을 하나로 만든다. 빈 값은 건너뛰고 속성은 합치고 단계는 인자 순서로 잇는다.
// 같은 속성에 다른 값이 있으면 어느 쪽도 고르지 않고 오류다. 합칠 것이 없으면 nil이다.
func Merge(parts ...jsontext.Value) (jsontext.Value, error) {
	var merged *record.Run
	for _, part := range parts {
		if len(part) == 0 {
			continue
		}
		r, err := record.DecodeRun(bytes.NewReader(part))
		if err != nil {
			return nil, err
		}
		if merged == nil {
			merged = &record.Run{Attrs: record.Span{}}
		}
		for key, value := range r.Attrs {
			if got, ok := merged.Attrs[key]; ok && !reflect.DeepEqual(got, value) {
				return nil, fmt.Errorf("runrecord: 두 기록의 %s가 다름", key)
			}
			merged.Attrs[key] = value
		}
		merged.Steps = append(merged.Steps, r.Steps...)
	}
	if merged == nil {
		return nil, nil
	}
	return json.Marshal(merged)
}
