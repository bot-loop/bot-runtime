// Package load는 스파이크의 부하·측정 도구다. 서버 명령(로컬 실행 파일 또는 ssh)을 단계마다
// 새로 띄우고, RSS와 CPU 시간은 서버의 /stats에서 읽는다.
package load

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bot-loop/bot-runtime/bench/dispatcher/server"
)

// Config는 한 회차의 측정 조건이다.
type Config struct {
	ServerCmd []string // 서버 명령. 뒤에 -limit 등의 플래그를 붙인다
	Host      string   // 부하를 보낼 서버 주소
	Impl      string   // go 또는 rust
	Run       int
	Conns     int
	Dur       time.Duration // 부하 시간
	Conc      []int         // 동시 작업 단계
	Queue     int
}

// Result는 한 단계의 측정 결과다. 실패·거절 건수는 0이어도 항상 남긴다.
type Result struct {
	Impl         string  `json:"impl"`
	Run          int     `json:"run"`
	Phase        string  `json:"phase"`
	GoMemLimit   int64   `json:"gomemlimit"`
	ServerCPUs   int64   `json:"server_cpus"`
	Fails        *int64  `json:"fails"`    // 응답이 없거나 200이 아닌 요청
	Rejected     *int64  `json:"rejected"` // 서버 큐가 가득 차 버린 작업
	RSSKB        int64   `json:"rss_kb"`   // idle은 현재 값, 나머지는 표본 최댓값
	PeakInflight int64   `json:"peak_inflight,omitempty"`
	CPUMs        float64 `json:"cpu_ms,omitempty"`
	Conns        int     `json:"conns,omitempty"`
	Acks         int     `json:"acks,omitempty"`
	AckPerS      float64 `json:"ack_per_s,omitempty"`
	P50Ms        float64 `json:"p50_ms,omitempty"`
	P99Ms        float64 `json:"p99_ms,omitempty"`
	MaxMs        float64 `json:"max_ms,omitempty"`
	CPUCores     float64 `json:"cpu_cores,omitempty"`
	JobsDone     int64   `json:"jobs_done,omitempty"`
	JobsQueued   int64   `json:"jobs_queued,omitempty"`
	Dups         int64   `json:"dups,omitempty"`
}

// Measure는 idle, conc<n>, load 단계를 차례로 재고 단계마다 emit을 부른다.
func Measure(c Config, emit func(Result) error) error {
	if len(c.ServerCmd) == 0 || c.Conns < 1 || c.Dur <= 0 {
		return errors.New("server-cmd, conns, dur가 필요")
	}
	if c.Impl != "go" && c.Impl != "rust" {
		return fmt.Errorf("impl은 go 또는 rust: %q", c.Impl)
	}
	phases := []func() (Result, error){func() (Result, error) { return idle(c) }}
	for _, n := range c.Conc {
		phases = append(phases, func() (Result, error) { return concurrent(c, n) })
	}
	phases = append(phases, func() (Result, error) { return sustained(c) })
	for _, phase := range phases {
		r, err := phase()
		if err != nil {
			return err
		}
		r.Impl, r.Run = c.Impl, c.Run
		if err := emit(r); err != nil {
			return err
		}
	}
	return nil
}

type target struct {
	cmd    *exec.Cmd
	stdin  io.Closer
	base   string
	client *http.Client // /stats 전용
}

func start(c Config, limit int) (*target, error) {
	args := append(slices.Clone(c.ServerCmd[1:]),
		"-limit", strconv.Itoa(limit), "-queue", strconv.Itoa(c.Queue), "-exit-on-stdin-eof")
	cmd := exec.Command(c.ServerCmd[0], args...)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		return nil, errors.Join(fmt.Errorf("서버 포트 읽기: %w", err), cmd.Process.Kill(), cmd.Wait())
	}
	return &target{
		cmd: cmd, stdin: stdin, client: client(1),
		base: "http://" + net.JoinHostPort(c.Host, strings.TrimSpace(line)),
	}, nil
}

// stop은 표준 입력을 닫아 서버를 끝낸다. ssh 너머의 서버도 같은 방식으로 끝난다.
func (t *target) stop() error {
	t.client.CloseIdleConnections()
	if err := t.stdin.Close(); err != nil {
		return err
	}
	kill := time.AfterFunc(10*time.Second, func() { _ = t.cmd.Process.Kill() }) // 실패하면 Wait가 끝나지 않아 드러난다
	defer kill.Stop()
	if err := t.cmd.Wait(); err != nil {
		return fmt.Errorf("서버 종료: %w", err)
	}
	return nil
}

