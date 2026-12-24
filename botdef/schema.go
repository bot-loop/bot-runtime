// Package botdef는 봇 정의 bot.yaml을 읽고 schema/bot.v1.json으로 검사한다.
package botdef

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
	"go.yaml.in/yaml/v4"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
)

// Problem.Code 값. 검사의 어느 단계에서 걸렸는지 나타낸다.
const (
	CodeYAML   = "yaml"
	CodeSchema = "schema"
	CodeDecode = "decode"
)

// Problem은 정의에서 찾은 문제 하나다.
type Problem struct {
	Code    string // CodeYAML, CodeSchema, CodeDecode
	Path    string // JSON Pointer. 예: /budget/timeout. 문서 전체면 빈 문자열
	Keyword string // CodeSchema일 때 어긴 스키마 키워드. 예: required
	Reason  string
}

// InvalidError는 정의가 잘못됐을 때의 오류다.
type InvalidError struct {
	File     string
	Problems []Problem // 1개 이상. Path, Keyword, Reason 순 정렬, 중복 없음
}

func (e *InvalidError) Error() string {
	lines := make([]string, len(e.Problems))
	for i, p := range e.Problems {
		parts := []string{e.File, p.Path, p.Reason}
		if p.Path == "" {
			parts = []string{e.File, p.Reason}
		}
		// 키와 파서 문구에 섞인 줄바꿈이 문제 하나를 여러 줄로 나누지 않게 한다.
		lines[i] = strings.ReplaceAll(strings.Join(parts, ": "), "\n", `\n`)
	}
	return strings.Join(lines, "\n")
}

// Definition은 bot.v1 정의 하나다.
type Definition struct {
	ID        string    `json:"id"`
	Owner     string    `json:"owner"`
	Tier      string    `json:"tier"`
	Enabled   bool      `json:"enabled"`
	Kind      string    `json:"kind"`
	Triggers  []Trigger `json:"triggers"`
	Prompt    *Prompt   `json:"prompt"`
	Entry     string    `json:"entry"`
	Agent     *Agent    `json:"agent"`
	External  *External `json:"external"`
	Models    []Model   `json:"models"`
	Tools     []string  `json:"tools"`
	Actions   []string  `json:"actions"`
	Output    Output    `json:"output"`
	DataScope string    `json:"data_scope"`
	Budget    Budget    `json:"budget"`
}

// Trigger는 봇을 깨우는 조건이다. Source마다 쓰는 필드가 다르다.
type Trigger struct {
	Source    string   `json:"source"`
	App       string   `json:"app"`
	Events    []string `json:"events"`
	Filter    *Filter  `json:"filter"`
	Name      string   `json:"name"`
	Cron      string   `json:"cron"`
	Timezone  string   `json:"timezone"`
	MissedRun string   `json:"missed_run"`
	PostTo    *PostTo  `json:"post_to"`
	ActionIDs []string `json:"action_ids"`
}

// Filter는 트리거가 받을 방, 저장소, 프로젝트를 좁힌다.
type Filter struct {
	Channels     []string `json:"channels"`
	Repositories []string `json:"repositories"`
	Projects     []string `json:"projects"`
}

// PostTo는 예약 실행 결과를 게시할 방이다.
type PostTo struct {
	App     string `json:"app"`
	Channel string `json:"channel"`
}

// Prompt는 프롬프트 파일 위치다.
type Prompt struct {
	File string `json:"file"`
}

// Agent는 에이전트형 봇이 실행할 CLI와 샌드박스 정책 이름이다.
type Agent struct {
	CLI           string `json:"cli"`
	SandboxPolicy string `json:"sandbox_policy"`
}

// External은 공용 워커 밖에서 도는 봇의 실행 출처다.
type External struct {
	RunsOn   string `json:"runs_on"`
	Workflow string `json:"workflow"`
}

// Model은 봇이 부르는 모델 하나다.
type Model struct {
	Provider        string `json:"provider"`
	Name            string `json:"name"`
	ReasoningEffort string `json:"reasoning_effort"` // 없으면 빈 문자열
}

// Output은 실행 결과를 게시하는 규칙이다.
type Output struct {
	Publish   string   `json:"publish"`
	MaxChars  int      `json:"max_chars"`
	LinkHosts []string `json:"link_hosts"`
}

