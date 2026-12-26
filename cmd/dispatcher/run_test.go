package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bot-loop/bot-runtime/codec"
	"github.com/bot-loop/bot-runtime/dispatch"
	"github.com/bot-loop/bot-runtime/schedule"
)

// 키 파일이나 Temporal 주소가 없으면 평문이나 기본 네임스페이스로 이어지지 않고 끝난다.
func TestRunCommand_RequiresTemporal(t *testing.T) {
	bots, settings := files(t)
	keyring := filepath.Join(t.TempDir(), "keyring.json")
	write(t, keyring, keyringJSON)
	t.Setenv(metricsAddress, "127.0.0.1:0")
	for _, c := range []struct{ keyring, address, namespace, serverName, want string }{
		{"", "127.0.0.1:1", "bots", "", "키 파일"},
		{keyring, "", "bots", "", "TEMPORAL_ADDRESS"},
		{keyring, "127.0.0.1:1", "", "", "TEMPORAL_NAMESPACE"},
		{keyring, "127.0.0.1:1", "bots", "temporal-frontend", codec.TLSCertEnv},
	} {
		t.Setenv(codec.TLSServerNameEnv, c.serverName)
		t.Setenv("TEMPORAL_CODEC_KEYRING_FILE", c.keyring)
		t.Setenv("TEMPORAL_ADDRESS", c.address)
		t.Setenv("TEMPORAL_NAMESPACE", c.namespace)
		var stderr strings.Builder
		code := run(t.Context(), []string{"run", "-bots", bots, "-settings", settings}, "postgres://127.0.0.1/none", &stderr)
		if code != 1 || !strings.Contains(stderr.String(), c.want) {
			t.Errorf("%+v: 종료 코드 %d, 출력 %q", c, code, stderr.String())
		}
	}

	// 지표 주소를 열지 못하면 지표 없이 돌지 않는다.
	used, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = used.Close() }()
	t.Setenv(codec.TLSServerNameEnv, "")
	t.Setenv("TEMPORAL_CODEC_KEYRING_FILE", keyring)
	t.Setenv("TEMPORAL_ADDRESS", "127.0.0.1:1")
	t.Setenv("TEMPORAL_NAMESPACE", "bots")
	t.Setenv(metricsAddress, used.Addr().String())
	var stderr strings.Builder
	code := run(t.Context(), []string{"run", "-bots", bots, "-settings", settings}, "postgres://127.0.0.1/none", &stderr)
	if code != 1 || !strings.Contains(stderr.String(), metricsAddress) {
		t.Errorf("이미 쓰는 지표 주소: 종료 코드 %d, 출력 %q", code, stderr.String())
	}
}

// fakeSyncer는 Sync를 부를 때마다 색인의 예약 수를 남기고 answers를 차례로 돌려준다.
type fakeSyncer struct {
	t         *testing.T
	mu        sync.Mutex
	schedules []int
	answers   []error
}

func (f *fakeSyncer) Sync(ctx context.Context, x *dispatch.Index) (schedule.Changes, error) {
	if _, ok := ctx.Deadline(); !ok {
		f.t.Error("Sync에 시간 상한이 없음")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.schedules = append(f.schedules, len(x.Schedules()))
	if len(f.answers) == 0 {
		return schedule.Changes{}, nil
	}
	err := f.answers[0]
	f.answers = f.answers[1:]
	return schedule.Changes{Created: []string{"made"}}, err
}

func TestSyncSchedules(t *testing.T) {
	bots, settings := files(t)
	defs, err := dispatch.OpenDefinitions(bots, settings)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var out lockedBuffer
		log := slog.New(slog.NewTextHandler(&out, nil))
		s := &fakeSyncer{t: t, answers: []error{errors.New("서버 멈춤")}}
		done := make(chan struct{})
		go func() { syncSchedules(ctx, s, newDefinitions(defs, log), log); close(done) }()
		expect := func(want ...int) {
			t.Helper()
			synctest.Wait()
			s.mu.Lock()
			defer s.mu.Unlock()
			if !slices.Equal(s.schedules, want) {
				t.Errorf("맞춘 예약 수 %v, 기대값 %v", s.schedules, want)
			}
		}
		expect(1) // 시작하자마자 맞춘다
		for _, want := range []string{"level=ERROR", "서버 멈춤", "created=[made]"} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("로그에 %q가 없음\n%s", want, out.String())
			}
		}
		time.Sleep(syncEvery) // 실패한 뒤에도 이어진다
		expect(1, 1)

		file := filepath.Join(bots, "deploy-verify", "bot.yaml")
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		write(t, file, strings.Replace(string(data), "enabled: true", "enabled: false", 1))
		time.Sleep(syncEvery) // 이벤트가 없어도 바뀐 정의를 읽는다
		expect(1, 1, 0)

		cancel()
		<-done
		if got := strings.Count(out.String(), "level=ERROR"); got != 1 {
			t.Errorf("오류 로그 %d줄\n%s", got, out.String())
		}
	})
}

// 종료하며 끊은 것은 실패로 남기지 않는다.
func TestSyncOnce_QuietOnShutdown(t *testing.T) {
	bots, settings := files(t)
	files, err := dispatch.OpenDefinitions(bots, settings)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var out lockedBuffer
	log := slog.New(slog.NewTextHandler(&out, nil))
	syncOnce(ctx, &fakeSyncer{t: t, answers: []error{context.Canceled}}, newDefinitions(files, log), log)
	if strings.Contains(out.String(), "level=ERROR") {
		t.Error(out.String())
	}
}

// 이벤트 처리와 예약 맞추기가 정의를 함께 읽는다. 잠그지 않으면 -race가 찾는다.
func TestDefinitions_Shared(t *testing.T) {
	bots, settings := files(t)
	files, err := dispatch.OpenDefinitions(bots, settings)
	if err != nil {
		t.Fatal(err)
	}
	defs := newDefinitions(files, slog.New(slog.DiscardHandler))
	defs.reloaded = time.Time{}
	var both sync.WaitGroup
	for range 2 {
		both.Go(func() {
			if len(defs.current().Schedules()) != 1 {
				t.Error("예약이 있는 색인이 아님")
			}
		})
	}
	both.Wait()
}
