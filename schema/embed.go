// Package schema는 경계 형식의 원본 JSON Schema를 Go 패키지에 넘긴다.
package schema

import _ "embed"

// EventV1은 event.v1.json이다.
//
//go:embed event.v1.json
var EventV1 string
