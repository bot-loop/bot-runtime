package slack

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bot-loop/bot-approval/reqauth"
	"github.com/bot-loop/bot-approval/slackcb"

	"github.com/bot-loop/bot-runtime/event"
	"github.com/bot-loop/bot-runtime/gateway/slack/slacktest"
	"github.com/bot-loop/bot-runtime/inbox"
)

const (
	approve = "approval.approve"
	reject  = "approval.reject"
)

// click은 U0CLICK이 버튼을 누른 payload다. 버튼 값의 제안 ID 자리에는 다른 사용자 ID를 넣는다.
func click(actionID string) string {
	return fmt.Sprintf(`{"type":"block_actions","api_app_id":"A0EXAMPLE", "team":{"id":"T0"},"user":{"id":"U0CLICK","team_id":"T0USER"},`+
		`"message":{"user":"U0BOT"},"response_url":"https://hooks.slack.com/actions/T0/1/secretresponse",`+
		`"actions":[{"type":"button","action_id":%q,"value":"%s:U0OTHER","action_ts":"1800000000.000100"}]}`,
		actionID, strings.Repeat("ab", 32))
}

func interactiveEnvelope(id, payload string) string {
	return fmt.Sprintf(`{"type":"interactive","envelope_id":%q,"accepts_response_payload":false,"payload":%s}`, id, payload)
}

func requestKey(t *testing.T) reqauth.Key {
	t.Helper()
	key, err := reqauth.ParseKey(strings.Repeat("0b", 32))
	if err != nil {
		t.Fatal(err)
	}
	return key
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func answer(status int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// runInteractive는 가짜 Slack에 연결한 앱을 띄운다. 기록 버튼은 adopt 하나다. gate가 nil이면 승인 게이트 설정이 없다.
func runInteractive(t *testing.T, gate roundTrip, store storeFunc) (*slacktest.Conn, *output) {
	t.Helper()
	fake := slacktest.New(t)
	app, err := New([]byte(slacktest.Token), fake.Client)
	if err != nil {
		t.Fatal(err)
	}
	var approval *Approval
	if gate != nil {
		approval = &Approval{URL: "https://approval.example.com", Key: requestKey(t)}
	}
	if app.Interactive, err = NewInteractive(approval, []string{"adopt"}); err != nil {
		t.Fatal(err)
	}
	if gate != nil {
		app.Interactive.approval.client.Transport = gate
	}
	logs, _ := runApp(t, app, store)
	return nextConn(t, fake, time.Second), logs
}

func noGate(t *testing.T) roundTrip {
	return func(*http.Request) (*http.Response, error) {
		t.Error("승인 게이트로 보냄")
		return answer(200, `{"outcome":"recorded"}`)
	}
}

func noStore(t *testing.T) storeFunc {
	return func(_ context.Context, r event.Received) (inbox.Result, error) {
		t.Errorf("inbox에 저장함: %s", r.Type)
		return inbox.Stored, nil
	}
}

func TestInteractive_ApprovalGoesToGate(t *testing.T) {
	for id, decision := range map[string]slackcb.Decision{approve: slackcb.Approve, reject: slackcb.Reject} {
		t.Run(id, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				keys := map[string][]reqauth.Key{"runtime": {requestKey(t)}}
				release := make(chan struct{})
				c, logs := runInteractive(t, func(r *http.Request) (*http.Response, error) {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Error(err)
					}
					if got := r.Method + " " + r.URL.String(); got != "POST https://approval.example.com/v1/interactions" {
						t.Errorf("요청 %s", got)
					}
					if caller, err := reqauth.Verify(keys, r, body, time.Now()); err != nil || caller != "runtime" {
						t.Errorf("호출자 %q, 서명 확인 %v", caller, err)
					}
					if string(body) != click(id) {
						t.Errorf("payload를 고쳐 보냄: %s", body)
					}
					got, err := slackcb.ParseInteraction(body)
					if err != nil || got.UserID != "U0CLICK" || got.Decision != decision {
						t.Errorf("게이트가 읽은 클릭 %+v, 오류 %v", got, err)
					}
					<-release
					return answer(200, `{"outcome":"recorded","code":"","approvals":1,"required":2}`)
				}, noStore(t))
				c.Send(t, interactiveEnvelope("e-1", click(id)))
				if got := c.Ack(time.Second); got != "" {
					t.Error("게이트가 답하기 전에 ack함")
				}
				close(release)
				wantAck(t, c, "e-1")
				if strings.Contains(logs.String(), "secretresponse") {
					t.Errorf("로그에 response_url이 나옴: %s", logs)
				}
			})
		})
	}
}

