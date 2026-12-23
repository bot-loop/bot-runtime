package botdef

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"
)

func bot(id, owner, tier, kind string, concurrency int) *Definition {
	return &Definition{ID: id, Owner: owner, Tier: tier, Kind: kind, Budget: Budget{MaxConcurrency: concurrency}}
}

func external(d *Definition, runsOn string) *Definition {
	d.External = &External{RunsOn: runsOn}
	return d
}

func TestQueue(t *testing.T) {
	cases := []struct {
		name string
		def  *Definition
		want string
	}{
		{"core 처리기", bot("deploy-verify", "platform-team", "core", "handler", 1), "core"},
		{"core 선언형", bot("doc-answer", "platform-team", "core", "declarative", 1), "core"},
		{"domain은 소유 팀마다", bot("doc-answer", "docs-team", "domain", "declarative", 1), "domain-docs-team"},
		{"agent는 등급과 팀에 관계없이", bot("code-research", "docs-team", "domain", "agent", 1), "agent"},
		{"core의 agent", bot("code-research", "platform-team", "core", "agent", 1), "agent"},
		{"외부 워커는 봇마다", external(bot("ui-qa", "platform-team", "core", "external", 1), "temporal"), "external-ui-qa"},
		{"GitHub Actions는 큐 없음", external(bot("ui-qa", "platform-team", "core", "external", 1), "github_actions"), ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got, err := c.def.Queue(); err != nil || got != c.want {
				t.Errorf("%q, %v. 기대값 %q", got, err, c.want)
			}
		})
	}
}

// 스키마의 등급과 종류가 늘면 큐 규칙도 함께 정해야 한다.
func TestQueue_CoversSchema(t *testing.T) {
	var schema struct {
		Properties struct {
			Tier, Kind struct{ Enum []string }
			External   struct {
				Properties struct {
					RunsOn struct{ Enum []string } `json:"runs_on"`
				}
			}
		}
	}
	if err := json.Unmarshal([]byte(schemaJSON), &schema); err != nil {
		t.Fatal(err)
	}
	p := schema.Properties
	if len(p.Tier.Enum) == 0 || len(p.Kind.Enum) == 0 || len(p.External.Properties.RunsOn.Enum) == 0 {
		t.Fatalf("스키마에서 enum을 읽지 못함: %+v", p)
	}
	for _, tier := range p.Tier.Enum {
		for _, kind := range p.Kind.Enum {
			for _, runsOn := range p.External.Properties.RunsOn.Enum {
				if _, err := external(bot("a-bot", "a-team", tier, kind, 1), runsOn).Queue(); err != nil {
					t.Error(err)
				}
			}
		}
	}
}

func TestQueue_RejectsUnknownRule(t *testing.T) {
	for name, def := range map[string]*Definition{
		"모르는 등급":             bot("a-bot", "a-team", "team", "handler", 1),
		"모르는 종류":             bot("a-bot", "a-team", "core", "script", 1),
		"모르는 외부 실행 출처":       external(bot("a-bot", "a-team", "core", "external", 1), "cron"),
		"실행 출처가 없는 external": bot("a-bot", "a-team", "core", "external", 1),
	} {
		t.Run(name, func(t *testing.T) {
			if queue, err := def.Queue(); err == nil {
				t.Errorf("큐 %q를 돌려줌", queue)
			}
			if sums, err := QueueConcurrency([]*Definition{def}); err == nil {
				t.Errorf("합 %v를 돌려줌", sums)
			}
			var got []string
			checkQueue(def, func(pointer, rule, _ string, _ ...any) { got = append(got, pointer+" "+rule) })
			if want := []string{"/kind queue"}; !slices.Equal(got, want) {
				t.Errorf("lint %q, 기대값 %q", got, want)
			}
		})
	}
}

func TestQueueConcurrency(t *testing.T) {
	enabled := bot("doc-answer", "docs-team", "domain", "declarative", 4)
	enabled.Enabled = true
	got, err := QueueConcurrency([]*Definition{
		enabled,
		bot("doc-digest", "docs-team", "domain", "handler", 3), // 꺼진 정의
		bot("work-bot", "platform-team", "domain", "handler", 5),
		bot("code-research", "docs-team", "domain", "agent", 2),
		external(bot("ui-qa", "platform-team", "core", "external", 9), "github_actions"),
	})
	want := map[string]int{"domain-docs-team": 7, "domain-platform-team": 5, "agent": 2}
	if err != nil || !maps.Equal(got, want) {
		t.Errorf("%v, %v. 기대값 %v", got, err, want)
	}
}
