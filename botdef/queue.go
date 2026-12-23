package botdef

import "fmt"

// RuleQueue는 작업 큐를 정할 수 없는 정의를 거부하는 의미 검사 규칙이다. CodeLint 문제의 Keyword다.
const RuleQueue = "queue"

// Queue는 봇의 작업을 보낼 Temporal task queue 이름이다.
// GitHub Actions에서 도는 봇은 Temporal에서 작업을 받지 않아 빈 문자열이다.
func (d *Definition) Queue() (string, error) {
	switch d.Kind {
	case "agent":
		return "agent", nil
	case "external":
		switch {
		case d.External != nil && d.External.RunsOn == "temporal":
			return "external-" + d.ID, nil
		case d.External != nil && d.External.RunsOn == "github_actions":
			return "", nil
		}
	case "declarative", "handler":
		switch d.Tier {
		case "core":
			return "core", nil
		case "domain":
			return "domain-" + d.Owner, nil
		}
	}
	return "", fmt.Errorf("작업 큐를 정하는 규칙이 없음: kind %q, tier %q, external %+v", d.Kind, d.Tier, d.External)
}

// QueueConcurrency는 큐마다 그 큐를 쓰는 정의의 budget.max_concurrency 합이다.
// 꺼진 정의도 넣는다. 정의를 켤 때 워커를 다시 띄우지 않아도 된다.
func QueueConcurrency(defs []*Definition) (map[string]int, error) {
	sums := map[string]int{}
	for _, d := range defs {
		queue, err := d.Queue()
		if err != nil {
			return nil, fmt.Errorf("botdef: 정의 %s: %w", d.ID, err)
		}
		if queue != "" {
			sums[queue] += d.Budget.MaxConcurrency
		}
	}
	return sums, nil
}

func checkQueue(def *Definition, report func(pointer, rule, format string, args ...any)) {
	if _, err := def.Queue(); err != nil {
		report("/kind", RuleQueue, "%v", err)
	}
}