// 게이트가 누른 결정을 반영했다고 답한 때만 ack한다.
func TestInteractive_AcksOnlyAppliedDecision(t *testing.T) {
	const recorded = `{"outcome":"recorded","code":"","approvals":1,"required":2}`
	for _, c := range []struct {
		name   string
		status int
		body   string
		ack    bool
	}{
		{"승인 기록", 200, recorded, true},
		{"서명", 200, `{"outcome":"signed","code":"","approvals":2,"required":2}`, true},
		{"거절", 200, `{"outcome":"rejected","code":"","approvals":0,"required":0}`, true},
		{"이미 승인한 사람", 200, `{"outcome":"refused","code":"duplicate_click","approvals":1,"required":2}`, true},
		{"자기 승인", 200, `{"outcome":"refused","code":"self_approval","approvals":0,"required":1}`, false},
		{"이미 거절된 제안", 200, `{"outcome":"refused","code":"rejected","approvals":0,"required":1}`, false},
		{"이미 처리된 제안", 200, `{"outcome":"refused","code":"already_executed","approvals":1,"required":1}`, false},
		{"서명 실패", 200, `{"outcome":"failed","code":"sign_failed","approvals":1,"required":1}`, false},
		{"모르는 결과", 200, `{"outcome":"queued","code":""}`, false},
		{"결과 없음", 200, `{}`, false},
		{"JSON이 아님", 200, `<html>`, false},
		{"잘린 응답", 200, recorded[:len(recorded)-1], false},
		{"형식이 다른 응답", 200, `{"outcome":"recorded","code":"","approvals":"1"}`, false},
		{"모르는 사용자", 403, `{"code":"unknown_user"}`, false},
		{"저장소 오류", 503, `{"code":"store_unavailable"}`, false},
		{"오류 코드와 성공 본문", 500, recorded, false},
		{"202", 202, recorded, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conn, logs := runInteractive(t, func(*http.Request) (*http.Response, error) { return answer(c.status, c.body) }, noStore(t))
				conn.Send(t, interactiveEnvelope("e-1", click(approve)))
				want := ""
				if c.ack {
					want = "e-1"
				}
				wantAck(t, conn, want)
				if failed := strings.Contains(logs.String(), "버튼을 처리하지 못해 ack하지 않음"); failed == c.ack {
					t.Errorf("실패 로그 %v: %s", failed, logs)
				}
			})
		})
	}
}

func TestInteractive_GateUnreachable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := runInteractive(t, func(*http.Request) (*http.Response, error) { return nil, errors.New("연결 거부") }, noStore(t))
		c.Send(t, interactiveEnvelope("e-1", click(approve)))
		wantAck(t, c, "")
	})
}

// 게이트가 멈추면 2초에 포기한다. 3초가 지난 ack는 누른 사람에게 이미 오류가 보인 뒤다.
func TestInteractive_GateDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		took := make(chan time.Duration, 1)
		c, _ := runInteractive(t, func(r *http.Request) (*http.Response, error) {
			start := time.Now()
			select {
			case <-r.Context().Done():
				took <- time.Since(start)
				return nil, r.Context().Err()
			case <-time.After(time.Minute):
				return answer(200, `{"outcome":"recorded"}`)
			}
		}, noStore(t))
		c.Send(t, interactiveEnvelope("e-1", click(approve)))
		wantAck(t, c, "")
		select {
		case d := <-took:
			if d != 2*time.Second {
				t.Errorf("%v에 포기함, 기대값 2초", d)
			}
		default:
			t.Error("5초가 지나도 게이트를 기다림")
		}
	})
}

func TestInteractive_RecordGoesToInbox(t *testing.T) {
	for _, c := range []struct{ name, payload, tenant string }{
		{"워크스페이스 설치", click("adopt"), "T0"},
		{"조직 설치", strings.Replace(click("adopt"), `{"id":"T0"}`, "null", 1), "T0USER"},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				puts := make(chan event.Received, 1)
				conn, _ := runInteractive(t, noGate(t), func(_ context.Context, r event.Received) (inbox.Result, error) {
					puts <- r
					return inbox.Stored, nil
				})
				conn.Send(t, interactiveEnvelope("e-1", c.payload))
				wantAck(t, conn, "e-1")
				var got event.Received
				select {
				case got = <-puts:
				default:
					t.Fatal("inbox에 넣지 않음")
				}
				want := event.Received{
					Source:    "slack",
					App:       "A0EXAMPLE",
					DedupeKey: "A0EXAMPLE:" + c.tenant + ":U0CLICK:adopt:1800000000.000100",
					Tenant:    c.tenant,
					Type:      "block_actions.adopt",
					Body:      []byte(c.payload),
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("저장한 값 %+v, 기대값 %+v", got, want)
				}
				if _, err := event.New(got, time.Now()); err != nil {
					t.Errorf("event.v1이 아님: %v", err)
				}
			})
		})
	}
}

func TestInteractive_RecordNotAckedWithoutPut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := runInteractive(t, noGate(t), func(context.Context, event.Received) (inbox.Result, error) {
			return "", errors.New("DB 연결 실패")
		})
		c.Send(t, interactiveEnvelope("e-1", click("adopt")))
		wantAck(t, c, "")
	})
}

