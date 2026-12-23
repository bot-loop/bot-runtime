// botdiff는 봇 정의를 바꾼 PR의 버전과 상향 항목을 요약하고, 상향이면 소유 팀과 런타임 담당의 승인을 확인한다.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/bot-loop/bot-runtime/botdef"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run은 요약을 Markdown으로 stdout에, 통과하지 못한 이유를 stderr에 쓴다.
// 종료 코드: 0 통과, 1 통과하지 못했거나 읽기 실패, 2 잘못된 사용.
func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("botdiff", flag.ContinueOnError)
	flags.SetOutput(stderr)
	base := flags.String("base", "", "PR이 병합될 브랜치의 체크아웃")
	head := flags.String("head", "", "PR을 병합한 결과의 체크아웃")
	sha := flags.String("sha", "", "PR 마지막 커밋. 이 커밋에 대한 승인만 센다")
	reviews := flags.String("reviews", "", "gh api --paginate --slurp repos/{저장소}/pulls/{번호}/reviews 결과 파일")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *base == "" || *head == "" || *sha == "" || *reviews == "" || flags.NArg() > 0 {
		flags.Usage()
		return 2
	}
	summary, problems, err := check(*base, *head, *sha, *reviews)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	_, _ = io.WriteString(stdout, summary)
	if len(problems) == 0 {
		return 0
	}
	_, _ = fmt.Fprintf(stdout, "\n통과하지 못한 이유\n\n- %s\n", strings.Join(problems, "\n- "))
	_, _ = fmt.Fprintln(stderr, strings.Join(problems, "\n"))
	return 1
}

func check(base, head, sha, reviewsFile string) (summary string, problems []string, err error) {
	defs, invalid, err := botdef.Lint(filepath.Join(head, "bots"))
	if err != nil {
		return "", nil, err
	}
	if len(invalid) > 0 {
		for _, e := range invalid {
			problems = append(problems, strings.Split(e.Error(), "\n")...)
		}
		return "", problems, nil
	}
	problems, err = checkOwners(head, defs)
	if err != nil {
		return "", nil, err
	}

	changes, err := diff(base, head, defs)
	if err != nil {
		return "", nil, err
	}
	runtime, err := runtimeRaises(base, head)
	if err != nil {
		return "", nil, err
	}
	var raised []change
	for _, c := range changes {
		if len(c.raises) > 0 {
			raised = append(raised, c)
		}
	}
	if len(raised) > 0 || len(runtime) > 0 {
		// 승인할 사람은 base에서 읽는다. PR이 자기를 승인자로 넣을 수 없다.
		teams, err := readTeams(base)
		if err != nil {
			return "", nil, err
		}
		pages, err := readReviews(reviewsFile)
		if err != nil {
			return "", nil, err
		}
		approved := approvers(pages, sha)
		for _, c := range raised {
			if reason := teams.missingApproval(c.owner, approved); reason != "" {
				problems = append(problems, fmt.Sprintf("bots/%s: 상향 변경인데 %s", c.id, reason))
			}
		}
		if len(runtime) > 0 {
			// runtime.yaml의 소유 팀은 런타임 담당이라 그 팀의 두 사람이 승인해야 한다.
			if reason := teams.missingApproval(teams.Runtime, approved); reason != "" {
				problems = append(problems, "bots/runtime.yaml: 상향 변경인데 "+reason)
			}
		}
	}
	return render(changes, runtime), problems, nil
}

func readReviews(file string) ([][]review, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var pages [][]review
	if err := json.Unmarshal(data, &pages); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return pages, nil
}
