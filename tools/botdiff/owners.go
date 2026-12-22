package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/bot-loop/bot-runtime/botdef"
	"go.yaml.in/yaml/v4"
)

const (
	teamsFile      = "tools/botdiff/teams.yaml"
	codeownersFile = ".github/CODEOWNERS"
)

// teams는 teams.yaml이다. 워크플로 토큰으로는 조직 팀 구성원을 읽을 수 없어 로그인을 파일에 적는다.
type teams struct {
	Runtime string              `yaml:"runtime"` // 런타임 담당 팀
	Members map[string][]string `yaml:"members"` // 팀 → GitHub 로그인
}

func readTeams(root string) (*teams, error) {
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(teamsFile)))
	if err != nil {
		return nil, err
	}
	t := new(teams)
	if err := yaml.Load(data, t, yaml.WithKnownFields()); err != nil {
		return nil, fmt.Errorf("%s: %w", teamsFile, err)
	}
	if len(t.Members[t.Runtime]) == 0 {
		return nil, fmt.Errorf("%s: 런타임 담당 팀 %q의 구성원이 없음", teamsFile, t.Runtime)
	}
	return t, nil
}

func (t *teams) has(team, login string) bool {
	return slices.ContainsFunc(t.Members[team], func(m string) bool { return strings.EqualFold(m, login) })
}

// rule은 CODEOWNERS 한 줄이다.
type rule struct {
	path   string
	owners []string
}

// plainPath는 읽을 수 있는 CODEOWNERS 패턴이다. 와일드카드와 /로 시작하지 않는 패턴은
// 어느 정의에 걸리는지 잘못 판단할 수 있어 받지 않는다.
var plainPath = regexp.MustCompile(`^/[A-Za-z0-9._/-]+$`)

func readCodeowners(root string) (rules []rule, problems []string, err error) {
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(codeownersFile)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, []string{codeownersFile + ": 파일이 없음"}, nil
	}
	if err != nil {
		return nil, nil, err
	}
	for i, line := range strings.Split(string(data), "\n") {
		line, _, _ = strings.Cut(line, "#")
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if !plainPath.MatchString(fields[0]) {
			problems = append(problems, fmt.Sprintf("%s:%d: 패턴 %q는 쓸 수 없음. /로 시작하는 경로만 적음", codeownersFile, i+1, fields[0]))
			continue
		}
		rules = append(rules, rule{fields[0], fields[1:]})
	}
	return rules, problems, nil
}

// checkOwners는 정의마다 CODEOWNERS에 /bots/<id>/ 줄이 있고, 그 소유자가 정의의 owner 팀
// (tier: core면 런타임 담당 팀) 구성원인지 확인한다.
func checkOwners(root string, defs []*botdef.Definition) ([]string, error) {
	t, err := readTeams(root)
	if err != nil {
		return nil, err
	}
	rules, problems, err := readCodeowners(root)
	if err != nil {
		return nil, err
	}
	for _, d := range defs {
		dir := "/bots/" + d.ID + "/"
		report := func(format string, args ...any) {
			problems = append(problems, fmt.Sprintf("bots/%s: ", d.ID)+fmt.Sprintf(format, args...))
		}
		if len(t.Members[d.Owner]) == 0 {
			report("owner %q의 구성원이 %s에 없음", d.Owner, teamsFile)
			continue
		}
		// 같은 파일에 여러 줄이 맞으면 GitHub은 마지막 줄만 쓴다. 하위 경로 줄도 일부 파일의 소유자를 바꾼다.
		var last rule
		for _, r := range rules {
			if strings.HasPrefix(dir, r.path) || strings.HasPrefix(r.path, dir) {
				last = r
			}
		}
		if last.path != dir {
			report("%s에 %s 줄이 없거나 뒤의 %q 줄이 덮어씀", codeownersFile, dir, last.path)
			continue
		}
		team := d.Owner
		if d.Tier == "core" {
			team = t.Runtime
		}
		if len(last.owners) == 0 {
			report("%s의 %s 줄에 소유자가 없음", codeownersFile, dir)
		}
		for _, o := range last.owners {
			if login, ok := strings.CutPrefix(o, "@"); !ok || !t.has(team, login) {
				report("%s의 %s 소유자 %s가 %s 구성원이 아님", codeownersFile, dir, o, team)
			}
		}
	}
	return problems, nil
}
