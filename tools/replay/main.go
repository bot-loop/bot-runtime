// replay는 GitHub의 전송 기록에서 받아 둔 delivery를 다시 서명해 로컬 관문으로 보낸다.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/bot-loop/bot-runtime/gateway"
)

const usage = `사용법: replay -secret-file <파일> [-url <주소>] <delivery.json>...
delivery.json은 gh api repos/<소유자>/<저장소>/hooks/<웹훅 id>/deliveries/<delivery id>의 출력
`

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}

// run의 종료 코드: 0 모두 2xx, 1 파일이나 전송 실패, 2 잘못된 사용.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("replay", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {
		_, _ = io.WriteString(stderr, usage)
		flags.PrintDefaults()
	}
	target := flags.String("url", "http://127.0.0.1:8080/webhooks/github", "관문 주소")
	secretFile := flags.String("secret-file", "", "관문의 GATEWAY_GITHUB_SECRET_FILE과 같은 파일")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *secretFile == "" || flags.NArg() == 0 {
		flags.Usage()
		return 2
	}
	secret, err := os.ReadFile(*secretFile)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	code := 0
	for _, path := range flags.Args() {
		reply, err := replay(ctx, *target, bytes.TrimSpace(secret), path)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", path, err)
			code = 1
			continue
		}
		_, _ = fmt.Fprintf(stdout, "%s: %s\n", path, reply)
	}
	return code
}

// delivery는 전송 기록 API 응답에서 재생에 쓰는 부분이다.
type delivery struct {
	Request struct {
		Headers map[string]string `json:"headers"`
		Payload json.RawMessage   `json:"payload"`
	} `json:"request"`
}

func replay(ctx context.Context, target string, secret []byte, path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var d delivery
	if err := json.Unmarshal(data, &d); err != nil {
		return "", err
	}
	if len(d.Request.Headers) == 0 || len(d.Request.Payload) == 0 {
		return "", errors.New("request.headers나 request.payload가 없음")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(d.Request.Payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	for _, name := range []string{"X-GitHub-Event", "X-GitHub-Delivery"} {
		req.Header.Set(name, d.Request.Headers[name])
	}
	// 기록의 payload는 공백과 이스케이프가 원문과 달라 기록된 서명을 쓸 수 없다.
	req.Header.Set("X-Hub-Signature-256", gateway.Sign(secret, d.Request.Payload))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close() //nolint:errcheck // 읽기 전용
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
	if err != nil {
		return "", err
	}
	reply := fmt.Sprintf("%s %s", resp.Status, bytes.TrimSpace(body))
	if resp.StatusCode/100 != 2 {
		return "", errors.New(reply)
	}
	return reply, nil
}
