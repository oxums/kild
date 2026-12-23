//! A runner on a loopback port and a small client that signs like Kild does.
#![allow(dead_code)]

use base64::Engine as _;
use bytes::Bytes;
use f_wasm::config::{Config, FunctionSpec};
use f_wasm::control::{Event, Events, Loaded};
use f_wasm::egress::{self, Client};
use f_wasm::server::{self, Runner};
use f_wasm::{engine, sign, unix_ms};
use http::{HeaderMap, Request, Response};
use http_body_util::{BodyExt, Full};
use hyper::body::Incoming;
use hyper::client::conn::http2::SendRequest;
use serde_json::{Value, json};
use std::io::{Read, Write};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, LazyLock, Mutex};
use std::time::{Duration, Instant};
use tokio::net::{TcpListener, TcpStream};
use tokio::runtime::Runtime;
use wasmtime_wasi_http::io::TokioIo;

pub const KEY: &str = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f";
pub const TOKEN: &str = "trigger-token";
const MIB: u64 = 1 << 20;

/// The program's own runtime: how it schedules is part of what is tested.
pub static RUNTIME: LazyLock<Runtime> = LazyLock::new(|| server::runtime().unwrap());

pub fn run<T>(test: impl Future<Output = T>) -> T {
    RUNTIME.block_on(async { tokio::time::timeout(Duration::from_secs(120), test).await.expect("the test hangs") })
}

/// A directory of this test process, removed by nobody: the system's temporary
/// directory is cleaned by the system, and compiled guests are worth keeping.
pub fn dir() -> PathBuf {
    let dir = std::env::temp_dir().join("f-wasm-tests");
    std::fs::create_dir_all(&dir).unwrap();
    dir
}

/// The settings as the Go component sends them.
pub fn settings() -> Value {
    json!({
        "stateDir": dir(),
        "listen": {"network": "tcp", "address": "127.0.0.1:0"},
        "key": KEY,
        "maxAgeMs": 30_000,
        "poolSlots": 64,
        "memoryBytes": 256 * MIB,
        "maxMemoryTotal": 4096 * MIB,
        "projectShare": 100,
        "tableElements": 20_000,
        "epochTickMs": 10,
        "compileJobs": 2,
        "cacheBytes": 256 * MIB,
        "logLinesPerCall": 1000,
        "logLineBytes": 16_384,
        "outboundConcurrency": 32,
        "connectTimeoutMs": 2000,
        "drainMs": 5000,
        "poolWaitMs": 0,
        "reuseIdleMs": 30_000,
        "reuseMaxRequests": 1000,
        "reuseMemoryPercent": 75,
        "wasi03": false,
        "sandbox": "best-effort",
        "node": node(&[]),
    })
}

/// The network rules of a server, as plugins/egress/direct writes them.
pub fn node(allow: &[&str]) -> Value {
    json!({
        "deny": ["0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
            "192.168.0.0/16", "224.0.0.0/4", "240.0.0.0/4", "::/128", "::1/128", "64:ff9b:1::/48", "fc00::/7", "fe80::/10"],
        "allow": allow,
        "host": ["127.0.0.0/8", "::1/128"],
        "hostPorts": [443],
    })
}

/// A guest, copied into the state directory: the sandbox lets the program read nothing else.
pub fn guest(name: &str) -> PathBuf {
    static COPIED: Mutex<()> = Mutex::new(());
    let bytes = std::fs::read(Path::new(env!("CARGO_MANIFEST_DIR")).join("tests/guests").join(format!("{name}.wasm")));
    let bytes = bytes.unwrap();
    let to = dir().join(format!("{name}-{}.wasm", &digest(&bytes)[7..23]));
    let _one = COPIED.lock();
    if !to.exists() {
        let tmp = to.with_extension(std::process::id().to_string());
        std::fs::write(&tmp, bytes).unwrap();
        std::fs::rename(tmp, &to).unwrap();
    }
    to
}

