// Package server는 최소 디스패처 스파이크의 Go 구현이다.
// HTTP로 이벤트를 받아 즉시 200을 돌려주고, 봇 정의 300개로 라우팅해 메모리 큐에 넣은 뒤
// 동시 실행 상한 안에서 가짜 작업(sleep)을 처리한다.
package server

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Stats는 /stats 응답이다. Rust 구현도 같은 JSON 키를 낸다.
type Stats struct {
	Inflight int64 `json:"inflight"`
	Done     int64 `json:"done"`
	Accepted int64 `json:"accepted"`
	Dups     int64 `json:"dups"`
	Rejected int64 `json:"rejected"`
	Queued   int64 `json:"queued"`
	CPUUs    int64 `json:"cpu_us"`
	RSSKB    int64 `json:"rss_kb"`
	CPUs     int64 `json:"cpus"`
	// GoMemLimit은 GOMEMLIMIT 바이트 값이다. 설정하지 않았거나 Go가 아니면 0.
	GoMemLimit int64 `json:"gomemlimit"`
}

// Config는 디스패처 실행 조건이다.
type Config struct {
	Limit int           // 동시 실행 상한
	Queue int           // 큐 용량
	Work  time.Duration // 가짜 작업 시간
}

type event struct {
	ID      string `json:"id"`
	Source  string `json:"source"`
	Type    string `json:"type"`
	Channel string `json:"channel"`
}

type bot struct{ budget atomic.Int64 }

// Dispatcher는 큐 하나와 봇 300개 라우팅 표를 가진다.
type Dispatcher struct {
	routes   map[string][]*bot
	queue    *jobQueue
	work     time.Duration
	seenMu   sync.Mutex
	seen     map[string]struct{}
	inflight atomic.Int64
	done     atomic.Int64
	accepted atomic.Int64
	dups     atomic.Int64
	rejected atomic.Int64
}

// New는 라우팅 표를 만들고 큐를 비우는 고루틴을 시작한다.
func New(c Config) (*Dispatcher, error) {
	if c.Limit < 1 || c.Queue < 1 || c.Work < 0 {
		return nil, fmt.Errorf("잘못된 조건: limit=%d queue=%d work=%s", c.Limit, c.Queue, c.Work)
	}
	d := &Dispatcher{routes: buildRoutes(), queue: newQueue(c.Queue), work: c.Work, seen: map[string]struct{}{}}
	go d.dispatch(c.Limit)
	return d, nil
}

// Handler는 POST /events와 GET /stats를 처리한다.
func (d *Dispatcher) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /events", d.handle)
	mux.HandleFunc("GET /stats", d.stats)
	return mux
}

func buildRoutes() map[string][]*bot {
	routes := map[string][]*bot{}
	for _, s := range []string{"slack", "github", "jira"} {
		for t := range 10 {
			for c := range 10 {
				b := &bot{}
				b.budget.Store(1 << 40)
				key := fmt.Sprintf("%s|t%d|c%d", s, t, c)
				routes[key] = append(routes[key], b)
			}
		}
	}
	return routes
}

func (d *Dispatcher) handle(w http.ResponseWriter, r *http.Request) {
	var ev event
	if err := json.NewDecoder(r.Body).Decode(&ev); err != nil || ev.ID == "" {
		http.Error(w, "bad event", http.StatusBadRequest)
		return
	}
	d.seenMu.Lock()
	_, dup := d.seen[ev.ID]
	if !dup {
		d.seen[ev.ID] = struct{}{}
	}
	d.seenMu.Unlock()
	if dup {
		d.dups.Add(1)
		w.WriteHeader(http.StatusOK)
		return
	}
	for _, b := range d.routes[ev.Source+"|"+ev.Type+"|"+ev.Channel] {
		if d.queue.tryPush(b) {
			d.accepted.Add(1)
		} else {
			d.rejected.Add(1)
		}
	}
	w.WriteHeader(http.StatusOK)
}

func (d *Dispatcher) dispatch(limit int) {
	sem := make(chan struct{}, limit)
	for {
		b := d.queue.pop()
		sem <- struct{}{}
		if b.budget.Add(-1) < 0 {
			<-sem
			continue
		}
		d.inflight.Add(1)
		go func() {
			time.Sleep(d.work)
			d.inflight.Add(-1)
			d.done.Add(1)
			<-sem
		}()
	}
}

func (d *Dispatcher) stats(w http.ResponseWriter, _ *http.Request) {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	rss, err := rssKB()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	memLimit := debug.SetMemoryLimit(-1) // 음수는 현재 값만 읽는다
	if memLimit == math.MaxInt64 {
		memLimit = 0
	}
	w.Header().Set("Content-Type", "application/json")
	// 쓰기 실패는 연결이 끊긴 것이고 부하 도구가 읽기 오류로 받는다.
	_ = json.NewEncoder(w).Encode(Stats{
		Inflight: d.inflight.Load(), Done: d.done.Load(), Accepted: d.accepted.Load(),
		Dups: d.dups.Load(), Rejected: d.rejected.Load(), Queued: int64(d.queue.len()),
		CPUUs: time.Duration(ru.Utime.Nano() + ru.Stime.Nano()).Microseconds(),
		RSSKB: rss, CPUs: int64(runtime.NumCPU()), GoMemLimit: memLimit,
	})
}

// jobQueue는 필요할 때 늘어나는 상한 있는 FIFO다. tokio mpsc처럼 용량만큼 미리 잡지 않는다.
type jobQueue struct {
	mu    sync.Mutex
	items []*bot
	head  int
	cap   int
	ready chan struct{}
}

func newQueue(capacity int) *jobQueue {
	return &jobQueue{cap: capacity, ready: make(chan struct{}, 1)}
}

func (q *jobQueue) tryPush(b *bot) bool {
	q.mu.Lock()
	if len(q.items)-q.head >= q.cap {
		q.mu.Unlock()
		return false
	}
	q.items = append(q.items, b)
	q.mu.Unlock()
	select {
	case q.ready <- struct{}{}:
	default:
	}
	return true
}

func (q *jobQueue) pop() *bot {
	for {
		q.mu.Lock()
		if q.head < len(q.items) {
			b := q.items[q.head]
			q.items[q.head] = nil
			q.head++
			if q.head > 4096 && q.head*2 > len(q.items) {
				q.items = append([]*bot(nil), q.items[q.head:]...)
				q.head = 0
			}
			q.mu.Unlock()
			return b
		}
		q.mu.Unlock()
		<-q.ready
	}
}

func (q *jobQueue) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items) - q.head
}
