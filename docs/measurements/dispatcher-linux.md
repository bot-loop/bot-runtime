# 디스패처 스파이크 Linux 재측정 (#42)

- 상태: 측정 전. 도구만 있고 Linux 두 대에서 돌린 결과 없음
- 목적: [ADR-0001](../decisions/0001-언어-선택.md) 측정 표는 맥 한 대에서 부하 도구와 서버가 CPU를 나눠 쓴 값. 두 기계로 나눠 다시 잼
- 코드: `bench/dispatcher/`(Go `server/`, Rust `rust/`, 부하 도구 `load/`)

## 조건

- 기계: 사내 클러스터 노드와 같은 사양의 Linux 두 대(서버, 부하 도구). 측정할 때 CPU, 메모리, 커널, 두 기계 사이 네트워크를 여기에 적음
- 버전: Go, Rust 버전과 커밋 해시를 적음
- 세 경우 각 3회: Go 기본 GC, Go `GOMEMLIMIT`, Rust
- `GOMEMLIMIT` 값: 측정하는 사람이 정해 적음
- 단계: 유휴, 동시 작업 1,000, 동시 작업 10,000, 연결 64개 10초 부하. 단계마다 서버를 새로 띄움

## 실행

서버 기계에 실행 파일을 둠

```sh
CGO_ENABLED=0 GOOS=linux go build -o go-dispatcher ./bench/dispatcher/cmd/godispatcher
(cd bench/dispatcher/rust && cargo build --release)   # 서버와 같은 아키텍처의 Linux에서
```

부하 기계에서 ssh(키 인증)로 서버를 띄우며 잼. `<server>`와 `<ip>`는 서버 기계의 ssh 이름과 사설 IP이고 결과 파일에는 남지 않음

```sh
run() { # 이름 회차 서버명령
  go run ./bench/dispatcher/cmd/loadgen -impl "$1" -run "$2" -target-host <ip> -server-cmd "$3" >> results.jsonl
}
for i in 1 2 3; do
  run go   $i "ssh <server> ./go-dispatcher -listen <ip>:20100"
  run go   $i "ssh <server> env GOMEMLIMIT=<값> ./go-dispatcher -listen <ip>:20100"
  run rust $i "ssh <server> ./rust-dispatcher -listen <ip>:20100"
done
go run ./bench/dispatcher/cmd/loadgen -summarize results.jsonl
```

- 서버는 인증이 없으므로 사설망 주소에만 열고, 부하 도구가 끝나면 함께 종료됨
- 부하 기계 CPU가 다 차면 초당 ack는 서버 상한이 아님. 측정 중 부하 기계 사용률을 함께 적음

## 맥 스파이크와 다른 점

- RSS와 CPU 시간은 서버가 `/stats`로 알려 줌(Linux는 `/proc/self/status`의 VmRSS). 맥 측정은 부하 도구가 `ps`로 읽었음
- 유휴 RSS는 `/stats` 요청 한 번을 처리한 뒤의 값
- ack 지연에 두 기계 사이 네트워크 왕복이 들어감
- 동시 작업 단계의 실패·거절 건수를 새로 셈
- 가짜 작업 시간 플래그는 두 구현 모두 `-work-ms`

## 결과

| 항목 | Go 기본 GC | Go GOMEMLIMIT | Rust |
|---|---|---|---|
| 유휴 RSS (MB) | | | |
| 동시 작업 1,000 RSS (MB) | | | |
| 동시 작업 10,000 RSS (MB) | | | |
| 동시 작업 10,000 실제 최대 (건) | | | |
| 10,000건 접수·처리 CPU (ms) | | | |
| 초당 ack (건/s) | | | |
| ack p50 (ms) | | | |
| ack p99 (ms) | | | |
| ack 최대 (ms) | | | |
| 부하 중 서버 CPU (코어) | | | |
| 부하 중 최대 RSS (MB) | | | |
| 부하 끝 큐 대기 (건) | | | |
| 동시 작업 1,000 실패 (건) | | | |
| 동시 작업 1,000 거절 (건) | | | |
| 동시 작업 10,000 실패 (건) | | | |
| 동시 작업 10,000 거절 (건) | | | |
| 부하 실패 (건) | | | |
| 부하 거절 (건) | | | |

- 실패: 응답이 없거나 200이 아닌 요청. 거절: 서버 큐(200만)가 가득 차 버린 작업. 둘 중 하나라도 0이 아니면 그 회차의 처리량·지연은 원인을 적고 비교에서 따로 봄
- 「실제 최대」가 10,000보다 작으면 동시 작업 10,000 RSS는 그 조건의 값이 아님