/// Bytes a test made, where the sandbox lets the program read them.
pub fn written(name: &str, bytes: &[u8]) -> PathBuf {
    let path = dir().join(format!("{}-{name}", std::process::id()));
    std::fs::write(&path, bytes).unwrap();
    path
}

pub fn digest(bytes: &[u8]) -> String {
    format!("sha256:{}", sign::hex(ring::digest::digest(&ring::digest::SHA256, bytes).as_ref()))
}

/// A deploy command's function: one of the guests by name.
pub fn function(id: &str, name: &str) -> Value {
    file(id, &guest(name))
}

pub fn file(id: &str, path: &Path) -> Value {
    json!({
        "id": id,
        "version": "v1",
        "path": path,
        "digest": digest(&std::fs::read(path).unwrap()),
        "env": {"VERSION": "one"},
        "memoryBytes": 64 * MIB,
        "timeoutMs": 10_000,
        "concurrency": 64,
        "triggerToken": TOKEN,
        "egress": {},
    })
}

/// Puts `changes` over `base`.
pub fn with(mut base: Value, changes: Value) -> Value {
    for (k, v) in changes.as_object().unwrap() {
        base[k] = v.clone();
    }
    base
}

pub struct Server {
    pub runner: Arc<Runner>,
    pub address: std::net::SocketAddr,
    logs: Arc<Mutex<Vec<Value>>>,
}

/// Tests run at once on it, so it has more slots than any runner here gives out.
static ENGINE: LazyLock<wasmtime::Engine> = LazyLock::new(|| engine(&with(settings(), json!({"poolSlots": 512}))));

fn engine(settings: &Value) -> wasmtime::Engine {
    let cfg: Config = serde_json::from_value(settings.clone()).unwrap();
    let (engine, warnings) = engine::engine(&cfg, false).unwrap();
    assert!(warnings.is_empty(), "{warnings:?}");
    engine
}

impl Server {
    /// A runner with some settings changed, on the engine all tests share.
    pub async fn start(changes: Value) -> Server {
        Server::on(ENGINE.clone(), with(settings(), changes)).await
    }

    /// A runner with an engine of its own: for what the engine is built with.
    pub async fn alone(changes: Value) -> Server {
        let settings = with(settings(), changes);
        Server::on(engine(&settings), settings).await
    }

    async fn on(engine: wasmtime::Engine, settings: Value) -> Server {
        let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        Server::serve(engine, serde_json::from_value(settings).unwrap(), listener)
    }

    pub fn serve(engine: wasmtime::Engine, cfg: Config, listener: std::net::TcpListener) -> Server {
        let (events, mut rx) = Events::channel();
        let client = Client::new(egress::roots(), Duration::from_millis(cfg.connect_timeout_ms), cfg.node.clone());
        let runner = Runner::new(cfg, engine, client, events).unwrap();
        let logs: Arc<Mutex<Vec<Value>>> = Arc::default();
        let kept = logs.clone();
        tokio::spawn(async move {
            while let Some(event) = rx.recv().await {
                match event {
                    Event::Flush(done) => _ = done.send(()),
                    event => {
                        if let Event::Log(line) = &event {
                            line.project.lines.fetch_sub(1, Ordering::Relaxed); // as the writer does
                        }
                        kept.lock().unwrap().push(serde_json::to_value(event).unwrap());
                    }
                }
            }
        });
        listener.set_nonblocking(true).unwrap();
        let listener = TcpListener::from_std(listener).unwrap();
        let address = listener.local_addr().unwrap();
        let serving = runner.clone();
        tokio::spawn(async move {
            while let Ok((stream, _)) = listener.accept().await {
                tokio::spawn(serving.clone().serve(stream));
            }
        });
        Server { runner, address, logs }
    }

