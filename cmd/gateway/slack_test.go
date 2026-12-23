package main

import (
	"bufio"
	"context"
	"encoding/pem"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bot-loop/bot-runtime/event"
	"github.com/bot-loop/bot-runtime/gateway/slack"
	"github.com/bot-loop/bot-runtime/gateway/slack/slacktest"
	"github.com/bot-loop/bot-runtime/inbox"
	"github.com/bot-loop/bot-runtime/netout"
)

type stored struct{}

func (stored) Put(context.Context, event.Received) (inbox.Result, error) { return inbox.Stored, nil }

func TestLoadConfig_Slack(t *testing.T) {
	setConfig(t)
	c, err := loadConfig()
	if err != nil || len(c.slack) != 0 {
		t.Fatalf("토큰 파일이 없을 때 Slack 앱 %d개, 오류 %v", len(c.slack), err)
	}
	chat, notify := secretPath(t, "xapp-1-A0CHAT-1-a\n"), secretPath(t, "xapp-1-A0NOTIFY-1-b")
	t.Setenv(slackTokenFiles, chat+", "+notify)
	t.Setenv("EGRESS_ALLOW", "slack.com")
	if c, err = loadConfig(); err != nil {
		t.Fatal(err)
	}
	if len(c.slack) != 2 || c.slack[0].file != chat || c.slack[1].file != notify {
		t.Errorf("Slack 앱 설정 %+v", c.slack)
	}
}

func TestLoadConfig_RejectsSlack(t *testing.T) {
	good := secretPath(t, slacktest.Token)
	for _, c := range []struct{ name, files, allow, proxy, want string }{
		{"없는 파일", good + ",testdata/none", "slack.com", "", slackTokenFiles},
		{"빈 파일", secretPath(t, "\n"), "slack.com", "", slackTokenFiles},
		{"봇 토큰", secretPath(t, "xoxb-1-secrettoken"), "slack.com", "", slackTokenFiles},
		{"스킴 없는 프록시", good, "slack.com", "proxy:3128", "HTTPS_PROXY"},
		{"TLS 프록시", good, "slack.com", "https://proxy:3128", "HTTPS_PROXY"},
		{"빈 허용 목록", good, "", "", "EGRESS_ALLOW"},
		{"slack.com이 없는 허용 목록", good, "wss-primary.slack.com", "", "https://slack.com"},
	} {
		t.Run(c.name, func(t *testing.T) {
			setConfig(t)
			t.Setenv(slackTokenFiles, c.files)
			t.Setenv("EGRESS_ALLOW", c.allow)
			t.Setenv("HTTPS_PROXY", c.proxy)
			_, err := loadConfig()
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("오류 %v, 기대값은 %s가 든 오류", err, c.want)
			}
			if strings.Contains(err.Error(), "secrettoken") {
				t.Errorf("오류에 토큰이 나옴: %v", err)
			}
		})
	}
}

func TestLoadConfig_SlackInteractive(t *testing.T) {
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	ca := secretPath(t, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})))
	key := secretPath(t, strings.Repeat("0b", 32)+"\n")
	const url = "https://approval.example.com"
	for _, c := range []struct{ name, url, key, ca, record, want string }{
		{"버튼 없음", "", "", "", "", ""},
		{"기록 버튼만", "", "", "", " adopt, dismiss ", ""},
		{"모두", url, key, ca, "adopt", ""},
		{"키 없음", url, "", "", "", approvalKeyFile},
		{"주소 없음", "", key, "", "", approvalURL},
		{"CA만 있음", "", "", ca, "", approvalKeyFile},
		{"짧은 키", url, secretPath(t, "secretkey"), "", "", approvalKeyFile},
		{"없는 CA 파일", url, key, "testdata/none", "", approvalCAFile},
		{"인증서가 없는 CA 파일", url, key, key, "", approvalCAFile},
		{"평문 주소", "http://approval.example.com", key, "", "", approvalURL},
		{"승인 버튼을 기록 버튼으로", url, key, "", "approval.approve", slackRecordActions},
	} {
		t.Run(c.name, func(t *testing.T) {
			setConfig(t)
			t.Setenv(slackTokenFiles, secretPath(t, slacktest.Token))
			t.Setenv("EGRESS_ALLOW", "slack.com")
			t.Setenv(approvalURL, c.url)
			t.Setenv(approvalKeyFile, c.key)
			t.Setenv(approvalCAFile, c.ca)
			t.Setenv(slackRecordActions, c.record)
			got, err := loadConfig()
			if c.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				if reflect.DeepEqual(got.slack[0].Interactive, slack.Interactive{}) {
					t.Error("버튼 설정이 앱에 들어가지 않음")
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("오류 %v, 기대값은 %s가 든 오류", err, c.want)
			}
			if strings.Contains(err.Error(), "secretkey") {
				t.Errorf("오류에 키가 나옴: %v", err)
			}
		})
	}
}