// Budget은 봇의 실행 상한이다.
type Budget struct {
	MaxConcurrency  int      `json:"max_concurrency"`
	MaxRunsPerDay   int      `json:"max_runs_per_day"`
	MaxTokensPerRun int64    `json:"max_tokens_per_run"`
	Timeout         Duration `json:"timeout"`
	MaxCostPerDay   float64  `json:"max_cost_per_day"`
	MaxStepsPerRun  int      `json:"max_steps_per_run"` // 0이면 정의에 없음. 런타임의 기본값을 쓴다
	MaxCostPerRun   float64  `json:"max_cost_per_run"`  // 0이면 정의에 없음. MaxCostPerDay와 같다
}

// Duration은 "90s", "15m" 같은 문자열로 적는 시간이다.
type Duration struct{ time.Duration }

// UnmarshalJSON은 time.ParseDuration 형식의 문자열을 읽는다.
func (d *Duration) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}

var embeddedSchema = sync.OnceValues(func() (*jsonschema.Schema, error) {
	return compileSchema(schemaJSON)
})

// Parse는 bot.yaml 한 개를 읽어 bot.v1로 검사한다. file은 오류에 적을 이름이고 파일을 열지 않는다.
func Parse(file string, data []byte) (*Definition, error) {
	schema, err := embeddedSchema()
	if err != nil {
		return nil, err
	}
	return parse(schema, file, data)
}

func compileSchema(text string) (*jsonschema.Schema, error) {
	const url = "https://github.com/bot-loop/bot-runtime/schema/bot.v1.json"
	doc, err := jsonschema.UnmarshalJSON(strings.NewReader(text))
	if err != nil {
		return nil, fmt.Errorf("botdef: 내장 스키마 읽기: %w", err)
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource(url, doc); err != nil {
		return nil, fmt.Errorf("botdef: 내장 스키마 등록: %w", err)
	}
	schema, err := c.Compile(url)
	if err != nil {
		return nil, fmt.Errorf("botdef: 내장 스키마 컴파일: %w", err)
	}
	return schema, nil
}

func parse(schema *jsonschema.Schema, file string, data []byte) (*Definition, error) {
	invalid := func(problems ...Problem) (*Definition, error) {
		return nil, &InvalidError{File: file, Problems: problems}
	}
	broken := func(code string, err error) (*Definition, error) {
		return invalid(Problem{Code: code, Reason: err.Error()})
	}

	raw, err := readYAML(data)
	if err != nil {
		return broken(CodeYAML, err)
	}
	// 검사와 디코딩은 JSON 값으로 한다. 다른 언어 구현도 같은 값을 본다.
	encoded, err := json.Marshal(raw)
	if err != nil {
		return broken(CodeYAML, err)
	}
	instance, err := jsonschema.UnmarshalJSON(bytes.NewReader(encoded))
	if err != nil {
		return broken(CodeYAML, err)
	}
	if err := schema.Validate(instance); err != nil {
		var verr *jsonschema.ValidationError
		if !errors.As(err, &verr) {
			return nil, fmt.Errorf("botdef: 스키마 검사: %w", err)
		}
		return invalid(schemaProblems(verr)...)
	}

	def := new(Definition)
	dec := json.NewDecoder(bytes.NewReader(encoded))
	dec.DisallowUnknownFields()
	if err := dec.Decode(def); err != nil {
		return broken(CodeDecode, err)
	}
	return def, nil
}

// readYAML은 문서가 정확히 하나인 YAML을 읽는다.
func readYAML(data []byte) (any, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc any
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("빈 문서")
		}
		return nil, err
	}
	var next any
	switch err := dec.Decode(&next); {
	case errors.Is(err, io.EOF):
		return doc, nil
	case err != nil:
		return nil, err
	default:
		return nil, errors.New("문서가 둘 이상")
	}
}

func schemaProblems(root *jsonschema.ValidationError) []Problem {
	printer := message.NewPrinter(language.English)
	var problems []Problem
	add := func(location []string, keyword, reason string) {
		problems = append(problems, Problem{Code: CodeSchema, Path: pointer(location), Keyword: keyword, Reason: reason})
	}
	var walk func(*jsonschema.ValidationError)
	walk = func(e *jsonschema.ValidationError) {
		if len(e.Causes) > 0 {
			for _, cause := range e.Causes {
				walk(cause)
			}
			return
		}
		at := slices.Clip(e.InstanceLocation)
		switch k := e.ErrorKind.(type) {
		case *kind.Required:
			for _, name := range k.Missing {
				add(append(at, name), "required", "필수 필드 누락")
			}
		case *kind.AdditionalProperties:
			for _, name := range k.Properties {
				add(append(at, name), "additionalProperties", "모르는 필드")
			}
		case *kind.FalseSchema:
			add(at, "false", "이 정의에서는 쓸 수 없는 필드")
		default:
			var keyword string
			if path := k.KeywordPath(); len(path) > 0 {
				keyword = path[len(path)-1]
			}
			add(at, keyword, k.LocalizedString(printer))
		}
	}
	walk(root)
	slices.SortFunc(problems, func(a, b Problem) int {
		return cmp.Or(cmp.Compare(a.Path, b.Path), cmp.Compare(a.Keyword, b.Keyword), cmp.Compare(a.Reason, b.Reason))
	})
	return slices.Compact(problems)
}