    pub async fn deploy(&self, function: Value) -> Result<Vec<&'static str>, String> {
        self.load(function).await.map(|loaded| loaded.exports)
    }

    pub async fn load(&self, function: Value) -> Result<Loaded, String> {
        self.runner.deploy(serde_json::from_value::<FunctionSpec>(function).unwrap()).await
    }

    /// Deploys a guest under an id of the test's own and connects to it.
    pub async fn with(&self, id: &str, name: &str, changes: Value) -> Caller {
        self.deploy(with(function(id, name), changes)).await.unwrap();
        self.caller(id).await
    }

    pub async fn caller(&self, id: &str) -> Caller {
        Caller { id: id.into(), conn: connect(TcpStream::connect(self.address).await.unwrap()).await }
    }

    /// What a call printed, as "level: text".
    pub async fn lines(&self, invocation: &str) -> Vec<String> {
        self.events(invocation).await.iter().map(|l| format!("{}: {}", text(&l["level"]), text(&l["text"]))).collect()
    }

    pub async fn events(&self, invocation: &str) -> Vec<Value> {
        self.runner.events.flush().await;
        self.logs.lock().unwrap().iter().filter(|l| l["invocation"] == invocation).cloned().collect()
    }
}

pub fn text(v: &Value) -> String {
    v.as_str().unwrap_or_default().to_string()
}

#[derive(Clone)]
struct Spawn;
impl<F: Future<Output: Send> + Send + 'static> hyper::rt::Executor<F> for Spawn {
    fn execute(&self, f: F) {
        tokio::spawn(f);
    }
}

pub type Conn = SendRequest<Full<Bytes>>;

pub async fn connect<S: tokio::io::AsyncRead + tokio::io::AsyncWrite + Unpin + Send + 'static>(stream: S) -> Conn {
    let (send, conn) = hyper::client::conn::http2::handshake(Spawn, TokioIo::new(stream)).await.unwrap();
    tokio::spawn(conn);
    send
}

/// Calls one function over one connection.
#[derive(Clone)]
pub struct Caller {
    pub id: String,
    pub conn: Conn,
}

static CALLS: AtomicU64 = AtomicU64::new(0);

/// An invocation id nobody used.
pub fn invocation() -> String {
    format!("inv_{}_{}", std::process::id(), CALLS.fetch_add(1, Ordering::Relaxed))
}

pub fn request(method: &str, path: &str) -> http::request::Builder {
    Request::builder().method(method).uri(format!("http://fn.example.com{path}"))
}

/// Signs a request as sdk/go/fnstream does.
pub fn signed(
    req: Request<Full<Bytes>>,
    key: &str,
    id: &str,
    invocation: &str,
    time: u64,
    timeout: u64,
) -> Request<Full<Bytes>> {
    signed_for("http", req, key, id, invocation, time, timeout)
}

pub fn signed_for(
    trigger: &str,
    req: Request<Full<Bytes>>,
    key: &str,
    id: &str,
    invocation: &str,
    time: u64,
    timeout: u64,
) -> Request<Full<Bytes>> {
    let (mut parts, body) = req.into_parts();
    let trace = parts.headers.get("traceparent").map_or("", |v| v.to_str().unwrap()).to_string();
    let path = parts.uri.path_and_query().unwrap().as_str();
    let message = format!("v1\n{id}\n{invocation}\n{trigger}\n{timeout}\n{time}\n{}\n{path}\n{trace}", parts.method);
    let key = ring::hmac::Key::new(ring::hmac::HMAC_SHA256, &sign::unhex(key).unwrap());
    let signature = sign::hex(ring::hmac::sign(&key, message.as_bytes()).as_ref());
    for (name, value) in [
        (sign::ID, id),
        (sign::INVOCATION, invocation),
        (sign::TRIGGER, trigger),
        (sign::TIMEOUT, &timeout.to_string()),
        (sign::TIME, &time.to_string()),
        (sign::SIGNATURE, &signature),
    ] {
        parts.headers.insert(name, value.parse().unwrap());
    }
    Request::from_parts(parts, body)
}

impl Caller {
    pub async fn get(&self, path: &str) -> Reply {
        self.send(request("GET", path), "").await
    }

    pub async fn post(&self, path: &str, body: impl Into<Bytes>) -> Reply {
        self.send(request("POST", path), body).await
    }

