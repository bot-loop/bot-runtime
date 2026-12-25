// Package dispatch는 inbox의 이벤트를 봇 정의의 triggers에 맞춰 봇별 작업으로 바꾼다.
package dispatch

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bot-loop/bot-runtime/botdef"
	"github.com/bot-loop/bot-runtime/event"
)

// Settings는 정의에 적지 않는 배포 환경의 값이다.
type Settings struct {
	SlackApps map[string]string   `json:"slack_apps"` // 용도 이름(chat, approval, notify) → Slack 앱 id
	Values    map[string][]string `json:"values"`     // 정의의 config.<이름> → 값
}

// key는 색인의 키다. app은 Slack 앱 id이고 다른 출처는 비운다.
type key struct{ source, app, typ string }

// target은 트리거 하나가 이벤트를 넘길 봇이다.
type target struct {
	def     *botdef.Definition
	version string
	app     string          // Slack 앱의 용도 이름
	places  map[string]bool // 받을 방, 저장소, 프로젝트. nil은 filter를 쓸 수 없는 개인 메시지 트리거뿐이다
}

// Schedule은 켜진 정의의 예약 트리거 하나다. PostTo의 방은 설정 값으로 바꾼 뒤다.
type Schedule struct {
	Bot     *botdef.Definition
	Version string // botdef.Version
	Trigger botdef.Trigger
}

// Index는 켜진 정의의 이벤트 트리거를 출처와 타입으로 찾는 색인이다. 만든 뒤 바뀌지 않는다.
type Index struct {
	targets   map[key][]target
	schedules []Schedule
	queues    map[string]string             // 봇 id → task queue 이름
	bots      map[string]*botdef.Definition // 봇 id → 켜진 정의
}

// Schedules는 켜진 정의의 예약 트리거다.
func (x *Index) Schedules() []Schedule { return x.schedules }

// Bot은 켜진 정의다. config.<이름>은 설정 값으로 바꾼 뒤다. 없거나 꺼졌으면 nil이다.
func (x *Index) Bot(id string) *botdef.Definition { return x.bots[id] }

