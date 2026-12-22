// genactions는 ontology 저장소의 actions/ 정의에서 registry/actions.json을 만들어 표준 출력에 쓴다.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"

	"go.yaml.in/yaml/v4"

	"github.com/bot-loop/bot-runtime/registry"
)

const usage = "사용법: genactions <ontology 커밋 40자> <그 커밋의 actions 디렉터리>\n"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run의 종료 코드: 0 성공, 1 읽기 실패, 2 잘못된 사용.
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) != 2 {
		_, _ = io.WriteString(stderr, usage)
		return 2
	}
	data, err := generate(args[0], os.DirFS(args[1]))
	if err == nil {
		_, err = stdout.Write(data)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "genactions: %s: %v\n", args[1], err)
		return 1
	}
	return 0
}

// 브랜치나 태그 이름은 가리키는 내용이 바뀌므로 받지 않는다.
var commitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

func generate(commit string, dir fs.FS) ([]byte, error) {
	if !commitSHA.MatchString(commit) {
		return nil, fmt.Errorf("커밋 %q가 40자 SHA가 아님", commit)
	}
	entries, err := fs.ReadDir(dir, ".")
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, errors.New("액션 유형 정의가 없음")
	}
	file := registry.ActionsFile{OntologyCommit: commit}
	for _, e := range entries {
		action, err := readAction(dir, e.Name())
		if err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		file.Actions = append(file.Actions, action)
	}
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// readAction은 등록부에 쓰는 필드만 읽는다. 나머지 필드의 검사는 ontology lint가 맡는다.
func readAction(dir fs.FS, name string) (registry.Action, error) {
	data, err := fs.ReadFile(dir, name)
	if err != nil {
		return registry.Action{}, err
	}
	var def struct {
		APIVersion string `yaml:"api_version"`
		ID         string `yaml:"id"`
		Proposers  struct {
			Bots []string `yaml:"bots"`
		} `yaml:"proposers"`
	}
	if err := yaml.Load(data, &def); err != nil {
		return registry.Action{}, err
	}
	if def.APIVersion != "action_type.v1" {
		return registry.Action{}, fmt.Errorf("api_version %q를 읽을 수 없음", def.APIVersion)
	}
	if name != def.ID+".yaml" {
		return registry.Action{}, fmt.Errorf("id %q가 파일 이름과 다름", def.ID)
	}
	// ontology의 버전 규칙: 파일 바이트의 SHA-256 앞 16자.
	sum := sha256.Sum256(data)
	return registry.Action{
		ID:           def.ID,
		Version:      hex.EncodeToString(sum[:8]),
		ProposerBots: append([]string{}, def.Proposers.Bots...), // 없으면 null이 아니라 []
	}, nil
}
