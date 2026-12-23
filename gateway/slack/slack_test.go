package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bot-loop/bot-runtime/event"
	"github.com/bot-loop/bot-runtime/gateway/slack/slacktest"
	"github.com/bot-loop/bot-runtime/inbox"
)

type storeFunc func(context.Context, event.Received) (inbox.Result, error)

func (f storeFunc) Put(ctx context.Context, r event.Received) (inbox.Result, error) { return f(ctx, r) }

func stored(context.Context, event.Received) (inbox.Result, error) { return inbox.Stored, nil }

// output은 여러 고루틴이 쓰는 로그다.
type output struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.Write(p)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.String()
}

// run은 앱의 수신을 시작한다. stop은 정상 종료를 시키고 끝날 때까지 기다린다.
func run(t *testing.T, client *http.Client, store storeFunc) (logs *output, stop func()) {
	t.Helper()
	app, err := New([]byte(slacktest.Token), client)
	if err != nil {
		t.Fatal(err)
	}
	return runApp(t, app, store)
}

func runApp(t *testing.T, app *App, store storeFunc) (logs *output, stop func()) {
	t.Helper()
	logs = &output{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		app.Run(ctx, store, slog.New(slog.NewTextHandler(logs, nil)))
	}()
	stop = func() { cancel(); <-done }
	t.Cleanup(stop)
	return logs, stop
}

func body(eventID string) string {
	return fmt.Sprintf(`{"team_id":"T0","api_app_id":"A0EXAMPLE","type":"event_callback","event_id":%q,"event":{"type":"app_mention"}}`, eventID)
}

func wantAck(t *testing.T, c *slacktest.Conn, want string) {
	t.Helper()
	if got := c.Ack(5 * time.Second); got != want {
		t.Errorf("ack %q, 기대값 %q", got, want)
	}
}

// nextConn은 wait 안에 열린 다음 연결이다.
func nextConn(t *testing.T, s *slacktest.Slack, wait time.Duration) *slacktest.Conn {
	t.Helper()
	select {
	case c := <-s.Conns:
		return c
	case <-time.After(wait):
		t.Fatalf("%v 안에 연결하지 않음", wait)
		return nil
	}
}

func TestApp_StoresGoldenEvent(t *testing.T) {
	read := func(name string) []byte {
		data, err := os.ReadFile("../../event/testdata/slack-mention." + name + ".json")
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	var want event.Event
	if err := json.Unmarshal(read("event"), &want); err != nil {
		t.Fatal(err)
	}
	want.TraceParent = "" // 관문 span은 #13
	synctest.Test(t, func(t *testing.T) {
		fake := slacktest.New(t)
		puts := make(chan event.Received, 1)
		run(t, fake.Client, func(_ context.Context, r event.Received) (inbox.Result, error) {
			puts <- r
			return inbox.Stored, nil
		})
		c := nextConn(t, fake, time.Second)
		golden := strings.TrimSpace(string(read("body")))
		c.SendEvent(t, "e-1", golden)
		wantAck(t, c, "e-1")
		got, err := event.New(<-puts, want.ReceivedAt)
		if err != nil {
			t.Fatal(err)
		}
		if string(got.Body) != golden {
			t.Error("저장한 본문이 받은 바이트와 다름")
		}
		got.Body, want.Body = nil, nil
		if !reflect.DeepEqual(got, want) {
			t.Errorf("이벤트 %+v, 기대값 %+v", got, want)
		}
	})
}

func TestApp_MessageType(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := slacktest.New(t)
		puts := make(chan event.Received, 1)
		run(t, fake.Client, func(_ context.Context, r event.Received) (inbox.Result, error) {
			puts <- r
			return inbox.Stored, nil
		})
		nextConn(t, fake, time.Second).SendEvent(t, "e-1",
			`{"team_id":"T0","api_app_id":"A0EXAMPLE","event_id":"Ev1","event":{"type":"message","channel_type":"channel"}}`)
		if got := (<-puts).Type; got != "message.channels" {
			t.Errorf("type %q, 기대값 message.channels", got)
		}
	})
}