var pointerEscaper = strings.NewReplacer("~", "~0", "/", "~1")

func pointer(tokens []string) string {
	var b strings.Builder
	for _, t := range tokens {
		b.WriteByte('/')
		b.WriteString(pointerEscaper.Replace(t))
	}
	return b.String()
}

// schemaJSON은 schema/bot.v1.json의 사본이다. go:embed는 상위 디렉터리를 가리킬 수 없어
// 상수로 두고 TestEmbeddedSchemaMatchesFile이 원본과 바이트 단위로 비교한다.
const schemaJSON = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "$id": "https://github.com/bot-loop/bot-runtime/schema/bot.v1.json",
  "title": "bot.v1",
  "description": "봇 정의 bots/<id>/bot.yaml의 형식. 필드 추가만 하위 호환이고 삭제와 의미 변경은 bot.v2로 올린다.",
  "type": "object",
  "additionalProperties": false,
  "required": ["id", "owner", "tier", "enabled", "kind", "triggers", "models", "tools", "actions", "output", "data_scope", "budget"],
  "properties": {
    "id": {"$ref": "#/$defs/slug"},
    "owner": {"$ref": "#/$defs/slug"},
    "tier": {"enum": ["domain", "core"]},
    "enabled": {"type": "boolean"},
    "kind": {"enum": ["declarative", "handler", "agent", "external"]},
    "triggers": {"type": "array", "maxItems": 20, "uniqueItems": true, "items": {"$ref": "#/$defs/trigger"}},
    "prompt": {
      "type": "object",
      "additionalProperties": false,
      "required": ["file"],
      "properties": {"file": {"$ref": "#/$defs/file"}}
    },
    "entry": {"$ref": "#/$defs/slug"},
    "agent": {
      "type": "object",
      "additionalProperties": false,
      "required": ["cli", "sandbox_policy"],
      "properties": {
        "cli": {"enum": ["claude-code", "codex"]},
        "sandbox_policy": {"$ref": "#/$defs/slug"}
      }
    },
    "external": {
      "type": "object",
      "additionalProperties": false,
      "required": ["runs_on"],
      "properties": {
        "runs_on": {"enum": ["temporal", "github_actions"]},
        "workflow": {
          "type": "string",
          "maxLength": 255,
          "pattern": "^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_][A-Za-z0-9._-]*/\\.github/workflows/[A-Za-z0-9_][A-Za-z0-9._-]*\\.ya?ml$"
        }
      },
      "if": {"required": ["runs_on"], "properties": {"runs_on": {"const": "github_actions"}}},
      "then": {"required": ["workflow"]},
      "else": {"properties": {"workflow": false}}
    },
    "models": {
      "type": "array",
      "maxItems": 5,
      "uniqueItems": true,
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["provider", "name"],
        "properties": {
          "provider": {"$ref": "#/$defs/slug"},
          "name": {"type": "string", "pattern": "^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$"},
          "reasoning_effort": {"$ref": "#/$defs/name"}
        }
      }
    },
    "tools": {"type": "array", "maxItems": 50, "uniqueItems": true, "items": {"$ref": "#/$defs/name"}},
    "actions": {"type": "array", "maxItems": 20, "uniqueItems": true, "items": {"$ref": "#/$defs/name"}},
    "output": {
      "type": "object",
      "additionalProperties": false,
      "required": ["publish"],
      "properties": {
        "publish": {"enum": ["origin", "none"]},
        "max_chars": {"type": "integer", "minimum": 1, "maximum": 40000},
        "link_hosts": {"type": "array", "maxItems": 50, "uniqueItems": true, "items": {"$ref": "#/$defs/host"}}
      },
      "if": {"required": ["publish"], "properties": {"publish": {"const": "origin"}}},
      "then": {"required": ["max_chars", "link_hosts"]},
      "else": {"properties": {"max_chars": false, "link_hosts": false}}
    },
    "data_scope": {"enum": ["internal", "customer"]},
    "budget": {
      "type": "object",
      "additionalProperties": false,
      "required": ["max_concurrency", "max_runs_per_day", "max_tokens_per_run", "timeout", "max_cost_per_day"],
      "properties": {
        "max_concurrency": {"type": "integer", "minimum": 1, "maximum": 1000},
        "max_runs_per_day": {"type": "integer", "minimum": 1, "maximum": 1000000},
        "max_tokens_per_run": {"type": "integer", "minimum": 0, "maximum": 100000000},
        "timeout": {"type": "string", "pattern": "^([1-9][0-9]{0,3}s|[1-9][0-9]{0,2}m|([1-9]|1[0-9]|2[0-4])h)$"},
        "max_cost_per_day": {"type": "number", "minimum": 0, "maximum": 10000},
        "max_steps_per_run": {"type": "integer", "minimum": 1, "maximum": 10000},
        "max_cost_per_run": {"type": "number", "exclusiveMinimum": 0, "maximum": 10000}
      }
    }
  },
  "allOf": [
    {
      "if": {
        "required": ["kind", "external"],
        "properties": {
          "kind": {"const": "external"},
          "external": {"type": "object", "required": ["runs_on"], "properties": {"runs_on": {"const": "github_actions"}}}
        }
      },
      "then": {"properties": {"triggers": {"maxItems": 0}, "output": {"properties": {"publish": {"const": "none"}}}}},
      "else": {"properties": {"triggers": {"minItems": 1}}}
    },
    {
      "if": {"required": ["kind"], "properties": {"kind": {"const": "declarative"}}},
      "then": {
        "required": ["prompt"],
        "properties": {"models": {"minItems": 1, "maxItems": 1}, "entry": false, "agent": false, "external": false}
      }
    },
    {
      "if": {"required": ["kind"], "properties": {"kind": {"const": "handler"}}},
      "then": {"required": ["entry"], "properties": {"prompt": false, "agent": false, "external": false}}
    },
    {
      "if": {"required": ["kind"], "properties": {"kind": {"const": "agent"}}},
      "then": {
        "required": ["prompt", "agent"],
        "properties": {"models": {"minItems": 1, "maxItems": 1}, "entry": false, "external": false}
      }
    },
    {
      "if": {"required": ["kind"], "properties": {"kind": {"const": "external"}}},
      "then": {"required": ["external"], "properties": {"prompt": false, "entry": false, "agent": false}}
    },
    {
      "if": {"required": ["models"], "properties": {"models": {"type": "array", "maxItems": 0}}},
      "then": {"properties": {"budget": {"properties": {"max_tokens_per_run": {"const": 0}, "max_cost_per_day": {"const": 0}, "max_steps_per_run": false, "max_cost_per_run": false}}}},
      "else": {"properties": {"budget": {"properties": {"max_tokens_per_run": {"minimum": 1}, "max_cost_per_day": {"exclusiveMinimum": 0}}}}}
    },
    {
      "if": {"required": ["output"], "properties": {"output": {"type": "object", "required": ["publish"], "properties": {"publish": {"const": "none"}}}}},
      "then": {"properties": {"triggers": {"items": {"properties": {"post_to": false}}}}}
    }
  ],
  "$defs": {
    "slug": {"type": "string", "pattern": "^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$"},
    "name": {"type": "string", "pattern": "^[a-z][a-z0-9_]{0,63}$"},
    "config_ref": {"type": "string", "pattern": "^config\\.[a-z][a-z0-9_]{0,63}$"},
    "file": {
      "type": "string",
      "maxLength": 200,
      "pattern": "^[A-Za-z0-9_][A-Za-z0-9_-]*(\\.[A-Za-z0-9_-]+)*(/[A-Za-z0-9_][A-Za-z0-9_-]*(\\.[A-Za-z0-9_-]+)*)*$"
    },
    "repository": {
      "type": "string",
      "maxLength": 140,
      "pattern": "^(config\\.[a-z][a-z0-9_]{0,63}|[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_][A-Za-z0-9._-]*)$"
    },
    "host": {
      "type": "string",
      "maxLength": 253,
      "pattern": "^(config\\.[a-z][a-z0-9_]{0,63}|[a-z0-9]([a-z0-9-]*[a-z0-9])?(\\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+)$"
    },
    "slack_app": {"enum": ["chat", "approval", "notify"]},
    "trigger": {
      "type": "object",
      "required": ["source"],
      "properties": {"source": {"enum": ["slack", "github", "jira", "schedule", "button"]}},
      "allOf": [
        {"if": {"required": ["source"], "properties": {"source": {"const": "slack"}}}, "then": {"$ref": "#/$defs/slack_trigger"}},
        {"if": {"required": ["source"], "properties": {"source": {"const": "github"}}}, "then": {"$ref": "#/$defs/github_trigger"}},
        {"if": {"required": ["source"], "properties": {"source": {"const": "jira"}}}, "then": {"$ref": "#/$defs/jira_trigger"}},
        {"if": {"required": ["source"], "properties": {"source": {"const": "schedule"}}}, "then": {"$ref": "#/$defs/schedule_trigger"}},
        {"if": {"required": ["source"], "properties": {"source": {"const": "button"}}}, "then": {"$ref": "#/$defs/button_trigger"}}
      ]
    },
    "slack_trigger": {
      "type": "object",
      "additionalProperties": false,
      "required": ["source", "app", "events"],
      "properties": {
        "source": true,
        "app": {"$ref": "#/$defs/slack_app"},
        "events": {
          "type": "array",
          "minItems": 1,
          "uniqueItems": true,
          "items": {"enum": ["app_mention", "message.channels", "message.groups", "message.im"]}
        },
        "filter": {
          "type": "object",
          "additionalProperties": false,
          "required": ["channels"],
          "properties": {"channels": {"type": "array", "minItems": 1, "uniqueItems": true, "items": {"$ref": "#/$defs/config_ref"}}}
        }
      },
      "if": {"required": ["events"], "properties": {"events": {"items": {"const": "message.im"}}}},
      "then": {"properties": {"filter": false}},
      "else": {"required": ["filter"]}
    },
    "github_trigger": {
      "type": "object",
      "additionalProperties": false,
      "required": ["source", "events", "filter"],
      "properties": {
        "source": true,
        "events": {
          "type": "array",
          "minItems": 1,
          "uniqueItems": true,
          "items": {"type": "string", "maxLength": 100, "pattern": "^[a-z][a-z_]*(\\.[a-z][a-z_]*)?$"}
        },
        "filter": {
          "type": "object",
          "additionalProperties": false,
          "required": ["repositories"],
          "properties": {"repositories": {"type": "array", "minItems": 1, "uniqueItems": true, "items": {"$ref": "#/$defs/repository"}}}
        }
      }
    },
    "jira_trigger": {
      "type": "object",
      "additionalProperties": false,
      "required": ["source", "events", "filter"],
      "properties": {
        "source": true,
        "events": {
          "type": "array",
          "minItems": 1,
          "uniqueItems": true,
          "items": {"type": "string", "maxLength": 100, "pattern": "^(jira:)?[a-z][a-z_]*$"}
        },
        "filter": {
          "type": "object",
          "additionalProperties": false,
          "required": ["projects"],
          "properties": {"projects": {"type": "array", "minItems": 1, "uniqueItems": true, "items": {"$ref": "#/$defs/config_ref"}}}
        }
      }
    },
    "schedule_trigger": {
      "type": "object",
      "additionalProperties": false,
      "required": ["source", "name", "cron", "timezone", "missed_run"],
      "properties": {
        "source": true,
        "name": {"$ref": "#/$defs/slug"},
        "cron": {"type": "string", "maxLength": 100, "pattern": "^[0-9A-Z*,/-]+( [0-9A-Z*,/-]+){4}$"},
        "timezone": {"type": "string", "maxLength": 64, "pattern": "^(UTC|[A-Z][A-Za-z_]+(/[A-Z][A-Za-z0-9_+-]*){1,2})$"},
        "missed_run": {"enum": ["skip", "run_once"]},
        "post_to": {
          "type": "object",
          "additionalProperties": false,
          "required": ["app", "channel"],
          "properties": {"app": {"$ref": "#/$defs/slack_app"}, "channel": {"$ref": "#/$defs/config_ref"}}
        }
      }
    },
    "button_trigger": {
      "type": "object",
      "additionalProperties": false,
      "required": ["source", "app", "action_ids"],
      "properties": {
        "source": true,
        "app": {"$ref": "#/$defs/slack_app"},
        "action_ids": {"type": "array", "minItems": 1, "uniqueItems": true, "items": {"$ref": "#/$defs/name"}}
      }
    }
  }
}
`
