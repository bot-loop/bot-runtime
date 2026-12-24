package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bot-loop/bot-runtime/botdef"
)

const (
	headSHA = "1111111111111111111111111111111111111111"
	oldSHA  = "2222222222222222222222222222222222222222"

	teamsYAML = `runtime: platform-team
members:
  platform-team: [run-a, run-b]
  docs-team: [doc-a, doc-b]
`
	owners = `/bots/ @run-a
/bots/doc-bot/ @doc-a @Doc-B
/bots/core-bot/ @run-a @run-b
`
	docBot = `id: doc-bot
owner: docs-team
tier: domain
enabled: true
kind: declarative
triggers:
  - source: slack
    app: chat
    events: [message.im]
prompt:
  file: prompt.md
models:
  - provider: in-house
    name: small
tools: []
actions: []
output:
  publish: origin
  max_chars: 4000
  link_hosts: []
data_scope: internal
budget:
  max_concurrency: 2
  max_runs_per_day: 100
  max_tokens_per_run: 1000
  timeout: 5m
  max_cost_per_day: 10
`
	coreBot = `id: core-bot
owner: docs-team
tier: core
enabled: true
kind: handler
entry: core-bot
triggers:
  - source: schedule
    name: daily
    cron: "0 0 * * *"
    timezone: UTC
    missed_run: skip
models: []
tools: []
actions: []
output:
  publish: none
data_scope: internal
budget:
  max_concurrency: 1
  max_runs_per_day: 10
  max_tokens_per_run: 0
  timeout: 5m
  max_cost_per_day: 0
`
)

// tree는 저장소 체크아웃 흉내다. 경로 → 내용.
type tree map[string]string

func repo() tree {
	return tree{
		".github/CODEOWNERS":       owners,
		"tools/botdiff/teams.yaml": teamsYAML,
		"bots/runtime.yaml":        "max_total_concurrency: 64\ninternal_providers: [in-house]\n",
		"bots/doc-bot/bot.yaml":    docBot,
		"bots/doc-bot/prompt.md":   "질문에 답한다\n",
		"bots/core-bot/bot.yaml":   coreBot,
	}
}

// edit은 파일 하나에서 old를 new로 바꾼다. old가 없으면 테스트 자체가 잘못된 것이다.
func (r tree) edit(t *testing.T, file, old, new string) {
	t.Helper()
	if !strings.Contains(r[file], old) {
		t.Fatalf("%s에 %q가 없음", file, old)
	}
	r[file] = strings.Replace(r[file], old, new, 1)
}