func TestApp_AcksOnlyAfterPut(t *testing.T) {
	for _, c := range []struct {
		name   string
		result inbox.Result
		err    error
		ack    string
	}{
		{"저장", inbox.Stored, nil, "e-1"},
		{"중복", inbox.Duplicate, nil, "e-1"},
		{"크기 거절", inbox.RejectedSize, nil, "e-1"},
		{"본문 거절", inbox.RejectedBody, nil, "e-1"},
		{"저장 실패", "", errors.New("DB 연결 실패"), ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fake := slacktest.New(t)
				release := make(chan struct{})
				run(t, fake.Client, func(context.Context, event.Received) (inbox.Result, error) {
					<-release
					return c.result, c.err
				})
				conn := nextConn(t, fake, time.Second)
				conn.SendEvent(t, "e-1", body("Ev1"))
				if id := conn.Ack(time.Second); id != "" {
					t.Errorf("저장이 끝나기 전에 %s를 ack함", id)
				}
				close(release)
				wantAck(t, conn, c.ack)
			})
		})
	}
}

// DB가 멈추면 2초에 포기하고 ack하지 않는다. DB가 돌아온 뒤의 재전송은 ack한다.
func TestApp_PutDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := slacktest.New(t)
		took := make(chan time.Duration, 1)
		stalled := true
		logs, _ := run(t, fake.Client, func(ctx context.Context, _ event.Received) (inbox.Result, error) {
			if !stalled {
				return inbox.Stored, nil
			}
			start := time.Now()
			select {
			case <-ctx.Done():
				took <- time.Since(start)
				return "", ctx.Err()
			case <-time.After(time.Hour):
				return inbox.Stored, nil
			}
		})
		c := nextConn(t, fake, time.Second)
		c.SendEvent(t, "e-1", body("Ev1"))
		wantAck(t, c, "")
		select {
		case d := <-took:
			if d != 2*time.Second {
				t.Errorf("저장을 %v에 포기함, 기대값 2초", d)
			}
		default:
			t.Error("5초가 지나도 저장을 기다림")
		}
		if !strings.Contains(logs.String(), "저장하지 못해 ack하지 않음") {
			t.Errorf("저장 실패 로그가 없음: %s", logs)
		}
		stalled = false
		c.SendEvent(t, "e-2", body("Ev1"))
		wantAck(t, c, "e-2")
	})
}

// 기한은 자리를 기다리는 시간을 포함한다. 멈춘 DB 앞에 envelope이 쌓여도 2초를 넘긴 것은 저장하지 않는다.
func TestApp_DeadlineIncludesQueueing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := slacktest.New(t)
		var mu sync.Mutex
		started, late := 0, 0
		run(t, fake.Client, func(ctx context.Context, _ event.Received) (inbox.Result, error) {
			mu.Lock()
			started++
			if ctx.Err() != nil {
				late++
			}
			mu.Unlock()
			time.Sleep(putTimeout + time.Second)
			return "", context.DeadlineExceeded
		})
		c := nextConn(t, fake, time.Second)
		for i := range maxInFlight + 1 {
			c.SendEvent(t, fmt.Sprint("e-", i), body(fmt.Sprint("Ev", i)))
		}
		count := func(wantStarted, wantLate int) {
			t.Helper()
			mu.Lock()
			defer mu.Unlock()
			if started != wantStarted || late != wantLate {
				t.Errorf("시작한 저장 %d개, 그중 기한이 지난 것 %d개. 기대값 %d개와 %d개", started, late, wantStarted, wantLate)
			}
		}
		synctest.Wait()
		count(maxInFlight, 0)
		time.Sleep(putTimeout + 2*time.Second)
		count(maxInFlight+1, 1)
	})
}

