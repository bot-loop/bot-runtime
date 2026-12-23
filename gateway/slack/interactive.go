package slack

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/bot-loop/bot-approval/card"
	"github.com/bot-loop/bot-approval/reqauth"

	"github.com/bot-loop/bot-runtime/event"
	"github.com/bot-loop/bot-runtime/gateway"
	"github.com/bot-loop/bot-runtime/inbox"
)

const (
	approvalCaller    = "runtime" // 승인 게이트가 버튼 전달을 허용하는 호출자
	maxApprovalAnswer = 64 << 10
)

// 봇 정의의 button.action_ids와 같은 형식이다. 승인 버튼의 id에는 점이 있어 여기에 들지 않는다.
var recordActionID = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// Interactive는 누른 버튼을 action_id에 따라 승인 게이트나 inbox로 보낸다. 빈 값은 모든 버튼을 거부한다.
type Interactive struct {
	approval *approvalGate
	record   map[string]bool
}

// Approval은 승인 게이트의 접속 정보다.
type Approval struct {
	URL   string // https. 루프백 주소만 http 허용
	Key   reqauth.Key
	Roots *x509.CertPool // nil이면 시스템 인증서
}

// NewInteractive는 approval이 nil이면 승인 버튼을, recordActions에 없으면 기록 버튼을 거부하는 Interactive를 만든다.
func NewInteractive(approval *Approval, recordActions []string) (Interactive, error) {
	x := Interactive{record: map[string]bool{}}
	for _, id := range recordActions {
		if !recordActionID.MatchString(id) {
			return Interactive{}, fmt.Errorf("slack: 기록 버튼의 action_id 형식이 아님: %q", id)
		}
		x.record[id] = true
	}
	if approval != nil {
		var err error
		if x.approval, err = newApprovalGate(*approval); err != nil {
			return Interactive{}, err
		}
	}
	return x, nil
}

// interact는 버튼이 갈 곳에서 처리된 뒤에만 ack한다. ack하지 않으면 Slack이 누른 사람에게 오류를 보여 준다.
func (c *conn) interact(ctx context.Context, e envelope) {
	log := c.log.With("envelope_id", e.ID)
	if err := c.interactive.handle(ctx, c.store, log, e.Payload); err != nil {
		log.Error("버튼을 처리하지 못해 ack하지 않음", "err", err.Error())
		return
	}
	c.ack(ctx, log, e.ID)
}

func (x Interactive) handle(ctx context.Context, store gateway.Store, log *slog.Logger, payload []byte) error {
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
		return fmt.Errorf("payload 읽기: %w", err)
	}
	if p.Type != "block_actions" || len(p.Actions) != 1 {
		return fmt.Errorf("버튼 하나를 누른 것이 아님: type %q, actions %d개", p.Type, len(p.Actions))
	}
	action := p.Actions[0]
	switch id := action.ActionID; {
	case id == card.ActionApprove || id == card.ActionReject:
		if x.approval == nil {
			return errors.New("승인 게이트 설정이 없음")
		}
		return x.approval.forward(ctx, log, payload)
	case !x.record[id]:
		return fmt.Errorf("모르는 action_id %q", id)
	}
	team := p.Team.ID
	if team == "" { // 조직에 설치한 앱은 team이 null이다
		team = p.User.TeamID
	}
	if p.APIAppID == "" || team == "" || p.User.ID == "" || action.ActionTS == "" {
		return errors.New("api_app_id, 팀 ID, user.id, action_ts 중 빈 값")
	}
	click := strings.Join([]string{team, p.User.ID, action.ActionID, action.ActionTS}, ":")
	_, err := store.Put(ctx, event.Received{
		Source:    event.SourceSlack,
		App:       p.APIAppID,
		DedupeKey: inbox.SlackKey(p.APIAppID, click, payload),
		Tenant:    team,
		Type:      p.Type + "." + action.ActionID,
		Body:      payload,
	})
	if err != nil {
		return fmt.Errorf("inbox 저장: %w", err)
	}
	return nil
}

// approvalGate는 승인 버튼을 넘기는 클라이언트다. 계약은 bot-approval docs/gate-api.md의 POST /v1/interactions다.
type approvalGate struct {
	url    string
	key    reqauth.Key
	client *http.Client
}

func newApprovalGate(a Approval) (*approvalGate, error) {
	u, err := url.Parse(a.URL)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("slack: 승인 게이트 주소는 사용자 정보와 질의가 없는 절대 URL이어야 함")
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !loopback(u.Hostname())) {
		return nil, errors.New("slack: 승인 게이트 주소는 https여야 함(http는 루프백만)")
	}
	if a.Key == (reqauth.Key{}) {
		return nil, errors.New("slack: 승인 게이트 요청 키가 없음")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil // 내부 서비스라 아웃바운드 프록시를 거치지 않는다
	transport.TLSClientConfig = &tls.Config{RootCAs: a.Roots, MinVersion: tls.VersionTLS12}
	return &approvalGate{
		url: u.JoinPath("v1/interactions").String(),
		key: a.Key,
		client: &http.Client{
			Transport: transport,
			// 리다이렉트를 따라가면 서명한 요청이 다른 주소로 간다.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func loopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

// forward는 payload를 바이트 그대로 넘긴다. 게이트가 누른 결정을 반영했다고 답한 때만 nil이다.
func (g *approvalGate) forward(ctx context.Context, log *slog.Logger, payload []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	reqauth.Sign(req, payload, approvalCaller, g.key, time.Now())
	res, err := g.client.Do(req)
	if err != nil {
		return fmt.Errorf("승인 게이트 호출: %w", err)
	}
	defer res.Body.Close() //nolint:errcheck // 읽기 전용
	var answer struct {
		Outcome   string `json:"outcome"`
		Code      string `json:"code"`
		Approvals int    `json:"approvals"`
		Required  int    `json:"required"`
	}
	err = json.NewDecoder(io.LimitReader(res.Body, maxApprovalAnswer)).Decode(&answer)
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("승인 게이트 응답 HTTP %d: code %q", res.StatusCode, answer.Code)
	}
	if err != nil {
		return fmt.Errorf("승인 게이트 응답 읽기: %w", err)
	}
	switch {
	case answer.Outcome == "recorded", answer.Outcome == "signed", answer.Outcome == "rejected":
	case answer.Outcome == "refused" && answer.Code == "duplicate_click": // 이 사람의 승인은 이미 기록돼 있다
	default:
		return fmt.Errorf("승인 게이트가 누른 결정을 반영하지 않음: outcome %q, code %q", answer.Outcome, answer.Code)
	}
	log.Info("승인 버튼 전달", "outcome", answer.Outcome, "code", answer.Code,
		"approvals", answer.Approvals, "required", answer.Required)
	return nil
}
