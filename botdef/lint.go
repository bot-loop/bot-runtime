package botdef

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/bot-loop/bot-runtime/registry"
)

// CodeLint는 스키마를 통과한 뒤의 의미 검사에서 걸린 문제다. Keyword에 규칙 이름을 적는다.
const CodeLint = "lint"

// Lint의 의미 검사 규칙 이름. CodeLint 문제의 Keyword다.
const (
	RuleSymlink       = "symlink" // 심볼릭 링크와 일반 파일이 아닌 항목
	RuleMissing       = "missing" // bot.yaml, runtime.yaml, 정의 자체가 없음
	RuleDirName       = "dir_name"
	RuleDuplicateID   = "duplicate_id"
	RulePromptFile    = "prompt_file"
	RuleExternalModel = "external_model"
	RuleAgentTimeout  = "agent_timeout"
	RuleScheduleName  = "duplicate_schedule_name"
	RuleCron          = "cron"
	RuleTimezone      = "timezone"
	RuleConcurrency   = "total_concurrency"
)

const (
	runtimeFile     = "runtime.yaml"
	maxAgentTimeout = 30 * time.Minute
)

// RuntimeConfig는 정의 디렉터리들의 상위 디렉터리에 있는 runtime.yaml이다. 정의 하나로는 알 수 없는 값을 둔다.
type RuntimeConfig struct {
	MaxTotalConcurrency int      `json:"max_total_concurrency"`
	InternalProviders   []string `json:"internal_providers"` // 여기 없는 모델 제공자는 외부로 본다
}

// Lint는 dir/<id>/bot.yaml을 모두 읽어 스키마 검사, 의미 검사, 내장 등록부와의 대조를 한다.
// defs는 스키마를 통과한 정의이고, invalid가 비어 있지 않으면 dir 전체를 쓰면 안 된다.
// err는 디렉터리를 읽지 못하는 등 검사를 할 수 없을 때만 돌려준다.
func Lint(dir string) (defs []*Definition, invalid []*InvalidError, err error) {
	reg, err := registry.Load()
	if err != nil {
		return nil, nil, err
	}
	return lint(dir, reg)
}

func lint(dir string, reg *registry.Registry) (defs []*Definition, invalid []*InvalidError, err error) {
	dir = cleanRoot(dir)
	files, irregular, err := readTree(dir)
	if err != nil {
		return nil, nil, err
	}
	// root가 링크면 안을 읽지 않는다. 검사를 이어 가면 읽지 않은 파일이 "없음"으로 보고된다.
	if len(irregular) == 1 && irregular[0].path == "." {
		p := Problem{Code: CodeLint, Keyword: RuleSymlink, Reason: irregular[0].reason}
		return nil, []*InvalidError{{File: dir, Problems: []Problem{p}}}, nil
	}
	problems := map[string][]Problem{} // dir 기준 / 경로 → 문제
	report := func(file, pointer, rule, format string, args ...any) {
		problems[file] = append(problems[file], Problem{Code: CodeLint, Path: pointer, Keyword: rule, Reason: fmt.Sprintf(format, args...)})
	}
	for _, e := range irregular {
		report(e.path, "", RuleSymlink, "%s", e.reason)
	}

	bots, err := botDirs(dir)
	if err != nil {
		return nil, nil, err
	}
	if len(bots) == 0 {
		report(".", "", RuleMissing, "정의 디렉터리가 하나도 없음")
	}

	config, err := readRuntime(files)
	if err != nil {
		report(runtimeFile, "", RuleMissing, "%v", err)
	}

	owners := map[string][]string{} // id → 그 id를 쓰는 bot.yaml
	total := 0
	for _, bot := range bots {
		file := path.Join(bot, definitionFile)
		data, ok := files[file]
		if !ok {
			report(file, "", RuleMissing, "정의 파일이 없음")
			continue
		}
		def, err := Parse(file, data)
		var bad *InvalidError
		switch {
		case errors.As(err, &bad):
			problems[file] = append(problems[file], bad.Problems...)
			continue
		case err != nil:
			return nil, nil, err
		}
		defs = append(defs, def)
		owners[def.ID] = append(owners[def.ID], file)
		total += def.Budget.MaxConcurrency

		if def.ID != bot {
			report(file, "/id", RuleDirName, "id %q가 디렉터리 이름 %q와 다름", def.ID, bot)
		}
		if def.Prompt != nil {
			if _, ok := files[path.Join(bot, def.Prompt.File)]; !ok {
				report(file, "/prompt/file", RulePromptFile, "파일 %q가 없음", def.Prompt.File)
			}
		}
		if def.DataScope == "customer" && config != nil {
			for i, m := range def.Models {
				if !slices.Contains(config.InternalProviders, m.Provider) {
					report(file, fmt.Sprintf("/models/%d/provider", i), RuleExternalModel,
						"data_scope가 customer이면 %s의 internal_providers에 없는 제공자 %q를 쓸 수 없음", runtimeFile, m.Provider)
				}
			}
		}
		if def.Kind == "agent" && def.Budget.Timeout.Duration > maxAgentTimeout {
			report(file, "/budget/timeout", RuleAgentTimeout, "kind agent의 timeout은 %d분 이하", int(maxAgentTimeout.Minutes()))
		}
		reportDef := func(pointer, rule, format string, args ...any) {
			report(file, pointer, rule, format, args...)
		}
		checkSchedules(def, reportDef)
		checkRegistry(def, reg, reportDef)
		checkQueue(def, reportDef)
	}

	for id, used := range owners {
		if len(used) < 2 {
			continue
		}
		for _, file := range used {
			report(file, "/id", RuleDuplicateID, "id %q를 여러 정의가 씀: %s", id, strings.Join(used, ", "))
		}
	}
	if config != nil && total > config.MaxTotalConcurrency {
		report(runtimeFile, "/max_total_concurrency", RuleConcurrency,
			"정의의 budget.max_concurrency 합 %d이 상한 %d을 넘음", total, config.MaxTotalConcurrency)
	}

	for _, file := range slices.Sorted(maps.Keys(problems)) {
		invalid = append(invalid, &InvalidError{File: filepath.Join(dir, filepath.FromSlash(file)), Problems: problems[file]})
	}
	return defs, invalid, nil
}