// 느린 저장 하나가 뒤의 envelope을 막지 않는다.
func TestApp_HandlesConcurrently(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := slacktest.New(t)
		run(t, fake.Client, func(ctx context.Context, r event.Received) (inbox.Result, error) {
			if strings.HasSuffix(r.DedupeKey, ":slow") {
				time.Sleep(time.Second)
			}
			return inbox.Stored, nil
		})
		c := nextConn(t, fake, time.Second)
		c.SendEvent(t, "e-slow", body("slow"))
		c.SendEvent(t, "e-fast", body("fast"))
		wantAck(t, c, "e-fast")
		wantAck(t, c, "e-slow")
	})
}

func TestApp_OversizedBodyReachesInbox(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := slacktest.New(t)
		sizes := make(chan int, 1)
		run(t, fake.Client, func(_ context.Context, r event.Received) (inbox.Result, error) {
			sizes <- len(r.Body)
			return inbox.RejectedSize, nil
		})
		c := nextConn(t, fake, time.Second)
		c.SendEvent(t, "e-1", strings.Replace(body("Ev1"), "{", `{"pad":"`+strings.Repeat("a", inbox.MaxBodyBytes)+`",`, 1))
		wantAck(t, c, "e-1")
		select {
		case n := <-sizes:
			if n <= inbox.MaxBodyBytes {
				t.Errorf("넘긴 본문 %d바이트, 기대값은 상한 초과", n)
			}
		default:
			t.Error("inbox에 넘기지 않음")
		}
	})
}

func TestApp_LeavesOtherMessagesUnacked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := slacktest.New(t)
		run(t, fake.Client, func(_ context.Context, r event.Received) (inbox.Result, error) {
			if r.DedupeKey != "A0EXAMPLE:Ev1" {
				t.Errorf("저장하면 안 되는 것을 저장함: %+v", r)
			}
			return inbox.Stored, nil
		})
		c := nextConn(t, fake, time.Second)
		for _, message := range []string{
			`{"type":"interactive","envelope_id":"e-button","payload":{"type":"block_actions"}}`,
			`{"type":"slash_commands","envelope_id":"e-command","payload":{}}`,
			`{"type":"events_api","envelope_id":"e-text","payload":"text"}`,
			`{"type":"events_api","envelope_id":"e-none"}`,
			`not json`,
		} {
			c.Send(t, message)
		}
		wantAck(t, c, "")
		c.SendEvent(t, "e-1", body("Ev1"))
		wantAck(t, c, "e-1")
	})
}

// 새 연결을 열기 전에 이전 연결을 끊으면 그 사이의 이벤트가 재전송을 기다린다.
func TestApp_ReplacesConnectionOnDisconnect(t *testing.T) {
	for _, reason := range []string{"warning", "refresh_requested"} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fake := slacktest.New(t)
				logs, _ := run(t, fake.Client, stored)
				old := nextConn(t, fake, time.Second)
				time.Sleep(time.Hour)
				old.Send(t, `{"type":"disconnect","reason":"`+reason+`","debug_info":{"host":"wss-1"}}`)
				fresh := nextConn(t, fake, time.Second)
				old.SendEvent(t, "e-old", body("Ev1"))
				wantAck(t, old, "e-old")
				fresh.SendEvent(t, "e-new", body("Ev2"))
				wantAck(t, fresh, "e-new")
				select {
				case <-old.Done:
				case <-time.After(retireAfter + time.Second):
					t.Errorf("이전 연결을 %v 뒤에도 끊지 않음", retireAfter)
				}
				fresh.SendEvent(t, "e-after", body("Ev3"))
				wantAck(t, fresh, "e-after")
				if n := len(fake.Opened()); n != 2 {
					t.Errorf("연결 주소를 %d번 받음, 기대값 2번", n)
				}
				for _, want := range []string{"reconnects=0", "reconnects=1", "disconnect(" + reason + ")"} {
					if !strings.Contains(logs.String(), want) {
						t.Errorf("로그에 %s가 없음: %s", want, logs)
					}
				}
			})
		})
	}
}

