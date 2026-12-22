package botdef

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/text/unicode/norm"
)

const definitionFile = "bot.yaml"

// Version은 정의 디렉터리 하나의 내용 해시다. 실행 기록 bot.version에 이 값을 적는다.
//
// 파일마다 "경로 NUL 길이 NUL 내용"을 경로의 바이트 순서로 이어 SHA-256을 구하고 앞 16자를 쓴다.
// 운영체제가 달라도 같도록 경로 구분자는 /, 경로는 NFC, 줄바꿈 CRLF는 LF로 맞춘다.
// 점으로 시작하는 이름(.DS_Store 등)은 빼고, 심볼릭 링크와 일반 파일이 아닌 항목이 있으면 거부한다.
func Version(dir string) (string, error) {
	dir = cleanRoot(dir)
	files, irregular, err := readTree(dir)
	if err != nil {
		return "", err
	}
	if len(irregular) > 0 {
		var errs []error
		for _, p := range irregular {
			errs = append(errs, fmt.Errorf("botdef: %s: %s", filepath.Join(dir, p.path), p.reason))
		}
		return "", errors.Join(errs...)
	}
	if _, ok := files[definitionFile]; !ok {
		return "", fmt.Errorf("botdef: %s: %s 없음", dir, definitionFile)
	}
	h := sha256.New()
	for _, path := range slices.Sorted(maps.Keys(files)) {
		data := bytes.ReplaceAll(files[path], []byte("\r\n"), []byte("\n"))
		h.Write(fmt.Appendf(nil, "%s\x00%d\x00", path, len(data)))
		h.Write(data)
	}
	return hex.EncodeToString(h.Sum(nil))[:16], nil
}

type irregularEntry struct {
	path   string // root 기준 / 경로. root 자체는 "."
	reason string
}

// cleanRoot는 지정한 경로를 filepath.Clean으로 정리한다. 끝에 "/"나 "/."가 남으면
// os.Lstat이 링크를 따라가 링크 판별이 빠진다. ".."은 링크 대상이 아니라 적힌 경로를 기준으로 푼다.
// 빈 문자열은 현재 디렉터리로 바뀌지 않게 그대로 둔다.
func cleanRoot(dir string) string {
	if dir == "" {
		return ""
	}
	return filepath.Clean(dir)
}

// readTree는 root 아래 일반 파일을 읽는다. 심볼릭 링크는 따라가지 않고 irregular로 돌려준다.
// 링크를 따라가면 정의 밖의 파일이 프롬프트나 버전에 들어온다.
func readTree(root string) (files map[string][]byte, irregular []irregularEntry, err error) {
	info, err := os.Lstat(root)
	if err != nil {
		return nil, nil, fmt.Errorf("botdef: %w", err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return nil, []irregularEntry{{".", "심볼릭 링크는 쓸 수 없음"}}, nil
	}
	if !info.IsDir() {
		return nil, nil, fmt.Errorf("botdef: %s: 디렉터리가 아님", root)
	}
	files = map[string][]byte{}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == root {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = norm.NFC.String(filepath.ToSlash(rel))
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			irregular = append(irregular, irregularEntry{rel, "심볼릭 링크는 쓸 수 없음"})
		case strings.HasPrefix(d.Name(), "."):
			if d.IsDir() {
				return fs.SkipDir
			}
		case d.IsDir():
		case !d.Type().IsRegular():
			irregular = append(irregular, irregularEntry{rel, "일반 파일이 아님"})
		default:
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			files[rel] = data
		}
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("botdef: %w", err)
	}
	return files, irregular, nil
}