func newIndex(defs []*botdef.Definition, versions map[string]string, s Settings) (*Index, error) {
	x := &Index{targets: map[key][]target{}, queues: map[string]string{}, bots: map[string]*botdef.Definition{}}
	var errs []error
	for _, def := range defs {
		if !def.Enabled {
			continue
		}
		if err := x.add(def, versions[def.ID], s); err != nil {
			errs = append(errs, fmt.Errorf("dispatch: 정의 %s: %w", def.ID, err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return x, nil
}

func (x *Index) add(def *botdef.Definition, version string, s Settings) error {
	if err := s.resolve(def); err != nil {
		return err
	}
	queue, err := def.Queue()
	if err != nil {
		return err
	}
	x.queues[def.ID] = queue
	x.bots[def.ID] = def
	for _, t := range def.Triggers {
		to := target{def: def, version: version, app: t.App}
		var appID string
		switch t.Source {
		case event.SourceSlack:
			if appID = s.SlackApps[t.App]; appID == "" {
				return fmt.Errorf("설정의 slack_apps에 %s가 없음", t.App)
			}
		case event.SourceGitHub, event.SourceJira:
		case "schedule":
			x.schedules = append(x.schedules, Schedule{Bot: def, Version: version, Trigger: t})
			continue
		default: // button은 inbox의 이벤트로 시작하지 않는다
			continue
		}
		if f := t.Filter; f != nil {
			to.places = map[string]bool{}
			for _, place := range slices.Concat(f.Channels, f.Repositories, f.Projects) {
				to.places[placeKey(t.Source, place)] = true
			}
		}
		for _, typ := range t.Events {
			k := key{t.Source, appID, typ}
			x.targets[k] = append(x.targets[k], to)
		}
	}
	return nil
}

// placeKey는 비교할 이름이다. GitHub만 저장소 이름의 대소문자를 구분하지 않는다.
func placeKey(source, place string) string {
	if source == event.SourceGitHub {
		return strings.ToLower(place)
	}
	return place
}

// find는 출처와 타입이 맞는 트리거를 찾는다. 이벤트 이름만 적은 GitHub 트리거는 모든 동작을 받는다.
func (x *Index) find(e event.Event) []target {
	found := x.targets[key{e.Source, e.App, e.Type}]
	if name, _, ok := strings.Cut(e.Type, "."); ok && e.Source == event.SourceGitHub {
		return slices.Concat(found, x.targets[key{e.Source, e.App, name}])
	}
	return found
}

// resolve는 정의의 config.<이름>을 모두 설정 값으로 바꾼다.
func (s Settings) resolve(def *botdef.Definition) error {
	lists := []*[]string{&def.Output.LinkHosts}
	for _, t := range def.Triggers {
		if t.Filter != nil {
			lists = append(lists, &t.Filter.Channels, &t.Filter.Repositories, &t.Filter.Projects)
		}
		if t.PostTo == nil {
			continue
		}
		channel, err := s.expand([]string{t.PostTo.Channel})
		if err != nil {
			return err
		}
		if len(channel) != 1 {
			return fmt.Errorf("post_to의 %s는 값이 하나여야 함. 지금 %d개", t.PostTo.Channel, len(channel))
		}
		t.PostTo.Channel = channel[0]
	}
	for _, list := range lists {
		values, err := s.expand(*list)
		if err != nil {
			return err
		}
		*list = values
	}
	return nil
}

func (s Settings) expand(items []string) ([]string, error) {
	var out []string
	for _, item := range items {
		name, ok := strings.CutPrefix(item, "config.")
		if !ok || strings.Contains(name, ".") { // config.example.com은 호스트 이름이다
			out = append(out, item)
			continue
		}
		values, ok := s.Values[name]
		if !ok {
			return nil, fmt.Errorf("설정의 values에 %s가 없음", name)
		}
		out = append(out, values...)
	}
	return out, nil
}

// Definitions는 정의와 설정 파일에서 만든 지금의 색인이다. 여러 고루틴에서 함께 쓰지 않는다.
type Definitions struct {
	dir, settings string
	files         snapshot
	index         *Index
}

// snapshot은 색인을 만든 파일의 내용이다.
type snapshot struct {
	versions          map[string]string // 봇 id → botdef.Version
	runtime, settings string
}

func (s snapshot) equal(o snapshot) bool {
	return s.runtime == o.runtime && s.settings == o.settings && maps.Equal(s.versions, o.versions)
}

// OpenDefinitions는 dir/<id>/bot.yaml과 JSON 설정 파일을 읽는다.
func OpenDefinitions(dir, settingsFile string) (*Definitions, error) {
	d := &Definitions{dir: dir, settings: settingsFile}
	if _, err := d.Reload(); err != nil {
		return nil, err
	}
	return d, nil
}

// Index는 마지막으로 읽기에 성공한 색인이다.
func (d *Definitions) Index() *Index { return d.index }

// Reload는 파일이 바뀌었으면 다시 읽고 바뀌었는지 돌려준다. 오류면 이전 색인을 그대로 둔다.
func (d *Definitions) Reload() (bool, error) {
	files, err := d.read()
	if err != nil {
		return false, err
	}
	if d.index != nil && files.equal(d.files) {
		return false, nil
	}
	var s Settings
	if err := json.Unmarshal([]byte(files.settings), &s, json.RejectUnknownMembers(true)); err != nil {
		return false, fmt.Errorf("dispatch: 설정 %s: %w", d.settings, err)
	}
	defs, invalid, err := botdef.Lint(d.dir)
	if err != nil {
		return false, err
	}
	if len(invalid) > 0 {
		var errs []error
		for _, e := range invalid {
			errs = append(errs, e)
		}
		return false, errors.Join(errs...)
	}
	index, err := newIndex(defs, files.versions, s)
	if err != nil {
		return false, err
	}
	// 읽는 도중에 바뀌면 버전과 내용이 다른 정의가 섞인다.
	again, err := d.read()
	if err != nil {
		return false, err
	}
	if !again.equal(files) {
		return false, errors.New("dispatch: 읽는 동안 정의나 설정이 바뀜")
	}
	d.files, d.index = files, index
	return true, nil
}

func (d *Definitions) read() (snapshot, error) {
	s := snapshot{versions: map[string]string{}}
	entries, err := os.ReadDir(d.dir)
	if err != nil {
		return s, fmt.Errorf("dispatch: 정의 디렉터리: %w", err)
	}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if s.versions[e.Name()], err = botdef.Version(filepath.Join(d.dir, e.Name())); err != nil {
			return s, err
		}
	}
	for path, text := range map[string]*string{
		filepath.Join(d.dir, "runtime.yaml"): &s.runtime,
		d.settings:                           &s.settings,
	} {
		data, err := os.ReadFile(path)
		if err != nil {
			return s, fmt.Errorf("dispatch: %w", err)
		}
		*text = string(data)
	}
	return s, nil
}