    /// What core/functions/triggers.go sends for a schedule or a queue batch.
    pub async fn trigger(&self, trigger: &str, body: &serde_json::Value) -> Reply {
        let (invocation, started) = (invocation(), Instant::now());
        let req = request("POST", "/").body(Full::new(body.to_string().into())).unwrap();
        let res = self.raw(signed_for(trigger, req, KEY, &self.id, &invocation, unix_ms(), 0)).await;
        Reply { invocation, ..Reply::read(res, started).await }
    }

    pub async fn send(&self, req: http::request::Builder, body: impl Into<Bytes>) -> Reply {
        let invocation = invocation();
        let started = Instant::now();
        let res = self.open(req, body, &invocation, 0).await;
        Reply { invocation, ..Reply::read(res, started).await }
    }

    /// Sends and returns with the head of the answer. Timeout 0: the function's.
    pub async fn open(
        &self,
        req: http::request::Builder,
        body: impl Into<Bytes>,
        invocation: &str,
        timeout: u64,
    ) -> Response<Incoming> {
        let req = signed(req.body(Full::new(body.into())).unwrap(), KEY, &self.id, invocation, unix_ms(), timeout);
        self.raw(req).await
    }

    pub async fn raw(&self, req: Request<Full<Bytes>>) -> Response<Incoming> {
        let mut conn = self.conn.clone();
        conn.ready().await.unwrap();
        conn.send_request(req).await.unwrap()
    }
}

/// An answer read to its end.
#[derive(Debug, Default)]
pub struct Reply {
    pub invocation: String,
    pub status: u16,
    pub headers: HeaderMap,
    pub trailers: HeaderMap,
    pub body: String,
    pub result: Outcome,
    pub took: Duration,
}

impl Reply {
    pub async fn read(res: Response<Incoming>, started: Instant) -> Reply {
        let (parts, body) = res.into_parts();
        let all = body.collect().await.unwrap();
        let trailers = all.trailers().cloned().unwrap_or_default();
        let result =
            trailers.get(server::RESULT).or(parts.headers.get(server::RESULT)).expect("every answer has a result");
        Reply {
            invocation: String::new(),
            status: parts.status.as_u16(),
            result: Outcome::decode(result.to_str().unwrap()),
            headers: parts.headers,
            trailers,
            body: String::from_utf8(all.to_bytes().to_vec()).unwrap(),
            took: started.elapsed(),
        }
    }

    pub fn header(&self, name: &str) -> &str {
        self.headers.get(name).map_or("", |v| v.to_str().unwrap())
    }

    /// Checks a refusal: its status, its word and what its message names.
    #[track_caller]
    pub fn fails(&self, status: u16, word: &str, says: &str) {
        assert_eq!((self.status, self.header(server::ERROR)), (status, word), "{self:?}");
        assert!(self.result.error.contains(says), "{:?} does not say {says:?}", self.result.error);
        assert_eq!(self.result.status, u64::from(status));
        assert_eq!(self.body.trim_end(), self.result.error);
    }

    #[track_caller]
    pub fn works(&self, body: &str) {
        assert_eq!((self.status, self.body.as_str(), self.result.error.as_str()), (200, body, ""), "{self:?}");
        assert_eq!(self.header(server::ERROR), "");
    }
}

/// The InvokeResponse of the result trailer.
#[derive(Debug, Default)]
pub struct Outcome {
    pub status: u64,
    pub duration_ms: u64,
    pub error: String,
    pub peak: u64,
    pub requests: u64,
    pub tx: u64,
    pub rx: u64,
    pub lines: u64,
    pub fuel: u64,
}

