package dispatch

import (
	"crypto/rand"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/bot-loop/bot-runtime/event"
	"github.com/bot-loop/bot-runtime/inbox"
	"github.com/bot-loop/bot-runtime/task"
)

// MaxWait는 이벤트를 받은 때부터 실행이 시작될 때까지 기다릴 수 있는 시간이다. 측정값이 아닌 설계 값이다.
// 작업의 deadline은 받은 시각에 이 값과 정의의 timeout을 더한 시각이다.
const MaxWait = time.Hour

// Ignored.Reason 값.
const (
	Unrouted  = "unrouted"   // 맞는 봇이 없음
	BotAuthor = "bot_author" // 봇이 쓴 글
)

// Ignored는 작업을 만들지 않은 이벤트를 세는 단위다.
type Ignored struct{ Reason, Source, Type string }

// Rejection은 트리거에 맞았지만 다시 해도 작업을 만들 수 없는 이벤트다.
type Rejection struct {
	InboxID   int64
	BotID     string
	BodyBytes int
	Err       error
}

// Result는 Page 하나를 나눈 결과다. Tasks를 모두 시작한 뒤에 커서를 Next로 옮긴다.
type Result struct {
	Tasks    []task.Task
	Ignored  map[Ignored]int
	Rejected []Rejection
	Next     int64
}

// Route는 page의 이벤트마다 맞는 봇의 작업을 만든다. 오류는 이벤트와 관계없는 바이너리 결함이고 커서를 옮기면 안 된다.
func (x *Index) Route(page inbox.Page) (Result, error) {
	r := Result{Ignored: map[Ignored]int{}, Next: page.Next}
	for _, row := range page.Rows {
		if err := x.route(row, &r); err != nil {
			return Result{}, fmt.Errorf("dispatch: inbox %d: %w", row.ID, err)
		}
	}
	return r, nil
}

func (x *Index) route(row inbox.Row, r *Result) error {
	e := row.Event
	ignore := func(reason string) { r.Ignored[Ignored{reason, e.Source, e.Type}]++ }
	found := x.find(e)
	if len(found) == 0 {
		ignore(Unrouted)
		return nil
	}
	place, byBot, bodyErr := readBody(e)
	if byBot {
		ignore(BotAuthor)
		return nil
	}
	trace := e.TraceParent
	if trace == "" {
		trace = NewTraceParent()
	}
	// 방을 읽지 못한 이벤트는 customer 방의 것일 수 있어 출처·앱·타입이 맞는 봇을 모두 대상으로 본다.
	var targets []target
	seen := map[string]bool{} // 트리거 여럿에 맞아도 봇마다 한 번만 실행한다
	customer := false
	for _, to := range found {
		if seen[to.def.ID] || bodyErr == nil && !to.accepts(e.Source, place) {
			continue
		}
		seen[to.def.ID] = true
		targets = append(targets, to)
		customer = customer || to.def.DataScope == "customer"
	}
	if len(targets) == 0 {
		ignore(Unrouted)
		return nil
	}
	for _, to := range targets {
		t, err := task.Task{}, bodyErr
		if err == nil {
			t, err = task.FromEvent(task.Run{
				Bot: to.def, Version: to.version, TraceParent: trace,
				Deadline: e.ReceivedAt.Add(MaxWait + to.def.Budget.Timeout.Duration),
			}, e, row.ID, to.app)
		}
		var invalid *task.InvalidError
		switch {
		case err == nil:
			r.Tasks = append(r.Tasks, t)
			continue
		case errors.As(err, &invalid) && bodyErr == nil && customer:
			// Reason에는 본문의 값이 들어갈 수 있다. 같은 이벤트를 받는 internal 봇의 기록에도 남기지 않는다.
			err = errors.New(invalid.Schema + " 위반")
		case errors.As(err, &invalid), errors.Is(err, task.ErrBodyTooLarge):
		default:
			return err
		}
		r.Rejected = append(r.Rejected, Rejection{InboxID: row.ID, BotID: to.def.ID, BodyBytes: len(e.Body), Err: err})
	}
	return nil
}

func (t target) accepts(source, place string) bool {
	return t.places == nil || place != "" && t.places[placeKey(source, place)]
}

