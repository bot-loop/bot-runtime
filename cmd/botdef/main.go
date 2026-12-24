// botdef는 봇 정의를 검사하고 정의 버전을 출력한다.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	_ "time/tzdata" // 시간대 DB가 없는 이미지에서도 schedule의 timezone을 확인한다

	"github.com/bot-loop/bot-runtime/botdef"
	"github.com/bot-loop/bot-runtime/runrecord/locate"
)

const usage = `사용법:
  botdef lint <정의 디렉터리들의 상위 디렉터리>
  botdef version <정의 디렉터리>
  botdef locate <정의 디렉터리> <버전>   실행 기록의 bot.version이던 가장 새로운 커밋
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run의 종료 코드: 0 성공, 1 검사 실패나 읽기 실패, 2 잘못된 사용.
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 3 && args[0] == "locate" {
		commit, err := locate.Commit(context.Background(), args[1], args[2])
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
		_, _ = fmt.Fprintln(stdout, commit)
		return 0
	}
	if len(args) != 2 || (args[0] != "lint" && args[0] != "version") {
		_, _ = io.WriteString(stderr, usage)
		return 2
	}
	command, dir := args[0], args[1]
	if command == "version" {
		version, err := botdef.Version(dir)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
		_, _ = fmt.Fprintln(stdout, version)
		return 0
	}
	defs, invalid, err := botdef.Lint(dir)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	if len(invalid) > 0 {
		for _, e := range invalid {
			_, _ = fmt.Fprintln(stderr, e)
		}
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "정의 %d개 통과\n", len(defs))
	return 0
}
