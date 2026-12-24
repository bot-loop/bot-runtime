// probe는 배포한 스택에 예제 이벤트 1건을 보내고 그 실행의 기록이 Langfuse에 남는지 확인한다.
// bot-deploy의 kind와 Compose 스모크가 이미지로 실행한다. 설정은 docs/design/tasks/rt-record.md 「스모크 확인 이미지」.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/bot-loop/bot-record/langfuse"
	"github.com/bot-loop/bot-record/reconcile"

	"github.com/bot-loop/bot-runtime/gateway"
)

const (
	defaultTimeout = 2 * time.Minute
	pollEvery      = 2 * time.Second
	clockSkew      = time.Hour // 스모크 호스트와 Temporal 서버의 시계 차이로 빠뜨리지 않는 여유
)

func main() {
	if err := run(context.Background(), os.Getenv, os.Stdout); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "probe:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, getenv func(string) string, stdout io.Writer) error {
	values := map[string]string{}
	var errs []error
	for _, name := range []string{"PROBE_GATEWAY_URL", "PROBE_GITHUB_SECRET_FILE", "PROBE_REPOSITORY", "PROBE_BOT",
		"LANGFUSE_BASE_URL", "LANGFUSE_PUBLIC_KEY", "LANGFUSE_SECRET_KEY"} {
		if values[name] = getenv(name); values[name] == "" {
			errs = append(errs, fmt.Errorf("환경 변수 %s가 없음", name))
		}
	}
	timeout := defaultTimeout
	if text := getenv("PROBE_TIMEOUT"); text != "" {
		var err error
		if timeout, err = time.ParseDuration(text); err != nil || timeout <= 0 {
			errs = append(errs, fmt.Errorf("PROBE_TIMEOUT은 0보다 큰 시간이어야 함: %q", text))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	secret, err := os.ReadFile(values["PROBE_GITHUB_SECRET_FILE"])
	if err != nil {
		return err
	}
	bot := values["PROBE_BOT"]
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	now := time.Now()
	window := reconcile.Day{Label: "probe", Start: now.Add(-clockSkew), End: now.Add(timeout + clockSkew)}
	traces := reconcile.LangfuseTraces{Client: &langfuse.Client{
		BaseURL: values["LANGFUSE_BASE_URL"], PublicKey: values["LANGFUSE_PUBLIC_KEY"], SecretKey: values["LANGFUSE_SECRET_KEY"],
	}}
	before, err := traces.CountTraces(ctx, window)
	if err != nil {
		return err
	}
	delivery := "probe-" + rand.Text()
	if err := send(ctx, values["PROBE_GATEWAY_URL"], bytes.TrimSpace(secret), values["PROBE_REPOSITORY"], delivery); err != nil {
		return err
	}
	for {
		after, err := traces.CountTraces(ctx, window)
		if err == nil {
			switch added := after[bot] - before[bot]; {
			case added == 1:
				_, err := fmt.Fprintf(stdout, "%s의 실행 기록 1건 확인. delivery %s\n", bot, delivery)
				return err
			case added > 1:
				return fmt.Errorf("이벤트 1건에 %s의 기록이 %d건 늘어남. delivery %s", bot, added, delivery)
			}
		}
		select {
		case <-ctx.Done():
			return errors.Join(fmt.Errorf("%s 안에 %s의 실행 기록이 남지 않음. delivery %s", timeout, bot, delivery), err)
		case <-time.After(pollEvery):
		}
	}
}

// send는 서명한 pull_request.opened 이벤트를 관문에 보낸다.
func send(ctx context.Context, address string, secret []byte, repository, delivery string) error {
	owner, _, _ := strings.Cut(repository, "/")
	body := fmt.Appendf(nil, `{"action":"opened","sender":{"login":"probe","type":"User"},`+
		`"repository":{"full_name":%q,"owner":{"login":%q}},`+
		`"pull_request":{"number":1,"changed_files":3,"additions":120,"deletions":4,"user":{"type":"User"}}}`, repository, owner)
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(address, "/")+"/webhooks/github", bytes.NewReader(body))
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-GitHub-Event", "pull_request")
	r.Header.Set("X-GitHub-Delivery", delivery)
	r.Header.Set("X-Hub-Signature-256", gateway.Sign(secret, body))
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
	if err != nil {
		return err
	}
	if text := strings.TrimSpace(string(answer)); resp.StatusCode != http.StatusAccepted || text != "stored" {
		return fmt.Errorf("관문이 이벤트를 저장하지 않음: %s %q", resp.Status, text)
	}
	return nil
}
