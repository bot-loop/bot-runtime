// Package schema는 경계 형식의 원본 JSON Schema를 Go 패키지에 넘기고 문서를 검사한다.
package schema

import _ "embed"

// EventV1은 event.v1.json이다.
//
//go:embed event.v1.json
var EventV1 string

// TaskV1은 task.v1.json이다.
//
//go:embed task.v1.json
var TaskV1 string

// OutputV1은 output.v1.json이다.
//
//go:embed output.v1.json
var OutputV1 string

// WltokenV1은 wltoken.v1.json이다.
//
//go:embed wltoken.v1.json
var WltokenV1 string
