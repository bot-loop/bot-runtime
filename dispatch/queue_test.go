package dispatch

import (
	"path/filepath"
	"strings"
	"testing"

	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/bot-loop/bot-runtime/botdef"
)

func TestIndexQueue(t *testing.T) {
	dir, settings := examples(t)
	edit(t, filepath.Join(dir, "deploy-verify/bot.yaml"), "enabled: true", "enabled: false")
	x := openDefinitions(t, dir, settings).Index()
	for id, want := range map[string]string{"doc-answer": "domain-docs-team", "code-research": "agent"} {
		if got, err := x.Queue(id); err != nil || got != want {
			t.Errorf("%s: %q, %v. 기대값 %q", id, got, err, want)
		}
	}
	for _, id := range []string{"deploy-verify", "none", ""} { // 꺼진 정의, 없는 정의
		if got, err := x.Queue(id); err == nil {
			t.Errorf("%q의 큐로 %q를 돌려줌", id, got)
		}
	}
}

// GitHub Actions에서 도는 봇에는 Temporal 작업을 보낼 곳이 없다.
func TestIndexQueue_GitHubActions(t *testing.T) {
	x, err := newIndex([]*botdef.Definition{{
		ID: "ui-qa", Enabled: true, Kind: "external", External: &botdef.External{RunsOn: "github_actions"},
	}}, nil, Settings{})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := x.Queue("ui-qa"); err == nil {
		t.Errorf("큐 %q를 돌려줌", got)
	}
}

func TestNewIndex_RejectsDefinitionWithoutQueue(t *testing.T) {
	x, err := newIndex([]*botdef.Definition{{ID: "a-bot", Enabled: true, Kind: "script"}}, nil, Settings{})
	if x != nil || err == nil || !strings.Contains(err.Error(), "정의 a-bot") {
		t.Errorf("오류 %v", err)
	}
}

func queueDefinitions() []*botdef.Definition {
	def := func(id, tier string) *botdef.Definition {
		return &botdef.Definition{ID: id, Owner: "docs-team", Tier: tier, Kind: "handler", Budget: botdef.Budget{MaxConcurrency: 1}}
	}
	return []*botdef.Definition{def("deploy-verify", "core"), def("ops-board", "core"), def("doc-answer", "domain")}
}

func TestWorkerOptions_Queue(t *testing.T) {
	o, err := WorkerOptions(queueDefinitions(), "core", "3f2a9c1")
	if err != nil {
		t.Fatal(err)
	}
	if o.MaxConcurrentActivityExecutionSize != 2 {
		t.Errorf("동시 활동 상한 %d, 기대값 2", o.MaxConcurrentActivityExecutionSize)
	}
	want := worker.DeploymentOptions{
		UseVersioning:             true,
		Version:                   worker.WorkerDeploymentVersion{DeploymentName: "core", BuildID: "3f2a9c1"},
		DefaultVersioningBehavior: workflow.VersioningBehaviorPinned,
	}
	if o.DeploymentOptions != want {
		t.Errorf("%+v, 기대값 %+v", o.DeploymentOptions, want)
	}
}

func TestWorkerOptions_RejectsUnknownQueue(t *testing.T) {
	unknown := append(queueDefinitions(), &botdef.Definition{ID: "a-bot", Kind: "script"})
	for name, c := range map[string]struct {
		defs           []*botdef.Definition
		queue, buildID string
		want           string
	}{
		"정의에 없는 팀":    {queueDefinitions(), "domain-other-team", "3f2a9c1", "정의에서 나온 큐: core, domain-docs-team"},
		"대소문자가 다름":    {queueDefinitions(), "Core", "3f2a9c1", `모르는 작업 큐 "Core"`},
		"빈 이름":        {queueDefinitions(), "", "3f2a9c1", `모르는 작업 큐 ""`},
		"빈 빌드 id":     {queueDefinitions(), "core", "", "빌드 id가 비어 있음"},
		"큐 규칙이 없는 정의": {unknown, "core", "3f2a9c1", "정의 a-bot"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := WorkerOptions(c.defs, c.queue, c.buildID)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("오류 %v, 기대값 %q", err, c.want)
			}
		})
	}
}