// botDirs는 dir 바로 아래의 정의 디렉터리 이름이다. 빈 디렉터리도 정의 파일이 없다고 알려야 해서
// 파일 목록이 아니라 디렉터리 항목을 읽는다.
func botDirs(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("botdef: %w", err)
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

// ReadRuntime은 dir/runtime.yaml을 Lint와 같은 규칙으로 읽는다. 심볼릭 링크는 없는 파일로 본다.
func ReadRuntime(dir string) (*RuntimeConfig, error) {
	files, _, err := readTree(cleanRoot(dir))
	if err != nil {
		return nil, err
	}
	config, err := readRuntime(files)
	if err != nil {
		return nil, fmt.Errorf("botdef: %s: %w", filepath.Join(dir, runtimeFile), err)
	}
	return config, nil
}

func readRuntime(files map[string][]byte) (*RuntimeConfig, error) {
	data, ok := files[runtimeFile]
	if !ok {
		return nil, errors.New("런타임 설정 파일이 없음")
	}
	raw, err := readYAML(data)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	config := new(RuntimeConfig)
	dec := json.NewDecoder(bytes.NewReader(encoded))
	dec.DisallowUnknownFields()
	if err := dec.Decode(config); err != nil {
		return nil, err
	}
	if config.MaxTotalConcurrency < 1 {
		return nil, errors.New("max_total_concurrency는 1 이상이어야 함")
	}
	return config, nil
}

// checkSchedules는 스키마가 형식만 보는 schedule 트리거의 값을 확인한다.
func checkSchedules(def *Definition, report func(pointer, rule, format string, args ...any)) {
	names := map[string]bool{}
	for i, t := range def.Triggers {
		if t.Source != "schedule" {
			continue
		}
		at := fmt.Sprintf("/triggers/%d", i)
		if names[t.Name] {
			report(at+"/name", RuleScheduleName, "schedule 이름 %q가 중복", t.Name)
		}
		names[t.Name] = true
		switch schedule, err := cron.ParseStandard(t.Cron); {
		case err != nil:
			report(at+"/cron", RuleCron, "%v", err)
		case schedule.Next(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)).IsZero():
			report(at+"/cron", RuleCron, "%q에 맞는 날짜가 없음", t.Cron)
		}
		if _, err := time.LoadLocation(t.Timezone); err != nil {
			report(at+"/timezone", RuleTimezone, "%v", err)
		}
	}
}
