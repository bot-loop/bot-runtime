//! 최소 디스패처 스파이크(Rust). Go 쪽(`../server`)과 같은 동작: 즉시 200, 메모리 큐,
//! 봇 300개 라우팅, 동시 실행 상한 안에서 가짜 작업(sleep) 처리. 플래그와 /stats 키도 같다.
use axum::{
    Json, Router,
    extract::State,
    http::StatusCode,
    routing::{get, post},
};
use serde::Deserialize;
use std::collections::{HashMap, HashSet};
use std::sync::atomic::{AtomicI64, Ordering::Relaxed};
use std::sync::{Arc, Mutex};
use std::time::Duration;
use tokio::sync::{Semaphore, mpsc};

#[derive(Deserialize)]
struct Event {
    id: String,
    source: String,
    #[serde(rename = "type")]
    kind: String,
    channel: String,
}

struct Bot {
    budget: AtomicI64,
}

#[derive(Default)]
struct Counters {
    inflight: AtomicI64,
    done: AtomicI64,
    accepted: AtomicI64,
    dups: AtomicI64,
    rejected: AtomicI64,
}

struct App {
    routes: HashMap<String, Vec<Arc<Bot>>>,
    seen: Mutex<HashSet<String>>,
    tx: mpsc::Sender<Arc<Bot>>,
    c: Arc<Counters>,
}

fn build_bots() -> HashMap<String, Vec<Arc<Bot>>> {
    let mut m: HashMap<String, Vec<Arc<Bot>>> = HashMap::new();
    for s in ["slack", "github", "jira"] {
        for t in 0..10 {
            for c in 0..10 {
                m.entry(format!("{s}|t{t}|c{c}"))
                    .or_default()
                    .push(Arc::new(Bot {
                        budget: AtomicI64::new(1 << 40),
                    }));
            }
        }
    }
    m
}

async fn handle(State(app): State<Arc<App>>, body: axum::body::Bytes) -> StatusCode {
    let ev: Event = match serde_json::from_slice(&body) {
        Ok(e) => e,
        Err(_) => return StatusCode::BAD_REQUEST,
    };
    if ev.id.is_empty() {
        return StatusCode::BAD_REQUEST;
    }
    let fresh = app.seen.lock().unwrap().insert(ev.id.clone());
    if !fresh {
        app.c.dups.fetch_add(1, Relaxed);
        return StatusCode::OK;
    }
    let key = format!("{}|{}|{}", ev.source, ev.kind, ev.channel);
    if let Some(bots) = app.routes.get(&key) {
        for b in bots {
            match app.tx.try_send(b.clone()) {
                Ok(()) => app.c.accepted.fetch_add(1, Relaxed),
                Err(_) => app.c.rejected.fetch_add(1, Relaxed),
            };
        }
    }
    StatusCode::OK
}

async fn dispatch(
    mut rx: mpsc::Receiver<Arc<Bot>>,
    limit: usize,
    work: Duration,
    c: Arc<Counters>,
) {
    let sem = Arc::new(Semaphore::new(limit));
    while let Some(bot) = rx.recv().await {
        let permit = sem.clone().acquire_owned().await.expect("semaphore closed");
        if bot.budget.fetch_sub(1, Relaxed) <= 0 {
            continue;
        }
        c.inflight.fetch_add(1, Relaxed);
        let c2 = c.clone();
        tokio::spawn(async move {
            tokio::time::sleep(work).await;
            c2.inflight.fetch_sub(1, Relaxed);
            c2.done.fetch_add(1, Relaxed);
            drop(permit);
        });
    }
}

fn cpu_us() -> std::io::Result<i64> {
    // SAFETY: rusage는 정수 필드만 가지므로 0으로 채운 값이 유효하다.
    let mut ru: libc::rusage = unsafe { std::mem::zeroed() };
    // SAFETY: ru는 쓰기 가능한 rusage를 가리킨다.
    if unsafe { libc::getrusage(libc::RUSAGE_SELF, &mut ru) } != 0 {
        return Err(std::io::Error::last_os_error());
    }
    let tv = |t: libc::timeval| t.tv_sec * 1_000_000 + i64::from(t.tv_usec);
    Ok(tv(ru.ru_utime) + tv(ru.ru_stime))
}