func TestApp_ReconnectsAfterDrop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := slacktest.New(t)
		logs, _ := run(t, fake.Client, stored)
		nextConn(t, fake, time.Second).Drop()
		nextConn(t, fake, time.Second).Drop()
		c := nextConn(t, fake, 2*time.Second)
		c.SendEvent(t, "e-1", body("Ev1"))
		wantAck(t, c, "e-1")
		if !strings.Contains(logs.String(), "reconnects=2") {
			t.Errorf("재연결 2회가 로그에 없음: %s", logs)
		}
	})
}

func TestApp_ReplacesSilentConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := slacktest.New(t)
		run(t, fake.Client, stored)
		c := nextConn(t, fake, time.Second)
		select {
		case <-fake.Conns:
			t.Fatal("ping에 답하는 연결을 바꿈")
		case <-time.After(time.Hour):
		}
		c.Hang()
		c.SendEvent(t, "e-1", body("Ev1"))
		nextConn(t, fake, pingEvery+pingTimeout+time.Second)
	})
}

func TestApp_BacksOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const failures = 10
		fake := slacktest.New(t)
		fake.FirstMessage(slices.Repeat([]string{`{"type":"disconnect","reason":"too_many_websockets"}`}, failures)...)
		run(t, fake.Client, stored)
		nextConn(t, fake, 10*time.Minute)
		opened := fake.Opened()
		if len(opened) != failures+1 {
			t.Fatalf("%d번 연결함, 기대값 %d번", len(opened), failures+1)
		}
		limit := time.Second
		for i := range failures {
			gap := opened[i+1].Sub(opened[i])
			if i == 0 {
				if gap > 100*time.Millisecond {
					t.Errorf("첫 재연결까지 %v, 기대값은 바로", gap)
				}
				continue
			}
			if gap < limit/2 || gap > limit {
				t.Errorf("%d번째 재연결까지 %v, 기대값 %v~%v", i+1, gap, limit/2, limit)
			}
			limit = min(2*limit, 30*time.Second)
		}
	})
}

// 오래 유지된 연결이 끝나면 앞선 실패와 관계없이 바로 다시 연결한다.
func TestApp_BackoffResetsAfterStableConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := slacktest.New(t)
		fake.FirstMessage(slices.Repeat([]string{`{"type":"disconnect","reason":"too_many_websockets"}`}, 5)...)
		run(t, fake.Client, stored)
		c := nextConn(t, fake, time.Minute)
		time.Sleep(time.Hour)
		c.Drop()
		nextConn(t, fake, 100*time.Millisecond)
	})
}

func TestApp_RetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := slacktest.New(t)
		fake.FailOpen(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "45")
			w.WriteHeader(http.StatusTooManyRequests)
		})
		run(t, fake.Client, stored)
		nextConn(t, fake, time.Minute)
		if opened := fake.Opened(); opened[1].Sub(opened[0]) != 45*time.Second {
			t.Errorf("다시 부르기까지 %v, 기대값 45초", opened[1].Sub(opened[0]))
		}
	})
}

// 응답이 멈춘 주소 발급은 10초에 포기하고 다시 한다.
func TestApp_OpenTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := slacktest.New(t)
		fake.FailOpen(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
		run(t, fake.Client, stored)
		nextConn(t, fake, openTimeout+time.Second)
	})
}

