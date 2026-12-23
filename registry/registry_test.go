package registry

import (
	"slices"
	"strings"
	"testing"
)

func TestLoad(t *testing.T) {
	reg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{
		"read_issue":        "/repos/{repo}/issues/{number}",
		"read_pull_request": "/repos/{repo}/pulls/{number}",
	} {
		if got, want := reg.Tools[name], (Tool{ReadOnly: true, BotGuardPath: path}); got != want {
			t.Errorf("%s: got %+v, want %+v", name, got, want)
		}
	}
	if a := reg.Actions["create_issue"]; a.ID != "create_issue" || len(a.Version) != 16 || !slices.Contains(a.ProposerBots, "work-bot") {
		t.Errorf("create_issue: %+v", a)
	}
}

func TestParseTools(t *testing.T) {
	tools, err := parseTools([]byte("a: {read_only: true, ontology_query: lead-time}\nb: {bot_guard_path: /x}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !tools["a"].ReadOnly || tools["b"].ReadOnly {
		t.Errorf("read_only를 적지 않은 도구는 쓰기 도구여야 함: %+v", tools)
	}

	for _, c := range []struct{ name, data, want string }{
		{"제공처 없음", "a: {read_only: true}", "하나만"},
		{"제공처 둘", "a: {bot_guard_path: /x, ontology_query: q}", "하나만"},
		{"경로 형식", "a: {bot_guard_path: \"/x?y=1\"}", "bot_guard_path \"/x?y=1\""},
		{"질의 형식", "a: {ontology_query: ../q}", "ontology_query \"../q\""},
		{"이름 형식", "A-b: {bot_guard_path: /x}", "도구 이름"},
		{"모르는 필드", "a: {bot_guard_path: /x, readonly: true}", "readonly"},
		{"같은 이름 두 번", "a: {bot_guard_path: /x}\na: {bot_guard_path: /y}", "already"},
		{"문서 둘", "a: {bot_guard_path: /x}\n---\nb: {bot_guard_path: /y}", "document"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := parseTools([]byte(c.data)); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("got %v, want %q", err, c.want)
			}
		})
	}
}

func TestParseActionsRejects(t *testing.T) {
	for _, c := range []struct{ name, data, want string }{
		{"빈 파일", "", "EOF"},
		{"모르는 필드", `{"actions": [{"id": "a", "bots": ["b"]}]}`, "bots"},
		{"빈 id", `{"actions": [{"id": ""}]}`, "actions[0]: id가 비어 있음"},
		{"id 없음", `{"actions": [{"id": "a"}, {"version": "v"}]}`, "actions[1]: id가 비어 있음"},
		{"중복 id", `{"actions": [{"id": "a", "proposer_bots": []}, {"id": "a", "proposer_bots": ["b"]}]}`, `actions[1]: id "a"가 중복됨`},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := parseActions([]byte(c.data)); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("got %v, want %q", err, c.want)
			}
		})
	}
}
