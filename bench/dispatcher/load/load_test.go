package load

import (
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bot-loop/bot-runtime/bench/dispatcher/server"
)

// 테스트 실행 파일을 서버 명령으로 다시 띄운다. 모드는 첫 인자다.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && strings.HasPrefix(os.Args[1], "serve-") {
		serveHelper(os.Args[1], os.Args[2:])
		return
	}
	os.Exit(m.Run())
}

func serveHelper(mode string, args []string) {
	fs := flag.NewFlagSet(mode, flag.ExitOnError)
	limit := fs.Int("limit", 0, "")
	queue := fs.Int("queue", 0, "")
	fs.Bool("exit-on-stdin-eof", false, "")
	_ = fs.Parse(args) // ExitOnError
	if mode == "serve-limit1" {
		*limit = 1
	}
	d, err := server.New(server.Config{Limit: *limit, Queue: *queue, Work: time.Hour})
	if err != nil {
		panic(err)
	}
	h := d.Handler()
	if mode == "serve-fail" {
		inner := h
		h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/events" {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			inner.ServeHTTP(w, r)
		})
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	fmt.Println(ln.Addr().(*net.TCPAddr).Port)
	go func() { panic(http.Serve(ln, h)) }()
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		panic(err)
	}
}

func measure(t *testing.T, mode string, queue int, conc []int) map[string]Result {
	t.Helper()
	got := map[string]Result{}
	err := Measure(Config{
		ServerCmd: []string{os.Args[0], mode}, Host: "127.0.0.1", Impl: "go", Run: 2,
		Conns: 4, Dur: 500 * time.Millisecond, Conc: conc, Queue: queue,
	}, func(r Result) error {
		got[r.Phase] = r
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(conc)+2 {
		t.Fatalf("단계 %d개: %v", len(got), got)
	}
	for phase, r := range got {
		if r.Fails == nil || r.Rejected == nil || r.RSSKB <= 0 || r.Run != 2 {
			t.Fatalf("%s: %+v", phase, r)
		}
	}
	return got
}

func TestMeasure(t *testing.T) {
	got := measure(t, "serve-ok", 1_000_000, []int{50})
	c, l := got["conc50"], got["load"]
	if *c.Fails != 0 || *c.Rejected != 0 || c.PeakInflight != 50 {
		t.Fatalf("conc: fails=%d rejected=%d %+v", *c.Fails, *c.Rejected, c)
	}
	if *l.Fails != 0 || *l.Rejected != 0 || l.Acks == 0 || l.Dups == 0 || l.P99Ms <= 0 {
		t.Fatalf("load: fails=%d rejected=%d %+v", *l.Fails, *l.Rejected, l)
	}
}

// 상한 1, 큐 1이면 실행 1, 상한 대기 1, 큐 1 밖의 작업은 거절된다.
func TestMeasureReportsRejected(t *testing.T) {
	c := Config{ServerCmd: []string{os.Args[0], "serve-limit1"}, Host: "127.0.0.1", Impl: "go", Conns: 4, Dur: 500 * time.Millisecond, Queue: 1}
	for _, phase := range []func() (Result, error){
		func() (Result, error) { return concurrent(c, 20) },
		func() (Result, error) { return sustained(c) },
	} {
		r, err := phase()
		if err != nil {
			t.Fatal(err)
		}
		if *r.Rejected == 0 || *r.Fails != 0 {
			t.Fatalf("%s: rejected=%d fails=%d", r.Phase, *r.Rejected, *r.Fails)
		}
	}
}

func TestMeasureReportsFails(t *testing.T) {
	got := measure(t, "serve-fail", 10, []int{20})
	if f := *got["conc20"].Fails; f != 20 {
		t.Fatalf("conc fails = %d", f)
	}
	if r := got["load"]; *r.Fails == 0 || r.Acks != 0 {
		t.Fatalf("load fails=%d acks=%d", *r.Fails, r.Acks)
	}
}

func TestMeasureErrors(t *testing.T) {
	ok := Config{ServerCmd: []string{os.Args[0], "serve-ok"}, Host: "127.0.0.1", Impl: "go", Conns: 1, Dur: time.Millisecond, Queue: 1}
	for name, change := range map[string]func(*Config){
		"서버 명령 없음":  func(c *Config) { c.ServerCmd = nil },
		"모르는 impl":  func(c *Config) { c.Impl = "zig" },
		"서버가 뜨지 않음": func(c *Config) { c.Queue = 0 },
	} {
		c := ok
		change(&c)
		if err := Measure(c, func(Result) error { return nil }); err == nil {
			t.Errorf("%s: 오류 없음", name)
		}
	}
}
