package main

import (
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
	if c, err = loadConfig(); err != nil {
		t.Fatal(err)
	}
	if len(c.slack) != 2 || c.slack[0].file != chat || c.slack[1].file != notify {
		t.Errorf("Slack 앱 설정 %+v", c.slack)
	}
}

func TestLoadConfig_RejectsSlack(t *testing.T) {
	good := secretPath(t, slacktest.Token)
	for _, c := range []struct{ name, files, proxy, want string }{
		{"없는 파일", good + ",testdata/none", "", slackTokenFiles},
		{"빈 파일", secretPath(t, "\n"), "", slackTokenFiles},
		{"봇 토큰", secretPath(t, "xoxb-1-secrettoken"), "", slackTokenFiles},
		{"스킴 없는 프록시", good, "proxy:3128", "HTTPS_PROXY"},
		{"TLS 프록시", good, "https://proxy:3128", "HTTPS_PROXY"},
	} {
		t.Run(c.name, func(t *testing.T) {
			setConfig(t)
			t.Setenv(slackTokenFiles, c.files)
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

// 주소 발급과 WebSocket 모두 HTTPS_PROXY의 CONNECT를 거친다.
func TestProxiedClient_SocketMode(t *testing.T) {
	fake := slacktest.New(t)
	origin := httptest.NewTLSServer(fake.Handler)
	defer origin.Close()
	hosts := make(chan string, 8)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hosts <- r.Method + " " + r.Host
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
	defer proxy.Close()
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	client, err := proxiedClient()
	if err != nil {
		t.Fatal(err)
	}
	tls := origin.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	tls.ServerName = "example.com" // httptest 인증서의 이름
	client.Transport.(*http.Transport).TLSClientConfig = tls
	app, err := slack.New([]byte(slacktest.Token), client)
	if err != nil {
		t.Fatal(err)
	}
	stop := startSlack(t.Context(), stored{}, slog.New(slog.DiscardHandler), []slackApp{{app, "chat"}})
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
	if got, want := []string{<-hosts, <-hosts}, []string{"CONNECT slack.com:443", "CONNECT wss-primary.slack.com:443"}; !slices.Equal(got, want) {
		t.Errorf("프록시가 받은 요청 %q, 기대값 %q", got, want)
	}
}
