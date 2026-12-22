//! 실행 파일을 띄워 부하 도구와의 약속(첫 줄 포트, /events, /stats 키, stdin EOF 종료)을 확인한다.
use std::io::{BufRead, BufReader, Read, Write};
use std::net::TcpStream;
use std::process::{Child, Command, Stdio};
use std::time::{Duration, Instant};

struct Server {
    child: Child,
    port: u16,
}

impl Server {
    fn start(args: &[&str]) -> Self {
        let mut child = Command::new(env!("CARGO_BIN_EXE_rust-dispatcher"))
            .args(args)
            .arg("-exit-on-stdin-eof")
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .spawn()
            .unwrap();
        let mut line = String::new();
        BufReader::new(child.stdout.take().unwrap())
            .read_line(&mut line)
            .unwrap();
        let port = line.trim().parse().unwrap();
        Server { child, port }
    }

    fn request(&self, method: &str, path: &str, body: &str) -> (u16, String) {
        let mut s = TcpStream::connect(("127.0.0.1", self.port)).unwrap();
        write!(
            s,
            "{method} {path} HTTP/1.1\r\nHost: x\r\nConnection: close\r\nContent-Length: {}\r\n\r\n{body}",
            body.len()
        )
        .unwrap();
        let mut resp = String::new();
        s.read_to_string(&mut resp).unwrap();
        let code = resp.split_whitespace().nth(1).unwrap().parse().unwrap();
        let body = resp.split_once("\r\n\r\n").unwrap().1.to_string();
        (code, body)
    }

    fn event(&self, body: &str) -> u16 {
        self.request("POST", "/events", body).0
    }

    fn stats(&self) -> serde_json::Value {
        let (code, body) = self.request("GET", "/stats", "");
        assert_eq!(code, 200, "{body}");
        serde_json::from_str(&body).unwrap()
    }
}

impl Drop for Server {
    fn drop(&mut self) {
        let _ = self.child.kill();
        let _ = self.child.wait();
    }
}

#[test]
fn routes_dedups_and_rejects_bad_events() {
    let s = Server::start(&["-limit", "10", "-queue", "10", "-work-ms", "60000"]);
    let ev = r#"{"id":"a","source":"slack","type":"t1","channel":"c2"}"#;
    assert_eq!(s.event(ev), 200);
    assert_eq!(s.event(ev), 200);
    assert_eq!(s.event("{"), 400);
    assert_eq!(
        s.event(r#"{"id":"","source":"slack","type":"t1","channel":"c2"}"#),
        400
    );
    let st = s.stats();
    assert_eq!(st["accepted"], 1, "{st}");
    assert_eq!(st["dups"], 1, "{st}");
    assert_eq!(st["rejected"], 0, "{st}");
    assert!(st["rss_kb"].as_i64().unwrap() > 0, "{st}");
    for key in ["inflight", "done", "queued", "cpu_us", "cpus", "gomemlimit"] {
        assert!(st[key].is_i64() || st[key].is_u64(), "{key}: {st}");
    }
}

#[test]
fn full_queue_counts_rejected() {
    let s = Server::start(&["-limit", "1", "-queue", "1", "-work-ms", "60000"]);
    for i in 0..10 {
        s.event(&format!(
            r#"{{"id":"{i}","source":"jira","type":"t0","channel":"c0"}}"#
        ));
    }
    let st = s.stats();
    let (accepted, rejected) = (
        st["accepted"].as_i64().unwrap(),
        st["rejected"].as_i64().unwrap(),
    );
    // 실행 1, 상한 대기 1, 큐 1까지만 받는다.
    assert!(rejected >= 7, "{st}");
    assert_eq!(accepted + rejected, 10, "{st}");
}

#[test]
fn exits_when_stdin_closes() {
    let mut s = Server::start(&[]);
    drop(s.child.stdin.take());
    let deadline = Instant::now() + Duration::from_secs(5);
    loop {
        if let Some(status) = s.child.try_wait().unwrap() {
            assert!(status.success());
            return;
        }
        assert!(Instant::now() < deadline, "종료하지 않음");
        std::thread::sleep(Duration::from_millis(20));
    }
}
