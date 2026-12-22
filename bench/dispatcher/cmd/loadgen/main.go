// loadgen은 스파이크 한 회차를 재서 JSON Lines로 찍고, -summarize면 결과 파일을 표로 만든다.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/bot-loop/bot-runtime/bench/dispatcher/load"
)

func main() {
	serverCmd := flag.String("server-cmd", "", `서버 명령(공백으로 나눔). 다른 기계면 "ssh <host> <path> -listen <ip>:<port>"`)
	host := flag.String("target-host", "127.0.0.1", "부하를 보낼 서버 주소")
	impl := flag.String("impl", "", "go 또는 rust")
	run := flag.Int("run", 1, "회차")
	conns := flag.Int("conns", 64, "부하 연결 수")
	dur := flag.Duration("dur", 10*time.Second, "부하 시간")
	summarize := flag.String("summarize", "", "결과 파일(JSON Lines)을 표로 출력")
	flag.Parse()
	if *summarize != "" {
		if err := table(*summarize); err != nil {
			log.Fatal(err)
		}
		return
	}
	enc := json.NewEncoder(os.Stdout)
	err := load.Measure(load.Config{
		ServerCmd: strings.Fields(*serverCmd), Host: *host, Impl: *impl, Run: *run,
		Conns: *conns, Dur: *dur, Conc: []int{1000, 10000}, Queue: 2000000,
	}, func(r load.Result) error { return enc.Encode(r) })
	if err != nil {
		log.Fatal(err)
	}
}

func table(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }() // 읽기 전용
	out, err := load.Table(f)
	if err != nil {
		return err
	}
	_, err = fmt.Print(out)
	return err
}