// proxySlack은 가짜 Slack으로 이어 주는 CONNECT 프록시를 HTTPS_PROXY에 두고, 프록시가 받은 요청을 돌려준다.
func proxySlack(t *testing.T, fake *slacktest.Slack) <-chan string {
	t.Helper()
	origin := httptest.NewTLSServer(fake.Handler)
	t.Cleanup(origin.Close)
	// netout은 http.DefaultTransport를 복제한다. 가짜 Slack의 인증서를 믿게 한다.
	system := http.DefaultTransport
	trusting := system.(*http.Transport).Clone()
	trusting.TLSClientConfig = origin.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	trusting.TLSClientConfig.ServerName = "example.com" // httptest 인증서의 이름
	http.DefaultTransport = trusting
	t.Cleanup(func() { http.DefaultTransport = system })

	requests := make(chan string, 8)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Method + " " + r.Host
		upstream, err := net.Dial("tcp", origin.Listener.Addr().String())
		if err != nil {
			t.Error(err)
			return
		}
		defer upstream.Close() //nolint:errcheck // 테스트용 터널
		client, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer client.Close() //nolint:errcheck // 테스트용 터널
		_, _ = io.WriteString(client, "HTTP/1.1 200 Connection established\r\n\r\n")
		go func() { _, _ = io.Copy(upstream, client); _ = upstream.Close() }()
		_, _ = io.Copy(client, upstream)
	}))
	t.Cleanup(proxy.Close)
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	return requests
}

// 주소 발급과 WebSocket 모두 HTTPS_PROXY의 CONNECT를 거친다.
func TestSlack_SocketModeThroughProxy(t *testing.T) {
	setConfig(t)
	fake := slacktest.New(t)
	requests := proxySlack(t, fake)
	t.Setenv(slackTokenFiles, secretPath(t, slacktest.Token))
	t.Setenv("EGRESS_ALLOW", "slack.com,wss-primary.slack.com")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	stop := startSlack(t.Context(), stored{}, slog.New(slog.DiscardHandler), cfg.slack)
	defer stop()
	select {
	case c := <-fake.Conns:
		c.SendEvent(t, "e-1", `{"team_id":"T0","api_app_id":"A0","event_id":"Ev1","event":{"type":"app_mention"}}`)
		if id := c.Ack(10 * time.Second); id != "e-1" {
			t.Errorf("ack %q, 기대값 e-1", id)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("프록시를 거쳐 연결하지 않음")
	}
	if got, want := []string{<-requests, <-requests}, []string{"CONNECT slack.com:443", "CONNECT wss-primary.slack.com:443"}; !slices.Equal(got, want) {
		t.Errorf("프록시가 받은 요청 %q, 기대값 %q", got, want)
	}
}

// Slack이 정한 WebSocket 호스트가 EGRESS_ALLOW에 없으면 프록시에 보내지 않고 호스트만 로그에 남긴다.
func TestSlack_RefusesWebSocketHostOutsideAllowlist(t *testing.T) {
	setConfig(t)
	requests := proxySlack(t, slacktest.New(t))
	t.Setenv(slackTokenFiles, secretPath(t, slacktest.Token))
	t.Setenv("EGRESS_ALLOW", "slack.com")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	reader, writer := io.Pipe()
	stop := startSlack(t.Context(), stored{}, slog.New(slog.NewTextHandler(writer, nil)), cfg.slack)
	line, err := bufio.NewReader(reader).ReadString('\n')
	_ = reader.Close() // 뒤에 오는 로그가 막혀 stop이 멈추지 않게 한다
	stop()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(line, netout.ErrNotAllowed.Error()+": https://wss-primary.slack.com") || strings.Contains(line, slacktest.Ticket) {
		t.Errorf("로그 %s", line)
	}
	for len(requests) > 0 {
		if got := <-requests; got != "CONNECT slack.com:443" {
			t.Errorf("프록시가 받은 요청 %q", got)
		}
	}
}
