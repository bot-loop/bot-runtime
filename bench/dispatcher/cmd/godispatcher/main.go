// godispatcher는 스파이크 서버를 띄우고 첫 줄에 수신 포트를 찍는다.
package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/bot-loop/bot-runtime/bench/dispatcher/server"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:0", "수신 주소. 부하 도구가 다른 기계면 사설 IP를 적는다")
	limit := flag.Int("limit", 10000, "동시 실행 상한")
	queue := flag.Int("queue", 2000000, "큐 용량")
	workMS := flag.Int("work-ms", 2000, "가짜 작업 시간(ms)")
	exitOnEOF := flag.Bool("exit-on-stdin-eof", false, "표준 입력이 닫히면 종료(부하 도구가 씀)")
	flag.Parse()
	d, err := server.New(server.Config{Limit: *limit, Queue: *queue, Work: time.Duration(*workMS) * time.Millisecond})
	if err != nil {
		log.Fatal(err)
	}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(ln.Addr().(*net.TCPAddr).Port)
	if *exitOnEOF {
		go func() {
			if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
				log.Fatal(err)
			}
			os.Exit(0)
		}()
	}
	log.Fatal(http.Serve(ln, d.Handler()))
}