// 종료할 때 저장하던 envelope은 저장하고 ack한 뒤 연결을 닫는다.
func TestApp_ShutdownFinishesInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := slacktest.New(t)
		_, stop := run(t, fake.Client, func(ctx context.Context, _ event.Received) (inbox.Result, error) {
			select {
			case <-time.After(time.Second):
				return inbox.Stored, nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		})
		c := nextConn(t, fake, time.Second)
		c.SendEvent(t, "e-1", body("Ev1"))
		synctest.Wait()
		start := time.Now()
		stop()
		if took := time.Since(start); took > putTimeout+ackTimeout {
			t.Errorf("종료에 %v 걸림", took)
		}
		wantAck(t, c, "e-1")
		<-c.Done
	})
}

// 앱 수준 토큰과 WebSocket 주소의 ticket은 어떤 실패에서도 로그에 나오지 않는다.
func TestApp_LogsNoSecrets(t *testing.T) {
	reply := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}
	}
	broken := func(host string) func(*testing.T, *slacktest.Slack) *http.Client {
		return func(_ *testing.T, fake *slacktest.Slack) *http.Client {
			dial := fake.Client.Transport.(*http.Transport).DialTLSContext
			return &http.Client{Transport: &http.Transport{
				DisableKeepAlives: true,
				DialTLSContext: func(ctx context.Context, network, address string) (net.Conn, error) {
					if strings.HasPrefix(address, host) {
						return nil, errors.New("연결 거부")
					}
					return dial(ctx, network, address)
				},
			}}
		}
	}
	open := func(replies ...http.HandlerFunc) func(*testing.T, *slacktest.Slack) *http.Client {
		return func(_ *testing.T, fake *slacktest.Slack) *http.Client {
			fake.FailOpen(replies...)
			return fake.Client
		}
	}
	first := func(message string) func(*testing.T, *slacktest.Slack) *http.Client {
		return func(_ *testing.T, fake *slacktest.Slack) *http.Client {
			fake.FirstMessage(message)
			return fake.Client
		}
	}
	for _, c := range []struct {
		name  string
		setup func(*testing.T, *slacktest.Slack) *http.Client
		want  string
	}{
		{"주소 발급 연결 실패", broken("slack.com"), "연결 거부"},
		{"WebSocket 연결 실패", broken("wss-primary"), "연결 거부"},
		{"토큰 거부", open(reply(200, `{"ok":false,"error":"invalid_auth"}`)), "invalid_auth"},
		{"서버 오류", open(reply(503, "")), "HTTP 503"},
		{"JSON이 아닌 응답", open(reply(200, "<html>")), "응답 읽기"},
		{"wss가 아닌 주소", open(reply(200, `{"ok":true,"url":"http://slack.com/?ticket=`+slacktest.Ticket+`"}`)), "wss://가 아님"},
		{"읽을 수 없는 주소", open(reply(200, `{"ok":true,"url":"wss://slack.com/%zz?ticket=`+slacktest.Ticket+`"}`)), "wss://가 아님"},
		{"WebSocket 거절", first(""), "403"},
		{"hello가 아닌 첫 글", first(`{"type":"disconnect","reason":"link_disabled"}`), "link_disabled"},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fake := slacktest.New(t)
				logs, stop := run(t, c.setup(t, fake), stored)
				time.Sleep(time.Minute)
				stop()
				if !strings.Contains(logs.String(), c.want) {
					t.Errorf("로그에 %q가 없음: %s", c.want, logs)
				}
				for _, secret := range []string{slacktest.Token, slacktest.Ticket} {
					if strings.Contains(logs.String(), secret) {
						t.Errorf("로그에 비밀값이 나옴: %s", logs)
					}
				}
			})
		})
	}
}

func TestNew_RejectsOtherTokens(t *testing.T) {
	for _, token := range []string{"", "xapp-", "xoxb-1-secrettoken", "xapp-1-secrettoken\nxapp-2", " " + slacktest.Token} {
		_, err := New([]byte(token), http.DefaultClient)
		if err == nil {
			t.Errorf("토큰 %q를 받음", token)
		} else if strings.Contains(err.Error(), "secrettoken") {
			t.Errorf("오류에 토큰이 나옴: %v", err)
		}
	}
}
