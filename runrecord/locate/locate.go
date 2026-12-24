// Package locate는 실행 기록의 bot.version으로 그 시점의 정의를 저장소 이력에서 찾는다.
package locate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/bot-loop/bot-runtime/botdef"
)

// Commit은 정의 디렉터리 dir의 버전이 version이던 가장 새로운 커밋을 HEAD의 이력에서 찾는다.
// dir이 지금은 지워졌어도 상위 디렉터리가 있으면 찾는다.
func Commit(ctx context.Context, dir, version string) (string, error) {
	r := repository{parent: filepath.Dir(filepath.Clean(dir)), name: filepath.Base(dir)}
	log, err := r.git(ctx, "log", "--full-history", "--format=%H", "--", r.name)
	if err != nil {
		return "", err
	}
	for commit := range strings.FieldsSeq(string(log)) {
		got, err := r.version(ctx, commit)
		if err != nil {
			return "", err
		}
		if got == version {
			return commit, nil
		}
	}
	return "", fmt.Errorf("%s의 이력에 버전 %s이 없음. 얕은 clone이면 git fetch --unshallow 뒤에 다시 실행", dir, version)
}

type repository struct{ parent, name string }

func (r repository) git(ctx context.Context, args ...string) ([]byte, error) {
	out, err := exec.CommandContext(ctx, "git", append([]string{"-C", r.parent}, args...)...).Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, bytes.TrimSpace(exit.Stderr))
	}
	return out, err
}

// version은 commit에 있던 정의의 버전이다. 정의가 없거나 버전을 계산할 수 없는 커밋은 배포할 수 없어 빈 문자열이다.
func (r repository) version(ctx context.Context, commit string) (string, error) {
	list, err := r.git(ctx, "ls-tree", "-r", "-z", commit, "--", r.name+"/")
	if err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp("", "botdef-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	for entry := range strings.SplitSeq(string(list), "\x00") {
		meta, path, ok := strings.Cut(entry, "\t") // <mode> <type> <id>\t<path>
		if !ok {
			continue
		}
		fields := strings.Fields(meta)
		if fields[0] != "100644" && fields[0] != "100755" { // botdef.Version이 거부하는 링크 등
			return "", nil
		}
		data, err := r.git(ctx, "cat-file", "blob", fields[2])
		if err != nil {
			return "", err
		}
		file := filepath.Join(tmp, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			return "", err
		}
		if err := os.WriteFile(file, data, 0o600); err != nil {
			return "", err
		}
	}
	if _, err := os.Stat(filepath.Join(tmp, r.name, "bot.yaml")); errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return botdef.Version(filepath.Join(tmp, r.name))
}
