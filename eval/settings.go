package eval

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"github.com/bot-loop/bot-runtime/botdef"
)

// Settings는 답의 품질을 바꾸는 설정 전부다.
type Settings struct {
	Provider        string            `json:"provider"`
	Model           string            `json:"model"`
	ReasoningEffort string            `json:"reasoning_effort"`
	Prompt          string            `json:"prompt"`
	Skills          map[string]string `json:"skills"` // 정의 디렉터리의 나머지 파일. 경로 → 내용
	Tools           []string          `json:"tools"`
}

// Hash는 설정 해시다. 모델 버전이 그대로여도 프롬프트나 추론 강도가 바뀌면 달라진다.
func (s Settings) Hash() (string, error) {
	data, err := json.Marshal(s) // 맵 키는 정렬된다
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:16], nil
}

// loadSettings는 botdef.Lint를 통과한 선언형 정의의 설정을 읽는다.
func loadSettings(dir string, def *botdef.Definition, effort string) (Settings, error) {
	s := Settings{
		Provider:        def.Models[0].Provider,
		Model:           def.Models[0].Name,
		ReasoningEffort: effort,
		Skills:          map[string]string{},
		Tools:           def.Tools,
	}
	root := os.DirFS(dir)
	err := fs.WalkDir(root, ".", func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil || path == ".":
			return err
		case path == Dir || strings.HasPrefix(d.Name(), "."): // 점 파일은 정의 버전에도 들어가지 않는다
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		case d.IsDir() || path == "bot.yaml":
			return nil
		}
		data, err := fs.ReadFile(root, path)
		if err != nil {
			return err
		}
		text := strings.ReplaceAll(string(data), "\r\n", "\n")
		if path == def.Prompt.File {
			s.Prompt = text
		} else {
			s.Skills[path] = text
		}
		return nil
	})
	if err != nil {
		return Settings{}, fmt.Errorf("설정을 읽을 수 없음: %w", err)
	}
	return s, nil
}
