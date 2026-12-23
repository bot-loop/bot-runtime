// Package registry는 봇 정의가 참조할 수 있는 도구와 액션 유형의 목록이다.
package registry

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"

	"go.yaml.in/yaml/v4"
)

//go:embed tools.yaml
var toolsYAML []byte

// actionsJSON은 genactions가 ontology 저장소의 actions/에서 만든다. 손으로 고치지 않는다.
//
//go:embed actions.json
var actionsJSON []byte

// Tool은 BotGuardPath와 OntologyQuery 가운데 하나만 갖는다.
type Tool struct {
	ReadOnly      bool   `yaml:"read_only"`
	BotGuardPath  string `yaml:"bot_guard_path"`
	OntologyQuery string `yaml:"ontology_query"`
}

type Action struct {
	ID           string   `json:"id"`
	Version      string   `json:"version"`       // ontology가 정의 파일 바이트로 계산하는 버전과 같은 값
	ProposerBots []string `json:"proposer_bots"` // 비어 있으면 어떤 봇도 제안할 수 없다
}

// ActionsFile은 actions.json의 형식이다.
type ActionsFile struct {
	OntologyCommit string   `json:"ontology_commit"`
	Actions        []Action `json:"actions"`
}

type Registry struct {
	Tools   map[string]Tool   // 도구 이름이 키
	Actions map[string]Action // 액션 유형 id가 키
}

// Load는 바이너리에 내장한 등록부를 읽는다. 오류는 봇 정의가 아니라 등록부 파일의 결함이다.
func Load() (*Registry, error) {
	tools, err := parseTools(toolsYAML)
	if err != nil {
		return nil, fmt.Errorf("registry: tools.yaml: %w", err)
	}
	actions, err := parseActions(actionsJSON)
	if err != nil {
		return nil, fmt.Errorf("registry: actions.json: %w", err)
	}
	return &Registry{Tools: tools, Actions: actions}, nil
}

var (
	toolName      = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`) // bot.v1의 tools 항목과 같은 형식
	botGuardPath  = regexp.MustCompile(`^(/([A-Za-z0-9._~-]+|\{[a-z][a-z0-9_]*\}))+$`)
	ontologyQuery = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)
)

func parseTools(data []byte) (map[string]Tool, error) {
	var tools map[string]Tool
	if err := yaml.Load(data, &tools, yaml.WithKnownFields()); err != nil {
		return nil, err
	}
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(tools)) {
		tool := tools[name]
		if !toolName.MatchString(name) {
			errs = append(errs, fmt.Errorf("도구 이름 %q의 형식이 틀림", name))
		}
		switch {
		case (tool.BotGuardPath == "") == (tool.OntologyQuery == ""):
			errs = append(errs, fmt.Errorf("%s: bot_guard_path와 ontology_query 가운데 하나만 있어야 함", name))
		case tool.BotGuardPath != "" && !botGuardPath.MatchString(tool.BotGuardPath):
			errs = append(errs, fmt.Errorf("%s: bot_guard_path %q의 형식이 틀림", name, tool.BotGuardPath))
		case tool.OntologyQuery != "" && !ontologyQuery.MatchString(tool.OntologyQuery):
			errs = append(errs, fmt.Errorf("%s: ontology_query %q의 형식이 틀림", name, tool.OntologyQuery))
		}
	}
	return tools, errors.Join(errs...)
}

func parseActions(data []byte) (map[string]Action, error) {
	var file ActionsFile
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&file); err != nil {
		return nil, err
	}
	actions := map[string]Action{}
	for i, a := range file.Actions {
		if a.ID == "" {
			return nil, fmt.Errorf("actions[%d]: id가 비어 있음", i)
		}
		if _, ok := actions[a.ID]; ok {
			return nil, fmt.Errorf("actions[%d]: id %q가 중복됨", i, a.ID)
		}
		actions[a.ID] = a
	}
	return actions, nil
}
