// reconcile-expect는 봇 정의에서 일일 대사의 기대 목록을 만들고, -check면 그 목록으로 하루를 대사한다.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"
	_ "time/tzdata" // 시간대 DB가 없는 이미지에서도 예약 횟수를 센다

	"github.com/jackc/pgx/v5/pgxpool"
	"go.temporal.io/sdk/client"

	"github.com/bot-loop/bot-record/langfuse"
	"github.com/bot-loop/bot-record/reconcile"

	"github.com/bot-loop/bot-runtime/botdef"
	"github.com/bot-loop/bot-runtime/codec"
	"github.com/bot-loop/bot-runtime/gateway/daily"
	"github.com/bot-loop/bot-runtime/runrecord/tally"
)

const usage = `사용법:
  reconcile-expect -bots <정의 디렉터리들의 상위 디렉터리> [-day <YYYY-MM-DD>] [-check]

기대 목록을 JSON으로 출력한다. day는 UTC 날짜이고 비우면 어제다.
-check는 관문이 받은 수와 Temporal의 실행 수를 Langfuse의 trace 수와 맞춰 본다. 필요한 환경 변수:
  DATABASE_URL, TEMPORAL_ADDRESS, TEMPORAL_NAMESPACE, TEMPORAL_CODEC_KEYRING_FILE,
  LANGFUSE_BASE_URL, LANGFUSE_PUBLIC_KEY, LANGFUSE_SECRET_KEY
Temporal이 mTLS면 TEMPORAL_TLS_* 넷도 필요하다(README.md 「Temporal 접속」).
`

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Getenv, time.Now(), os.Stdout, os.Stderr))
}

// run의 종료 코드: 0 성공, 1 대사에서 문제를 찾았거나 실패함, 2 잘못된 사용.
func run(ctx context.Context, args []string, getenv func(string) string, now time.Time, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("reconcile-expect", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	bots := flags.String("bots", "", "")
	label := flags.String("day", now.UTC().AddDate(0, 0, -1).Format(time.DateOnly), "")
	check := flags.Bool("check", false, "")
	if flags.Parse(args) != nil || flags.NArg() > 0 || *bots == "" {
		_, _ = io.WriteString(stderr, usage)
		return 2
	}
	day, err := reconcile.ParseDay(*label)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}
	expect, err := expectations(*bots, day)
	if err == nil && *check {
		err = checkDay(ctx, getenv, day, expect, stdout)
	} else if err == nil {
		err = json.NewEncoder(stdout).Encode(expect)
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "reconcile-expect:", err)
		return 1
	}
	return 0
}

// expectations는 검사에 걸린 정의가 하나라도 있으면 오류다. 빠진 봇은 대사에서 모르는 봇이 된다.
func expectations(bots string, day reconcile.Day) ([]reconcile.Expectation, error) {
	defs, invalid, err := botdef.Lint(bots)
	if err != nil {
		return nil, err
	}
	if len(invalid) > 0 {
		errs := make([]error, len(invalid))
		for i, e := range invalid {
			errs[i] = e
		}
		return nil, errors.Join(errs...)
	}
	return tally.Expect(defs, day)
}

func checkDay(ctx context.Context, getenv func(string) string, day reconcile.Day, expect []reconcile.Expectation, stdout io.Writer) error {
	names := []string{"DATABASE_URL", "TEMPORAL_ADDRESS", "TEMPORAL_NAMESPACE", codec.KeyringFileEnv,
		"LANGFUSE_BASE_URL", "LANGFUSE_PUBLIC_KEY", "LANGFUSE_SECRET_KEY"}
	values := map[string]string{}
	var missing []error
	for _, name := range names {
		if values[name] = getenv(name); values[name] == "" {
			missing = append(missing, fmt.Errorf("환경 변수 %s가 없음", name))
		}
	}
	if err := errors.Join(missing...); err != nil {
		return err
	}
	payloads, err := codec.Load(values[codec.KeyringFileEnv])
	if err != nil {
		return err
	}
	temporal, err := payloads.Dial(ctx, getenv, client.Options{HostPort: values["TEMPORAL_ADDRESS"], Namespace: values["TEMPORAL_NAMESPACE"]})
	if err != nil {
		return err
	}
	defer temporal.Close()
	pool, err := pgxpool.New(ctx, values["DATABASE_URL"])
	if err != nil {
		return err
	}
	defer pool.Close()

	report, errs := reconcile.Collect(ctx, day, expect,
		tally.Calls{daily.Calls{DB: pool}, tally.Runs{Temporal: temporal}},
		reconcile.LangfuseTraces{Client: &langfuse.Client{
			BaseURL: values["LANGFUSE_BASE_URL"], PublicKey: values["LANGFUSE_PUBLIC_KEY"], SecretKey: values["LANGFUSE_SECRET_KEY"],
		}})
	if err := errors.Join(errs...); err != nil {
		return err
	}
	for _, p := range report.Problems {
		if _, err := fmt.Fprintf(stdout, "%s bot=%s calls=%d traces=%d %s\n", p.Kind, p.Bot, p.Calls, p.Traces, p.Detail); err != nil {
			return err
		}
	}
	if !report.OK() {
		return fmt.Errorf("%s 대사에서 문제 %d건", day.Label, len(report.Problems))
	}
	_, err = fmt.Fprintf(stdout, "%s 대사 불일치 0건\n", day.Label)
	return err
}