// 어느 쪽인지 정할 수 없는 상호작용은 아무 데도 보내지 않고 ack하지 않는다.
func TestInteractive_RejectsUnknown(t *testing.T) {
	const action = `"actions":[{`
	for _, c := range []struct{ name, payload, reason string }{
		{"모르는 action id", click("deploy_now"), `모르는 action_id \"deploy_now\"`},
		{"승인 버튼과 앞부분만 같은 action id", click("approval.approve_all"), "모르는 action_id"},
		{"빈 action id", click(""), "모르는 action_id"},
		{"버튼이 아닌 상호작용", strings.Replace(click("adopt"), "block_actions", "view_submission", 1), "view_submission"},
		{"동작 없음", `{"type":"block_actions","api_app_id":"A0EXAMPLE","actions":[]}`, "actions 0개"},
		{"동작 둘", strings.Replace(click(approve), action, action+`"action_id":"adopt"},{`, 1), "actions 2개"},
		{"누른 사람 없음", strings.Replace(click("adopt"), "U0CLICK", "", 1), "user.id"},
		{"앱 없음", strings.Replace(click("adopt"), "A0EXAMPLE", "", 1), "api_app_id"},
		{"팀 없음", strings.NewReplacer("T0USER", "", `"T0"`, `""`).Replace(click("adopt")), "팀 ID"},
		{"누른 시각 없음", strings.Replace(click("adopt"), "1800000000.000100", "", 1), "action_ts"},
		{"객체가 아닌 payload", `"text"`, "payload 읽기"},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conn, logs := runInteractive(t, noGate(t), noStore(t))
				conn.Send(t, interactiveEnvelope("e-1", c.payload))
				wantAck(t, conn, "")
				if !strings.Contains(logs.String(), c.reason) {
					t.Errorf("로그에 %s가 없음: %s", c.reason, logs)
				}
			})
		})
	}
}

func TestInteractive_ApprovalWithoutGate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, logs := runInteractive(t, nil, noStore(t))
		c.Send(t, interactiveEnvelope("e-1", click(approve)))
		wantAck(t, c, "")
		if !strings.Contains(logs.String(), "승인 게이트 설정이 없음") {
			t.Errorf("이유가 로그에 없음: %s", logs)
		}
	})
}

func TestNewInteractive_Rejects(t *testing.T) {
	key := requestKey(t)
	for _, c := range []struct {
		name     string
		approval *Approval
		record   []string
	}{
		{"빈 주소", &Approval{Key: key}, nil},
		{"호스트 없는 주소", &Approval{URL: "https:///v1", Key: key}, nil},
		{"평문 주소", &Approval{URL: "http://approval.example.com", Key: key}, nil},
		{"사용자 정보가 든 주소", &Approval{URL: "https://user:pass@approval.example.com", Key: key}, nil},
		{"질의가 든 주소", &Approval{URL: "https://approval.example.com?a=b", Key: key}, nil},
		{"빈 키", &Approval{URL: "https://approval.example.com"}, nil},
		{"승인 버튼을 기록 버튼으로", nil, []string{approve}},
		{"대문자 action id", nil, []string{"Adopt"}},
	} {
		if _, err := NewInteractive(c.approval, c.record); err == nil {
			t.Errorf("%s: 받음", c.name)
		}
	}
	for _, url := range []string{"http://127.0.0.1:20080", "http://localhost:20080", "http://[::1]:20080"} {
		if _, err := NewInteractive(&Approval{URL: url, Key: key}, nil); err != nil {
			t.Errorf("%s: %v", url, err)
		}
	}
}

// 실제 TLS 연결로 확인한다. 서명한 요청은 정한 주소와 확인된 인증서로만 간다.
func TestInteractive_GateConnection(t *testing.T) {
	const path = "/base/v1/interactions"
	paths := make(chan string, 4)
	redirect := false
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths <- r.URL.Path
		if redirect && r.URL.Path == path {
			http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
			return
		}
		_, _ = io.WriteString(w, `{"outcome":"recorded"}`)
	}))
	server.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError) // 일부러 실패시킨 TLS 연결
	server.StartTLS()
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	forward := func(roots *x509.CertPool) error {
		g, err := newApprovalGate(Approval{URL: server.URL + "/base/", Key: requestKey(t), Roots: roots})
		if err != nil {
			t.Fatal(err)
		}
		if g.client.Transport.(*http.Transport).Proxy != nil {
			t.Error("승인 게이트를 아웃바운드 프록시로 부름")
		}
		defer g.client.CloseIdleConnections()
		return g.forward(t.Context(), slog.New(slog.DiscardHandler), []byte(click(approve)))
	}
	if err := forward(roots); err != nil {
		t.Fatalf("전달 실패: %v", err)
	}
	if got := <-paths; got != path {
		t.Errorf("경로 %s, 기대값 %s", got, path)
	}
	if err := forward(nil); err == nil || len(paths) != 0 {
		t.Errorf("모르는 인증서의 서버에 보냄: 오류 %v", err)
	}
	redirect = true
	if err := forward(roots); err == nil {
		t.Error("리다이렉트를 성공으로 봄")
	}
	if <-paths; len(paths) != 0 {
		t.Error("리다이렉트를 따라감")
	}
}