type slackMessage struct {
	User  string `json:"user"`
	BotID string `json:"bot_id"`
}

func (m slackMessage) byBot() bool { return m.BotID != "" || m.User == "USLACKBOT" }

type githubPost struct {
	User struct {
		Type string `json:"type"`
	} `json:"user"`
}

func (p *githubPost) byBot() bool { return p != nil && p.User.Type == "Bot" }

type jiraUser struct {
	AccountType string `json:"accountType"`
}

// readBody는 본문에서 방·저장소·프로젝트와 봇이 쓴 글인지를 읽는다. 읽지 못하면 *task.InvalidError이고 Reason은 오류 종류뿐이다.
func readBody(e event.Event) (place string, byBot bool, err error) {
	read := func(v any) error {
		if err := json.Unmarshal(e.Body, v); err != nil {
			return &task.InvalidError{Schema: "이벤트 본문", Reason: errorKind(err)}
		}
		return nil
	}
	switch e.Source {
	case event.SourceSlack:
		var body struct {
			Event struct {
				slackMessage
				Channel string `json:"channel"`
				// 고치거나 지운 글의 알림은 원래 글을 안에 담는다. 봇 글에 링크 미리보기가 붙어도 온다.
				Message  slackMessage `json:"message"`
				Previous slackMessage `json:"previous_message"`
			} `json:"event"`
		}
		err = read(&body)
		m := body.Event
		return m.Channel, m.byBot() || m.Message.byBot() || m.Previous.byBot(), err
	case event.SourceGitHub:
		var body struct {
			Sender struct {
				Type string `json:"type"`
			} `json:"sender"`
			Repository struct {
				FullName string `json:"full_name"`
			} `json:"repository"`
			Comment     *githubPost `json:"comment"`
			Review      *githubPost `json:"review"`
			Issue       *githubPost `json:"issue"`
			PullRequest *githubPost `json:"pull_request"`
			Discussion  *githubPost `json:"discussion"`
		}
		err = read(&body)
		// push, workflow_run처럼 글이 없는 이벤트는 봇이 일으켜도 받는다. 이미지 태그 커밋은 대개 봇이 올린다.
		post := body.Issue != nil || body.PullRequest != nil || body.Discussion != nil
		return body.Repository.FullName, post && body.Sender.Type == "Bot" || body.Comment.byBot() || body.Review.byBot(), err
	default:
		var body struct {
			User    jiraUser `json:"user"`
			Comment struct {
				Author jiraUser `json:"author"`
			} `json:"comment"`
			Issue struct {
				Fields struct {
					Project struct {
						Key string `json:"key"`
					} `json:"project"`
				} `json:"fields"`
			} `json:"issue"`
		}
		err = read(&body)
		return body.Issue.Fields.Project.Key, body.User.AccountType == "app" || body.Comment.Author.AccountType == "app", err
	}
}

// errorKind는 본문을 읽은 오류를 종류로 바꾼다. 어느 방의 글인지 모르므로 값이 들어갈 수 있는 원래 문구는 버린다.
func errorKind(err error) string {
	var mismatch *json.SemanticError
	switch {
	case errors.Is(err, jsontext.ErrDuplicateName):
		return "필드 이름이 겹침"
	case errors.As(err, &mismatch):
		return "필드 타입이 다름"
	default:
		return "JSON 문법 오류"
	}
}

// NewTraceParent는 traceparent가 없는 이벤트와 예약 실행의 추적을 새로 시작한다.
func NewTraceParent() string {
	var id [24]byte
	_, _ = rand.Read(id[:]) // 실패하면 프로세스가 끝나고 오류를 돌려주지 않는다
	return fmt.Sprintf("00-%x-%x-01", id[:16], id[16:])
}

// Log는 작업이 되지 않은 이벤트를 기록한다. 커서를 옮긴 뒤에 불러야 다시 읽은 이벤트를 두 번 세지 않는다.
func (r Result) Log(log *slog.Logger) {
	for k, n := range r.Ignored {
		log.Info(k.Reason, "source", k.Source, "type", k.Type, "count", n)
	}
	for _, j := range r.Rejected {
		log.Error("rejected", "inbox_id", j.InboxID, "bot_id", j.BotID, "body_bytes", j.BodyBytes, "error", j.Err)
	}
}
