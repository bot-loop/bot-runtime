package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"

	"github.com/bot-loop/bot-approval/card"

	"github.com/bot-loop/bot-runtime/event"
	"github.com/bot-loop/bot-runtime/gateway"
	"github.com/bot-loop/bot-runtime/gateway/daily"
	"github.com/bot-loop/bot-runtime/gateway/slack/approvalgate"
	"github.com/bot-loop/bot-runtime/gateway/telemetry"
	"github.com/bot-loop/bot-runtime/inbox"
)

// 봇 정의의 button.action_ids와 같은 형식이다. 승인 버튼의 id에는 점이 있어 여기에 들지 않는다.
var recordActionID = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// Interactive는 누른 버튼을 action_id에 따라 승인 게이트나 inbox로 보낸다. 빈 값은 모든 버튼을 거부한다.
type Interactive struct {
	approval *approvalgate.Gate
	record   map[string]bool
}

// NewInteractive는 approval이 nil이면 승인 버튼을, recordActions에 없으면 기록 버튼을 거부하는 Interactive를 만든다.
func NewInteractive(approval *approvalgate.Config, recordActions []string) (Interactive, error) {
	x := Interactive{record: map[string]bool{}}
	for _, id := range recordActions {
		if !recordActionID.MatchString(id) {
			return Interactive{}, fmt.Errorf("slack: 기록 버튼의 action_id 형식이 아님: %q", id)
		}
		x.record[id] = true
	}
	if approval != nil {
		var err error
		if x.approval, err = approvalgate.New(*approval); err != nil {
			return Interactive{}, err
		}
	}
	return x, nil
}

// interact는 버튼이 갈 곳에서 처리된 뒤에만 ack한다. ack하지 않으면 Slack이 누른 사람에게 오류를 보여 준다.
func (c *conn) interact(ctx context.Context, e envelope, receipt *telemetry.Receipt) daily.Result {
	log := c.log.With("envelope_id", e.ID)
	result, err := c.interactive.handle(ctx, c.store, log, e.Payload, receipt)
	if err != nil {
		log.Error("버튼을 처리하지 못해 ack하지 않음", "err", err.Error())
		return daily.Error
	}
	c.ack(ctx, log, e.ID)
	return result
}

func (x Interactive) handle(ctx context.Context, store gateway.Store, log *slog.Logger, payload []byte, receipt *telemetry.Receipt) (daily.Result, error) {
	var p struct {
		Type     string `json:"type"`
		APIAppID string `json:"api_app_id"`
		Team     struct {
			ID string `json:"id"`
		} `json:"team"`
		User struct {
			ID     string `json:"id"`
			TeamID string `json:"team_id"`
		} `json:"user"`
		Actions []struct {
			ActionID string `json:"action_id"`
			ActionTS string `json:"action_ts"`
		} `json:"actions"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return "", fmt.Errorf("payload 읽기: %w", err)
	}
	if p.Type != "block_actions" || len(p.Actions) != 1 {
		return "", fmt.Errorf("버튼 하나를 누른 것이 아님: type %q, actions %d개", p.Type, len(p.Actions))
	}
	action := p.Actions[0]
	switch id := action.ActionID; {
	case id == card.ActionApprove || id == card.ActionReject:
		receipt.Trace(&event.Received{App: p.APIAppID, Type: p.Type + "." + id})
		if x.approval == nil {
			return "", errors.New("승인 게이트 설정이 없음")
		}
		if err := x.approval.Forward(ctx, log, payload); err != nil {
			return "", err
		}
		return daily.Forwarded, nil
	case !x.record[id]:
		return "", fmt.Errorf("모르는 action_id %q", id)
	}
	team := p.Team.ID
	if team == "" { // 조직에 설치한 앱은 team이 null이다
		team = p.User.TeamID
	}
	if p.APIAppID == "" || team == "" || p.User.ID == "" || action.ActionTS == "" {
		return "", errors.New("api_app_id, 팀 ID, user.id, action_ts 중 빈 값")
	}
	click := strings.Join([]string{team, p.User.ID, action.ActionID, action.ActionTS}, ":")
	received := event.Received{
		Source:    event.SourceSlack,
		App:       p.APIAppID,
		DedupeKey: inbox.SlackKey(p.APIAppID, click, payload),
		Tenant:    team,
		Type:      p.Type + "." + action.ActionID,
		Body:      payload,
	}
	receipt.Trace(&received)
	result, err := store.Put(ctx, received)
	if err != nil {
		return "", fmt.Errorf("inbox 저장: %w", err)
	}
	return daily.Result(result), nil
}