func (r tree) write(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for name, content := range r {
		file := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func rev(login, state, sha string) review {
	r := review{State: state, CommitID: sha}
	r.User = &struct {
		Login string `json:"login"`
	}{login}
	return r
}

func approve(logins ...string) []review {
	var rs []review
	for _, l := range logins {
		rs = append(rs, rev(l, "APPROVED", headSHA))
	}
	return rs
}

func runDiff(t *testing.T, base, head tree, reviews ...[]review) (code int, stdout, stderr string) {
	t.Helper()
	if reviews == nil {
		reviews = [][]review{{}}
	}
	data, err := json.Marshal(reviews)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "reviews.json")
	if err := os.WriteFile(file, data, 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errOut strings.Builder
	code = run([]string{"-base", base.write(t), "-head", head.write(t), "-sha", headSHA, "-reviews", file}, &out, &errOut)
	return code, out.String(), errOut.String()
}

const (
	docFile  = "bots/doc-bot/bot.yaml"
	coreFile = "bots/core-bot/bot.yaml"
)

func TestRaises(t *testing.T) {
	newBot := strings.NewReplacer("doc-bot", "new-bot").Replace(docBot)
	cases := []struct {
		name   string
		change func(t *testing.T, base, head tree)
		want   []string // 요약에 나올 상향 항목. 비어 있으면 상향이 아님
	}{
		{"바뀐 정의 없음", func(*testing.T, tree, tree) {}, nil},
		{"프롬프트 변경", func(_ *testing.T, _, h tree) { h["bots/doc-bot/prompt.md"] = "짧게 답한다\n" }, nil},
		{"data_scope internal → customer", func(t *testing.T, _, h tree) {
			h.edit(t, docFile, "data_scope: internal", "data_scope: customer")
		}, []string{"data_scope: internal → customer"}},
		{"data_scope customer → internal", func(t *testing.T, b, _ tree) {
			b.edit(t, docFile, "data_scope: internal", "data_scope: customer")
		}, []string{"data_scope: customer → internal"}},
		{"max_concurrency", func(t *testing.T, _, h tree) { h.edit(t, docFile, "max_concurrency: 2", "max_concurrency: 3") }, []string{"budget.max_concurrency: 2 → 3"}},
		{"max_runs_per_day", func(t *testing.T, _, h tree) { h.edit(t, docFile, "max_runs_per_day: 100", "max_runs_per_day: 101") }, []string{"budget.max_runs_per_day: 100 → 101"}},
		{"max_tokens_per_run", func(t *testing.T, _, h tree) {
			h.edit(t, docFile, "max_tokens_per_run: 1000", "max_tokens_per_run: 1001")
		}, []string{"budget.max_tokens_per_run: 1000 → 1001"}},
		{"timeout", func(t *testing.T, _, h tree) { h.edit(t, docFile, "timeout: 5m", "timeout: 301s") }, []string{"budget.timeout: 5m0s → 5m1s"}},
		{"max_cost_per_day", func(t *testing.T, _, h tree) {
			h.edit(t, docFile, "max_cost_per_day: 10", "max_cost_per_day: 10.5")
		}, []string{"budget.max_cost_per_day: 10 → 10.5"}},
		{"max_steps_per_run 추가", func(t *testing.T, _, h tree) {
			h.edit(t, docFile, "max_cost_per_day: 10", "max_cost_per_day: 10\n  max_steps_per_run: 5")
		}, []string{"budget.max_steps_per_run: 0 → 5"}},
		{"max_steps_per_run 삭제", func(t *testing.T, b, _ tree) {
			b.edit(t, docFile, "max_cost_per_day: 10", "max_cost_per_day: 10\n  max_steps_per_run: 5")
		}, []string{"budget.max_steps_per_run: 5 → 0"}},
		{"max_cost_per_run", func(t *testing.T, b, h tree) {
			b.edit(t, docFile, "max_cost_per_day: 10", "max_cost_per_day: 10\n  max_cost_per_run: 1")
			h.edit(t, docFile, "max_cost_per_day: 10", "max_cost_per_day: 10\n  max_cost_per_run: 1.5")
		}, []string{"budget.max_cost_per_run: 1 → 1.5"}},
		{"max_cost_per_run 삭제", func(t *testing.T, b, _ tree) {
			b.edit(t, docFile, "max_cost_per_day: 10", "max_cost_per_day: 10\n  max_cost_per_run: 1")
		}, []string{"budget.max_cost_per_run: 1 → 0"}},
		{"실행당 상한 하향", func(t *testing.T, b, h tree) {
			b.edit(t, docFile, "max_cost_per_day: 10", "max_cost_per_day: 10\n  max_steps_per_run: 5\n  max_cost_per_run: 1")
			h.edit(t, docFile, "max_cost_per_day: 10", "max_cost_per_day: 10\n  max_steps_per_run: 4\n  max_cost_per_run: 0.5")
		}, nil},
		{"예산 전부 하향", func(_ *testing.T, b, h tree) { b[docFile], h[docFile] = docBot, lowered(docBot) }, nil},
		{"core 정의의 예산 하향", func(t *testing.T, _, h tree) {
			h.edit(t, coreFile, "max_runs_per_day: 10", "max_runs_per_day: 9")
		}, []string{"tier: core"}},
		{"core에서 domain으로", func(t *testing.T, _, h tree) {
			h.edit(t, coreFile, "tier: core", "tier: domain")
			h.edit(t, ".github/CODEOWNERS", "/bots/core-bot/ @run-a @run-b", "/bots/core-bot/ @doc-a")
		}, []string{"tier: core"}},
		{"domain에서 core로", func(t *testing.T, _, h tree) {
			h.edit(t, docFile, "tier: domain", "tier: core")
			h.edit(t, ".github/CODEOWNERS", "/bots/doc-bot/ @doc-a @Doc-B", "/bots/doc-bot/ @run-a")
		}, []string{"tier: core"}},
		{"core 정의 삭제", func(_ *testing.T, _, h tree) { delete(h, coreFile) }, []string{"tier: core"}},
		{"domain 정의 삭제", func(_ *testing.T, _, h tree) {
			delete(h, docFile)
			delete(h, "bots/doc-bot/prompt.md")
		}, nil},
		{"새 정의", func(_ *testing.T, _, h tree) {
			h["bots/new-bot/bot.yaml"], h["bots/new-bot/prompt.md"] = newBot, "x\n"
			h[".github/CODEOWNERS"] += "/bots/new-bot/ @doc-a\n"
		}, []string{"data_scope: 없음 → internal", "budget.max_runs_per_day: 0 → 100"}},
		{"이전 정의가 지금 스키마를 어김", func(t *testing.T, b, _ tree) { b.edit(t, docFile, "enabled: true", "enabled: maybe") },
			[]string{"이전 정의를 읽을 수 없음"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			base, head := repo(), repo()
			c.change(t, base, head)

			code, summary, stderr := runDiff(t, base, head)
			for _, want := range c.want {
				if !strings.Contains(summary, want) {
					t.Errorf("요약에 %q가 없음:\n%s", want, summary)
				}
			}
			if len(c.want) == 0 {
				if code != 0 || stderr != "" {
					t.Errorf("상향이 아닌데 code %d, stderr %q", code, stderr)
				}
				return
			}
			if code != 1 || !strings.Contains(stderr, "런타임 담당(platform-team) 승인이 없음") {
				t.Errorf("승인 없는 상향: code %d, stderr %q", code, stderr)
			}
			if code, _, stderr := runDiff(t, base, head, approve("doc-a", "run-a")); code != 0 {
				t.Errorf("두 팀이 승인한 상향: code %d, stderr %q", code, stderr)
			}
		})
	}
}

func TestRuntimeRaises(t *testing.T) {
	const file = "bots/runtime.yaml"
	cases := []struct {
		name          string
		before, after string
		want          []string // 요약에 나올 상향 항목. 비어 있으면 상향이 아님
	}{
		{"max_total_concurrency 증가", "max_total_concurrency: 64\ninternal_providers: [in-house]\n", "max_total_concurrency: 65\ninternal_providers: [in-house]\n",
			[]string{"max_total_concurrency: 64 → 65"}},
		{"internal_providers 추가", "max_total_concurrency: 64\ninternal_providers: []\n", "max_total_concurrency: 64\ninternal_providers: [in-house]\n",
			[]string{"internal_providers 추가: in-house"}},
		{"internal_providers 교체", "max_total_concurrency: 64\ninternal_providers: [in-house]\n", "max_total_concurrency: 64\ninternal_providers: [other]\n",
			[]string{"internal_providers 추가: other"}},
		{"한쪽을 낮추고 다른 쪽을 추가", "max_total_concurrency: 64\ninternal_providers: [a]\n", "max_total_concurrency: 10\ninternal_providers: [a, b]\n",
			[]string{"internal_providers 추가: b"}},
		{"이전 설정이 지금 형식을 어김", "max_total_concurrency: 64\nold_field: 1\n", "max_total_concurrency: 64\n",
			[]string{"이전 설정을 읽을 수 없음", "max_total_concurrency: 0 → 64"}},
		{"하향과 삭제", "max_total_concurrency: 64\ninternal_providers: [a, b]\n", "max_total_concurrency: 63\ninternal_providers: [b]\n", nil},
		{"순서와 주석 변경", "max_total_concurrency: 64\ninternal_providers: [a, b]\n", "# 주석\nmax_total_concurrency: 64\ninternal_providers: [b, a]\n", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			base, head := repo(), repo()
			base[file], head[file] = c.before, c.after

			code, summary, stderr := runDiff(t, base, head)
			if len(c.want) == 0 {
				if code != 0 || stderr != "" || strings.Contains(summary, file) {
					t.Errorf("상향이 아닌데 code %d, stderr %q, 요약 %q", code, stderr, summary)
				}
				return
			}
			if list := "bots/runtime.yaml 상향 항목\n\n- " + strings.Join(c.want, "\n- ") + "\n\n"; !strings.Contains(summary, list) {
				t.Errorf("요약에 %q가 없음:\n%s", list, summary)
			}
			if code != 1 || !strings.Contains(stderr, "bots/runtime.yaml: 상향 변경인데") {
				t.Errorf("승인 없는 상향: code %d, stderr %q", code, stderr)
			}
			// 정의의 소유 팀은 공용 설정을 승인하지 못한다.
			if code, _, stderr := runDiff(t, base, head, approve("doc-a", "run-a")); code != 1 || !strings.Contains(stderr, "서로 다른 두 사람") {
				t.Errorf("런타임 담당 한 명 승인: code %d, stderr %q", code, stderr)
			}
			if code, _, stderr := runDiff(t, base, head, approve("run-a", "run-b")); code != 0 {
				t.Errorf("런타임 담당 두 명 승인: code %d, stderr %q", code, stderr)
			}
		})
	}
}

// 정의와 공용 설정을 함께 올리면 승인을 각각 확인한다.
func TestRuntimeRaiseWithDefinition(t *testing.T) {
	head := repo()
	head.edit(t, docFile, "max_concurrency: 2", "max_concurrency: 3")
	head.edit(t, "bots/runtime.yaml", "max_total_concurrency: 64", "max_total_concurrency: 65")
	for _, c := range []struct {
		approved []string
		want     string // stderr. 비어 있으면 통과
	}{
		{[]string{"doc-a", "run-a"}, "bots/runtime.yaml: 상향 변경인데 소유 팀(platform-team)과 런타임 담당(platform-team)의 승인이 서로 다른 두 사람이어야 함\n"},
		{[]string{"run-a", "run-b"}, "bots/doc-bot: 상향 변경인데 마지막 커밋에 대한 소유 팀(docs-team) 승인이 없음\n"},
		{[]string{"doc-a", "run-a", "run-b"}, ""},
	} {
		code, _, stderr := runDiff(t, repo(), head, approve(c.approved...))
		if stderr != c.want || (code == 0) != (c.want == "") {
			t.Errorf("%q 승인: code %d, stderr %q", c.approved, code, stderr)
		}
	}
}

// 정의에 적을 수 있는 액션은 등록부가 정하므로 비교 함수만 따로 확인한다.
func TestRaisesActions(t *testing.T) {
	for _, c := range []struct {
		name          string
		before, after []string
		want          []string
	}{
		{"추가", []string{"a"}, []string{"a", "b"}, []string{"actions 추가: b"}},
		{"교체", []string{"a"}, []string{"b"}, []string{"actions 추가: b"}},
		{"순서 변경", []string{"a", "b"}, []string{"b", "a"}, nil},
		{"삭제", []string{"a", "b"}, []string{"a"}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := raises(&botdef.Definition{Actions: c.before}, &botdef.Definition{Actions: c.after})
			if !slices.Equal(got, c.want) {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
	got := raises(nil, &botdef.Definition{Actions: []string{"a"}, DataScope: "internal"})
	if want := []string{"actions 추가: a", "data_scope: 없음 → internal"}; !slices.Equal(got, want) {
		t.Errorf("새 정의: got %q, want %q", got, want)
	}
}

func lowered(def string) string {
	return strings.NewReplacer("max_concurrency: 2", "max_concurrency: 1", "max_runs_per_day: 100", "max_runs_per_day: 99",
		"max_tokens_per_run: 1000", "max_tokens_per_run: 999", "timeout: 5m", "timeout: 4m", "max_cost_per_day: 10", "max_cost_per_day: 9").Replace(def)
}

func TestApproval(t *testing.T) {
	const (
		noRuntime = "런타임 담당(platform-team) 승인이 없음"
		noOwner   = "소유 팀(docs-team) 승인이 없음"
	)
	cases := []struct {
		name    string
		reviews [][]review
		want    string // stderr에 나올 이유. 비어 있으면 통과
	}{
		{"두 팀 승인", [][]review{approve("doc-a", "run-a")}, ""},
		{"로그인 대소문자가 다름", [][]review{approve("Doc-A", "RUN-A")}, ""},
		{"둘째 쪽에 있는 승인", [][]review{approve("doc-a"), approve("run-a")}, ""},
		{"승인 뒤 의견만 남김", [][]review{append(approve("doc-a", "run-a"), rev("run-a", "COMMENTED", headSHA))}, ""},
		{"소유 팀만 승인", [][]review{approve("doc-a", "doc-b")}, noRuntime},
		{"런타임 담당만 승인", [][]review{approve("run-a", "run-b")}, noOwner},
		{"팀 밖의 승인", [][]review{approve("doc-a", "someone")}, noRuntime},
		{"앞선 커밋에 대한 승인", [][]review{append(approve("doc-a"), rev("run-a", "APPROVED", oldSHA))}, noRuntime},
		{"승인 뒤 변경 요청", [][]review{append(approve("doc-a", "run-a"), rev("run-a", "CHANGES_REQUESTED", headSHA))}, noRuntime},
		{"취소된 승인", [][]review{append(approve("doc-a"), rev("run-a", "DISMISSED", headSHA))}, noRuntime},
		{"승인 뒤 낸 변경 요청이 취소됨", [][]review{append(approve("doc-a", "run-a"), rev("run-a", "DISMISSED", headSHA))}, noRuntime},
		{"의견만 남김", [][]review{append(approve("doc-a"), rev("run-a", "COMMENTED", headSHA))}, noRuntime},
		{"삭제된 계정", [][]review{append(approve("doc-a"), review{State: "APPROVED", CommitID: headSHA})}, noRuntime},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			head := repo()
			head.edit(t, docFile, "max_concurrency: 2", "max_concurrency: 3")
			code, summary, stderr := runDiff(t, repo(), head, c.reviews...)
			if c.want == "" {
				if code != 0 || stderr != "" {
					t.Errorf("code %d, stderr %q", code, stderr)
				}
				return
			}
			if code != 1 || !strings.Contains(stderr, c.want) || !strings.Contains(summary, c.want) {
				t.Errorf("code %d, stderr %q, 요약 %q", code, stderr, summary)
			}
		})
	}
}

func TestApprovalNeedsTwoPeople(t *testing.T) {
	base := repo()
	base.edit(t, coreFile, "owner: docs-team", "owner: platform-team")
	head := repo()
	head[coreFile] = strings.Replace(base[coreFile], "timeout: 5m", "timeout: 6m", 1)
	if code, _, stderr := runDiff(t, base, head, approve("run-a")); code != 1 || !strings.Contains(stderr, "서로 다른 두 사람") {
		t.Errorf("한 사람 승인: code %d, stderr %q", code, stderr)
	}
	if code, _, stderr := runDiff(t, base, head, approve("run-a", "run-b")); code != 0 {
		t.Errorf("두 사람 승인: code %d, stderr %q", code, stderr)
	}
}

// 승인자와 소유 팀은 PR이 바꾼 값이 아니라 base의 값으로 확인한다.
func TestApprovalUsesBase(t *testing.T) {
	head := repo()
	head.edit(t, docFile, "max_concurrency: 2", "max_concurrency: 3")
	head.edit(t, "tools/botdiff/teams.yaml", "[run-a, run-b]", "[run-a, run-b, intruder]")
	if code, _, _ := runDiff(t, repo(), head, approve("doc-a", "intruder")); code != 1 {
		t.Errorf("PR이 넣은 승인자: code %d", code)
	}

	head = repo()
	head.edit(t, docFile, "max_concurrency: 2", "max_concurrency: 3")
	head.edit(t, docFile, "owner: docs-team", "owner: platform-team")
	head.edit(t, ".github/CODEOWNERS", "/bots/doc-bot/ @doc-a @Doc-B", "/bots/doc-bot/ @run-a")
	if code, _, stderr := runDiff(t, repo(), head, approve("run-a", "run-b")); code != 1 || !strings.Contains(stderr, "소유 팀(docs-team)") {
		t.Errorf("소유 팀을 바꾼 PR: code %d, stderr %q", code, stderr)
	}
}

func TestOwners(t *testing.T) {
	const line = "/bots/doc-bot/ @doc-a @Doc-B\n"
	cases := []struct {
		name   string
		change func(t *testing.T, head tree)
		want   string
	}{
		{"CODEOWNERS 파일 없음", func(_ *testing.T, h tree) { delete(h, ".github/CODEOWNERS") }, "파일이 없음"},
		{"빈 CODEOWNERS", func(_ *testing.T, h tree) { h[".github/CODEOWNERS"] = "" }, "/bots/doc-bot/ 줄이 없거나"},
		{"정의 줄 없음", func(t *testing.T, h tree) { h.edit(t, ".github/CODEOWNERS", line, "") }, "/bots/doc-bot/ 줄이 없거나"},
		{"주석 처리된 줄", func(t *testing.T, h tree) { h.edit(t, ".github/CODEOWNERS", line, "#"+line) }, "/bots/doc-bot/ 줄이 없거나"},
		{"소유자 없는 줄", func(t *testing.T, h tree) { h.edit(t, ".github/CODEOWNERS", line, "/bots/doc-bot/\n") }, "소유자가 없음"},
		{"뒤의 상위 경로 줄이 덮어씀", func(_ *testing.T, h tree) { h[".github/CODEOWNERS"] += "/bots/ @doc-a\n" }, `"/bots/" 줄이 덮어씀`},
		{"뒤의 하위 경로 줄이 덮어씀", func(_ *testing.T, h tree) { h[".github/CODEOWNERS"] += "/bots/doc-bot/prompt.md @run-a\n" }, `"/bots/doc-bot/prompt.md" 줄이 덮어씀`},
		{"와일드카드 패턴", func(_ *testing.T, h tree) { h[".github/CODEOWNERS"] += "*.yaml @run-a\n" }, `패턴 "*.yaml"는 쓸 수 없음`},
		{"다른 팀 소유자", func(t *testing.T, h tree) {
			h.edit(t, ".github/CODEOWNERS", line, "/bots/doc-bot/ @doc-a @run-a\n")
		}, "소유자 @run-a가 docs-team 구성원이 아님"},
		{"@ 없는 소유자", func(t *testing.T, h tree) { h.edit(t, ".github/CODEOWNERS", line, "/bots/doc-bot/ doc-a\n") }, "소유자 doc-a가"},
		{"core 정의의 소유자가 런타임 담당이 아님", func(t *testing.T, h tree) {
			h.edit(t, ".github/CODEOWNERS", "/bots/core-bot/ @run-a @run-b", "/bots/core-bot/ @doc-a")
		}, "소유자 @doc-a가 platform-team 구성원이 아님"},
		{"owner가 팀 목록에 없음", func(t *testing.T, h tree) { h.edit(t, "tools/botdiff/teams.yaml", "docs-team:", "other-team:") }, `owner "docs-team"의 구성원이`},
		{"런타임 담당 팀이 비어 있음", func(t *testing.T, h tree) {
			h.edit(t, "tools/botdiff/teams.yaml", "[run-a, run-b]", "[]")
		}, `런타임 담당 팀 "platform-team"의 구성원이 없음`},
		{"팀 파일의 모르는 필드", func(_ *testing.T, h tree) { h["tools/botdiff/teams.yaml"] += "extra: 1\n" }, "extra"},
		{"검사에 걸리는 정의", func(t *testing.T, h tree) { h.edit(t, docFile, "tier: domain\n", "") }, "/tier"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			head := repo()
			c.change(t, head)
			// 승인이 있어도 소유자 검사는 통과하지 않아야 한다.
			code, _, stderr := runDiff(t, repo(), head, approve("doc-a", "run-a"))
			if code != 1 || !strings.Contains(stderr, c.want) {
				t.Errorf("code %d, stderr %q", code, stderr)
			}
		})
	}
}

func TestSummary(t *testing.T) {
	head := repo()
	head["bots/doc-bot/prompt.md"] = "짧게 답한다\n"
	delete(head, coreFile)
	_, summary, _ := runDiff(t, repo(), head)
	lines := strings.Split(summary, "\n")
	row := func(id string) []string {
		for _, l := range lines {
			if strings.HasPrefix(l, "| "+id+" |") {
				return strings.Split(l, " | ")
			}
		}
		t.Fatalf("%s 줄이 없음:\n%s", id, summary)
		return nil
	}
	doc := row("doc-bot")
	if len(doc[1]) != 16 || len(doc[2]) != 16 || doc[1] == doc[2] || doc[3] != "없음 |" {
		t.Errorf("doc-bot 줄 %q", doc)
	}
	if core := row("core-bot"); core[2] != "삭제" || core[3] != "tier: core |" {
		t.Errorf("core-bot 줄 %q", core)
	}

	if _, summary, _ := runDiff(t, repo(), repo()); !strings.Contains(summary, "바뀐 정의 없음") {
		t.Errorf("요약 %q", summary)
	}
}

// 리뷰를 읽지 못하면 승인이 없는 것과 구분해 실패한다.
func TestReviewsUnreadable(t *testing.T) {
	head := repo()
	head.edit(t, docFile, "max_concurrency: 2", "max_concurrency: 3")
	file := filepath.Join(t.TempDir(), "reviews.json")
	if err := os.WriteFile(file, []byte(`{"message":"Not Found"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{file, file + ".none"} {
		var out, errOut strings.Builder
		code := run([]string{"-base", repo().write(t), "-head", head.write(t), "-sha", headSHA, "-reviews", f}, &out, &errOut)
		if code != 1 || !strings.Contains(errOut.String(), "reviews.json") {
			t.Errorf("%s: code %d, stderr %q", f, code, errOut.String())
		}
	}
}

func TestUsage(t *testing.T) {
	root := repo().write(t)
	for _, args := range [][]string{
		nil,
		{"-base", root, "-head", root, "-sha", headSHA},
		{"-base", root, "-head", root, "-sha", "", "-reviews", "x"},
		{"-unknown"},
	} {
		var out, errOut strings.Builder
		if code := run(args, &out, &errOut); code != 2 || errOut.Len() == 0 {
			t.Errorf("%q: code %d, stderr %q", args, code, errOut.String())
		}
	}
}