impl Outcome {
    fn decode(text: &str) -> Outcome {
        let mut o = Outcome::default();
        for (field, number, bytes) in fields(&base64::engine::general_purpose::STANDARD.decode(text).unwrap()) {
            match field {
                1 => o.status = number,
                4 => o.duration_ms = number,
                6 => o.error = String::from_utf8(bytes).unwrap(),
                7 => {
                    for (field, number, _) in fields(&bytes) {
                        match field {
                            1 => o.peak = number,
                            2 => o.requests = number,
                            3 => o.tx = number,
                            4 => o.rx = number,
                            5 => o.lines = number,
                            6 => o.fuel = number,
                            _ => panic!("usage field {field}"),
                        }
                    }
                }
                _ => panic!("result field {field}"),
            }
        }
        o
    }
}

/// Reads protobuf: varints and byte strings.
fn fields(mut b: &[u8]) -> Vec<(u64, u64, Vec<u8>)> {
    fn varint(b: &mut &[u8]) -> u64 {
        let mut v = 0;
        for shift in (0..64).step_by(7) {
            let byte = b[0];
            *b = &b[1..];
            v |= u64::from(byte & 0x7f) << shift;
            if byte & 0x80 == 0 {
                break;
            }
        }
        v
    }
    let mut all = Vec::new();
    while !b.is_empty() {
        let tag = varint(&mut b);
        let v = varint(&mut b);
        let mut bytes = Vec::new();
        if tag & 7 == 2 {
            bytes = b[..v as usize].to_vec();
            b = &b[v as usize..];
        }
        all.push((tag >> 3, v, bytes));
    }
    all
}

/// A web server for the function to ask. It answers with the request it got;
/// "/to?<url>" redirects there and "/slow" takes its time.
pub fn target() -> u16 {
    let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let port = listener.local_addr().unwrap().port();
    std::thread::spawn(move || {
        for stream in listener.incoming() {
            std::thread::spawn(move || {
                let mut stream = stream.unwrap();
                let (mut seen, mut part) = (Vec::new(), [0u8; 4096]);
                let whole = |seen: &[u8]| {
                    let text = String::from_utf8_lossy(seen).to_ascii_lowercase();
                    let Some((head, body)) = text.split_once("\r\n\r\n") else { return false };
                    if head.contains("transfer-encoding: chunked") { body.ends_with("0\r\n\r\n") } else { true }
                };
                while !whole(&seen) {
                    let n = stream.read(&mut part).unwrap_or(0);
                    if n == 0 {
                        return;
                    }
                    seen.extend_from_slice(&part[..n]);
                }
                let text = String::from_utf8_lossy(&seen).into_owned();
                let path = text.split(' ').nth(1).unwrap();
                if path == "/slow" {
                    std::thread::sleep(Duration::from_millis(600));
                }
                let (status, location) = match path.strip_prefix("/to?") {
                    Some(to) => ("302 Found", format!("location: {to}\r\n")),
                    None => ("200 OK", String::new()),
                };
                let _ = write!(
                    stream,
                    "HTTP/1.1 {status}\r\n{location}content-length: {}\r\nconnection: close\r\n\r\n{text}",
                    text.len()
                );
            });
        }
    });
    port
}

pub struct Asker<'a>(pub &'a Server, pub Caller);

impl Asker<'_> {
    /// What the function got for a URL, and what the call printed.
    pub async fn ask(&self, url: &str) -> (Value, Vec<String>) {
        self.send(url, "").await
    }

    pub async fn send(&self, url: &str, body: &str) -> (Value, Vec<String>) {
        let r = self.1.post(&format!("/fetch?{url}"), body.to_string()).await;
        assert_eq!(r.status, 200, "{r:?}");
        (serde_json::from_str(&r.body).unwrap(), self.0.lines(&r.invocation).await)
    }

    pub async fn refused(&self, url: &str, code: &str, says: &str) {
        let (got, lines) = self.ask(url).await;
        assert_eq!(got, json!({"error": code}), "{url}");
        assert!(
            lines.len() == 1 && lines[0].starts_with("warn: Kild refused") && lines[0].contains(says),
            "{url}: {lines:?}"
        );
    }
}

pub async fn asker<'a>(s: &'a Server, id: &str, egress: Value) -> Asker<'a> {
    Asker(s, s.with(id, "probe", json!({"egress": egress})).await)
}