func (t *target) stats() (st server.Stats, err error) {
	resp, err := t.client.Get(t.base + "/stats")
	if err != nil {
		return st, err
	}
	defer func() { err = errors.Join(err, resp.Body.Close()) }()
	if resp.StatusCode != http.StatusOK {
		return st, fmt.Errorf("/stats 응답 %s", resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return st, fmt.Errorf("/stats 해석: %w", err)
	}
	if st.RSSKB <= 0 {
		return st, errors.New("/stats에 rss_kb 없음")
	}
	return st, nil
}

// with는 서버를 띄워 fn을 실행하고 반드시 끝낸다.
func with(c Config, limit int, fn func(*target) (Result, error)) (r Result, err error) {
	t, err := start(c, limit)
	if err != nil {
		return r, err
	}
	defer func() { err = errors.Join(err, t.stop()) }()
	time.Sleep(300 * time.Millisecond)
	return fn(t)
}

func result(phase string, st server.Stats, fails, rejected int64) Result {
	return Result{Phase: phase, GoMemLimit: st.GoMemLimit, ServerCPUs: st.CPUs, Fails: &fails, Rejected: &rejected}
}

func idle(c Config) (Result, error) {
	return with(c, 10000, func(t *target) (Result, error) {
		time.Sleep(700 * time.Millisecond)
		st, err := t.stats()
		if err != nil {
			return Result{}, err
		}
		r := result("idle", st, 0, st.Rejected)
		r.RSSKB = st.RSSKB
		return r, nil
	})
}

// concurrent는 상한 n으로 띄우고 고유 이벤트 n건을 보내 동시 작업 n개 상태의 RSS를 잰다.
func concurrent(c Config, n int) (Result, error) {
	return with(c, n, func(t *target) (Result, error) {
		before, err := t.stats()
		if err != nil {
			return Result{}, err
		}
		hc := client(c.Conns)
		defer hc.CloseIdleConnections()
		var wg sync.WaitGroup
		var next, fails atomic.Int64
		for range c.Conns {
			wg.Go(func() {
				for i := next.Add(1) - 1; i < int64(n); i = next.Add(1) - 1 {
					if _, ok := post(hc, t.base, event(fmt.Sprintf("c-%d", i), i)); !ok {
						fails.Add(1)
					}
				}
			})
		}
		wg.Wait()
		var peakRSS, peakInflight int64
		var after server.Stats
		for deadline := time.Now().Add(1500 * time.Millisecond); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			if after, err = t.stats(); err != nil {
				return Result{}, err
			}
			peakRSS, peakInflight = max(peakRSS, after.RSSKB), max(peakInflight, after.Inflight)
		}
		r := result(fmt.Sprintf("conc%d", n), after, fails.Load(), after.Rejected-before.Rejected)
		r.RSSKB, r.PeakInflight, r.CPUMs = peakRSS, peakInflight, float64(after.CPUUs-before.CPUUs)/1000
		return r, nil
	})
}

// sustained는 연결 Conns개로 Dur 동안 이벤트를 보내 ack 처리량과 지연, CPU, 최대 RSS를 잰다.
func sustained(c Config) (Result, error) {
	return with(c, 10000, func(t *target) (Result, error) {
		before, err := t.stats()
		if err != nil {
			return Result{}, err
		}
		hc := client(c.Conns)
		defer hc.CloseIdleConnections()
		lat := make([][]time.Duration, c.Conns)
		var fails atomic.Int64
		var wg sync.WaitGroup
		t0 := time.Now()
		end := t0.Add(c.Dur)
		for w := range c.Conns {
			wg.Go(func() {
				for i := 0; time.Now().Before(end); i++ {
					d, ok := post(hc, t.base, loadEvent(w, i))
					if !ok {
						fails.Add(1)
						continue
					}
					lat[w] = append(lat[w], d)
				}
			})
		}
		done := make(chan struct{})
		var peak int64
		var sampleErr error
		var sampler sync.WaitGroup
		sampler.Go(func() {
			for {
				select {
				case <-done:
					return
				case <-time.After(200 * time.Millisecond):
					st, err := t.stats()
					if err != nil {
						sampleErr = err
						return
					}
					peak = max(peak, st.RSSKB)
				}
			}
		})
		wg.Wait()
		wall := time.Since(t0)
		close(done)
		sampler.Wait()
		if sampleErr != nil {
			return Result{}, sampleErr
		}
		after, err := t.stats()
		if err != nil {
			return Result{}, err
		}
		all := slices.Concat(lat...)
		slices.Sort(all)
		r := result("load", after, fails.Load(), after.Rejected-before.Rejected)
		r.RSSKB = max(peak, after.RSSKB)
		r.Conns, r.Acks, r.AckPerS = c.Conns, len(all), float64(len(all))/wall.Seconds()
		r.P50Ms, r.P99Ms, r.MaxMs = pct(all, 0.50), pct(all, 0.99), pct(all, 1)
		r.CPUCores = float64(after.CPUUs-before.CPUUs) / 1e6 / wall.Seconds()
		r.JobsDone, r.JobsQueued, r.Dups = after.Done-before.Done, after.Queued, after.Dups-before.Dups
		return r, nil
	})
}

func client(conns int) *http.Client {
	return &http.Client{Transport: &http.Transport{MaxIdleConns: conns, MaxIdleConnsPerHost: conns, MaxConnsPerHost: conns, DisableCompression: true}, Timeout: 10 * time.Second}
}

// event는 n에 따라 출처·종류·방이 정해지는 이벤트 본문이다.
func event(id string, n int64) []byte {
	src := []string{"slack", "github", "jira"}[n%3]
	return fmt.Appendf(nil, `{"id":%q,"source":%q,"type":"t%d","channel":"c%d"}`, id, src, (n/3)%10, (n/30)%10)
}

// loadEvent는 10건 중 1건을 직전 ID로 다시 보낸다(중복 제거 경로).
func loadEvent(w, i int) []byte {
	seq := i
	if i%10 == 9 {
		seq = i - 1
	}
	return event(fmt.Sprintf("%d-%d", w, seq), int64(w)*1000003+int64(i))
}

// post는 200을 받았는지와 걸린 시간을 돌려준다. false는 실패 건수로 센다.
func post(c *http.Client, base string, b []byte) (time.Duration, bool) {
	t := time.Now()
	resp, err := c.Post(base+"/events", "application/json", bytes.NewReader(b))
	if err != nil {
		return 0, false
	}
	_, err = io.Copy(io.Discard, resp.Body)
	if errors.Join(err, resp.Body.Close()) != nil {
		return 0, false
	}
	return time.Since(t), resp.StatusCode == http.StatusOK
}

func pct(sorted []time.Duration, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	return float64(sorted[int(float64(len(sorted)-1)*p)].Microseconds()) / 1000
}