#[cfg(target_os = "linux")]
fn rss_kb() -> std::io::Result<i64> {
    let status = std::fs::read_to_string("/proc/self/status")?;
    status
        .lines()
        .find_map(|l| l.strip_prefix("VmRSS:"))
        .and_then(|v| v.split_whitespace().next())
        .and_then(|v| v.parse().ok())
        .ok_or_else(|| std::io::Error::other("/proc/self/status에 VmRSS 없음"))
}

// Linux 밖에서는 개발 중 동작 확인용으로 ps를 쓴다.
#[cfg(not(target_os = "linux"))]
fn rss_kb() -> std::io::Result<i64> {
    let out = std::process::Command::new("ps")
        .args(["-o", "rss=", "-p", &std::process::id().to_string()])
        .output()?;
    String::from_utf8_lossy(&out.stdout)
        .trim()
        .parse()
        .map_err(std::io::Error::other)
}

async fn stats(
    State(app): State<Arc<App>>,
) -> Result<Json<serde_json::Value>, (StatusCode, String)> {
    let fail = |e: std::io::Error| (StatusCode::INTERNAL_SERVER_ERROR, e.to_string());
    let cpus = std::thread::available_parallelism().map_err(fail)?.get();
    let c = &app.c;
    Ok(Json(serde_json::json!({
        "inflight": c.inflight.load(Relaxed), "done": c.done.load(Relaxed),
        "accepted": c.accepted.load(Relaxed), "dups": c.dups.load(Relaxed),
        "rejected": c.rejected.load(Relaxed),
        "queued": app.tx.max_capacity() - app.tx.capacity(),
        "cpu_us": cpu_us().map_err(fail)?, "rss_kb": rss_kb().map_err(fail)?,
        "cpus": cpus, "gomemlimit": 0,
    })))
}

struct Args {
    listen: String,
    limit: usize,
    queue: usize,
    work: Duration,
    exit_on_stdin_eof: bool,
}

fn parse_args() -> Args {
    let mut a = Args {
        listen: "127.0.0.1:0".into(),
        limit: 10_000,
        queue: 2_000_000,
        work: Duration::from_millis(2000),
        exit_on_stdin_eof: false,
    };
    let mut args = std::env::args().skip(1);
    while let Some(name) = args.next() {
        if name == "-exit-on-stdin-eof" {
            a.exit_on_stdin_eof = true;
            continue;
        }
        let value = args.next().expect("플래그 값 없음");
        let number = || value.parse::<usize>().expect("숫자 인자");
        match name.as_str() {
            "-listen" => a.listen = value,
            "-limit" => a.limit = number(),
            "-queue" => a.queue = number(),
            "-work-ms" => a.work = Duration::from_millis(number() as u64),
            _ => panic!("모르는 플래그: {name}"),
        }
    }
    assert!(a.limit > 0 && a.queue > 0, "limit과 queue는 1 이상");
    a
}

#[tokio::main]
async fn main() {
    let args = parse_args();
    let (tx, rx) = mpsc::channel(args.queue);
    let c = Arc::new(Counters::default());
    tokio::spawn(dispatch(rx, args.limit, args.work, c.clone()));
    let app = Arc::new(App {
        routes: build_bots(),
        seen: Mutex::new(HashSet::new()),
        tx,
        c,
    });
    let r = Router::new()
        .route("/events", post(handle))
        .route("/stats", get(stats))
        .with_state(app);
    let ln = tokio::net::TcpListener::bind(&args.listen)
        .await
        .expect("bind");
    println!("{}", ln.local_addr().expect("addr").port());
    if args.exit_on_stdin_eof {
        std::thread::spawn(|| {
            std::io::copy(&mut std::io::stdin(), &mut std::io::sink()).expect("stdin");
            std::process::exit(0);
        });
    }
    axum::serve(ln, r).await.expect("serve");
}
