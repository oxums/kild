//! `f-wasm component`: one Kild component written as WebAssembly, in a process
//! of its own (docs/04, "WebAssembly"). Kild's server starts it
//! (core/component/wasmhost) and is the only one who talks to it.
//!
//! Everything on stdin and stdout is in frames, a length (4 bytes, big endian)
//! and so many bytes. The first one on stdin is the settings, as JSON. Then:
//!
//! - a call: id (8 bytes), the length of the method's path (2), the path, and
//!   the request;
//! - an answer: the call's id, a code (4 bytes) and the response, or with a
//!   code other than 0 the error's text. Id 0 is the process itself: code 0
//!   when the component asked for its first call, any other code is why the
//!   process ends.
//!
//! stderr has the log, one JSON object per line. The end of stdin ends all.
//!
//! The guest pulls its work (wit/kild-component), so it is one program that
//! runs until it is stopped, and one call at a time. A trap, a limit or a panic
//! ends the process: nothing of the instance could be used after it, and the
//! supervisor knows how to start a component again.

use crate::config::{Node, Sandbox};
use crate::control::{Event, Events};
use crate::egress::{self, Client, Outbound, Policy};
use crate::engine::{Running, Ticker, base, native, one_line};
use crate::held::FIELDS;
use crate::limits::{Project, size};
use crate::logs::{CallLog, Output};
use crate::{cut, sandbox};
use serde::Deserialize;
use serde_json::{Map, Value};
use std::io::{Read, Write};
use std::path::PathBuf;
use std::sync::atomic::{AtomicU64, Ordering::Relaxed};
use std::sync::{Arc, Mutex};
use std::time::Duration;
use tokio::sync::{Semaphore, mpsc, watch};
use tokio::time::Instant;
use wasmtime::component::types::ComponentItem;
use wasmtime::component::{Component, HasSelf, Linker, ResourceTable, ResourceTableError};
use wasmtime::{Engine, ResourceLimiter, Store, Trap, UpdateDeadline};
use wasmtime_wasi::p2::bindings::Command;
use wasmtime_wasi::{I32Exit, WasiCtx, WasiCtxView, WasiView};
use wasmtime_wasi_http::{WasiHttpCtx, WasiHttpCtxView, WasiHttpView};

mod wit {
    wasmtime::component::bindgen!({
        path: "../../wit/kild-component",
        world: "component",
        imports: { "kild:component/host.next": async | trappable, default: trappable },
    });
}
use wit::kild::component::host::{self, Call, Failure, Level};

/// What Kild sends first. Every limit is set there, none here.
#[derive(Debug, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct Settings {
    pub file: PathBuf,
    pub instance: String,
    pub log_level: String,
    /// All memories of the component together.
    pub memory_bytes: u64,
    /// What this process may use besides that: for the compiler, most of all.
    pub runner_memory_bytes: u64,
    pub compile_threads: usize,
    /// From the start of this process to the first `next`.
    pub start_timeout_ms: u64,
    pub call_timeout_ms: u64,
    pub max_message_bytes: usize,
    /// Of one call.
    pub log_lines: u64,
    pub log_line_bytes: usize,
    /// All tables together.
    pub table_elements: usize,
    pub instances: usize,
    /// Requests, responses, streams and timers it holds at once.
    pub handles: usize,
    /// HTTP requests at once.
    pub requests: usize,
    pub connect_timeout_ms: u64,
    /// The hosts its package declares; none in the list: any public one. None:
    /// it did not declare the internet.
    pub internet: Option<Vec<String>>,
    pub node: Node,
    pub sandbox: Sandbox,
}

const MAX_SETTINGS: usize = 1 << 20;
/// How long the component may take to end once stdin did.
const LEAVE: Duration = Duration::from_secs(1);
const TICK: Duration = Duration::from_millis(10);
/// A reason is for people.
const MAX_REASON: usize = 4096;
/// Between a log line's text and its attributes: a unit separator.
const ATTRIBUTES: char = '\u{1f}';
/// The most random bytes the guest gets at once.
const RANDOM: u64 = 1 << 20;

/// Connect's codes, as far as this process has a use for them.
const DEADLINE_EXCEEDED: u32 = 4;
const RESOURCE_EXHAUSTED: u32 = 8;
const FAILED_PRECONDITION: u32 = 9;
const INTERNAL: u32 = 13;

/// Why the process ends.
struct End {
    code: u32,
    why: String,
}

fn end(code: u32, why: impl Into<String>) -> End {
    End { code, why: why.into() }
}

/// Runs the component until stdin ends or it fails. Never returns.
pub fn main() -> ! {
    let begun = Instant::now();
    let running = Arc::new(Current::default());
    let done = start(begun, &running);
    if let Err(End { code, why }) = &done {
        let why = cut(why, MAX_REASON).as_bytes();
        let id = running.id.swap(0, Relaxed);
        if id != 0 {
            answer(id, *code, why);
        }
        answer(0, *code, why);
    }
    std::process::exit(done.is_err().into())
}

/// The call the guest has now; 0: none.
#[derive(Default)]
struct Current {
    id: AtomicU64,
    method: Mutex<String>,
}

fn start(begun: Instant, running: &Arc<Current>) -> Result<(), End> {
    let refuse = |why: String| end(FAILED_PRECONDITION, why);
    let mut stdin = std::io::stdin().lock();
    let first = frame(&mut stdin, MAX_SETTINGS).map_err(|e| refuse(format!("reading the settings: {e}")))?;
    drop(stdin);
    let cfg: Settings = serde_json::from_slice(&first.unwrap_or_default()).map_err(|e| {
        refuse(format!("the settings on stdin do not match this f-wasm ({}): {e}. Kild starts this program itself; its version must be the one Kild was released with", crate::VERSION))
    })?;

    // SAFETY: no other thread runs yet.
    unsafe { std::env::set_var("RAYON_NUM_THREADS", cfg.compile_threads.to_string()) };

    // Everything the sandbox forbids comes first.
    let bytes = std::fs::read(&cfg.file)
        .map_err(|e| refuse(format!("reading {}: {e}. Install its package again", cfg.file.display())))?;
    recognise(&bytes).map_err(refuse)?;
    let roots = if cfg.internet.is_some() { egress::roots() } else { rustls::RootCertStore::empty() };
    let warnings = sandbox::component(
        cfg.sandbox,
        cfg.internet.is_some(),
        cfg.memory_bytes.saturating_add(cfg.runner_memory_bytes),
        "set component.wasm.sandbox to best-effort if you trust the publishers of all of them",
    )
    .map_err(refuse)?;

    let runtime = tokio::runtime::Builder::new_multi_thread()
        .worker_threads(2) // the guest has one, its HTTP connections the other
        .max_blocking_threads(8) // the compiler, name resolution
        .enable_all()
        .build()
        .map_err(|e| refuse(format!("starting threads: {e}")))?;
    let done = runtime.block_on(async {
        let (log, events, last) = log(&cfg);
        warnings.into_iter().for_each(|w| log.line("warn", w));
        let done = serve(cfg, bytes, roots, begun, running, &log).await;
        events.flush().await;
        done.map_err(|mut end| {
            // A panic says there what went wrong.
            let last = last.lock().unwrap();
            if !last.is_empty() && end.code == INTERNAL {
                end.why += &format!(". The last error in its log: {}", cut(&last, 500));
            }
            end
        })
    });
    runtime.shutdown_background(); // a compiler that takes too long would hold back the reason
    done
}

async fn serve(
    cfg: Settings,
    bytes: Vec<u8>,
    roots: rustls::RootCertStore,
    begun: Instant,
    running: &Arc<Current>,
    log: &Arc<CallLog>,
) -> Result<(), End> {
    let start = Duration::from_millis(cfg.start_timeout_ms);
    let (stop_at, late) = watch::channel(Some(begun + start));
    let internet = cfg.internet.is_some();
    let ready = tokio::task::spawn_blocking(move || prepare(&bytes, internet));
    let (engine, component, linker) = match tokio::time::timeout_at(begun + start, ready).await {
        Ok(Ok(ready)) => ready.map_err(|why| end(FAILED_PRECONDITION, why))?,
        Ok(Err(e)) => return Err(end(INTERNAL, format!("the compiler crashed: {e}"))),
        Err(_) => return Err(end(DEADLINE_EXCEEDED, too_slow_to_start(start))),
    };

    let (tx, calls) = mpsc::channel(1);
    let max = cfg.max_message_bytes;
    std::thread::spawn(move || {
        read_calls(max, &tx);
        // Kild is gone or stops the component: `next` answers none now, and
        // a call nobody waits for is not worth finishing.
        drop(tx);
        std::thread::sleep(LEAVE);
        std::process::exit(0);
    });

    let refused: Arc<Mutex<Option<String>>> = Arc::default();
    let ticker = Ticker::start(engine.clone(), TICK);
    let guest = Guest {
        wasi: WasiCtx::builder()
            .env("KILD_COMPONENT_INSTANCE", &cfg.instance)
            .env("KILD_COMPONENT_LOG_LEVEL", &cfg.log_level)
            .stdout(Output::new("info", log.clone()))
            .stderr(Output::new("error", log.clone()))
            .allow_tcp(false)
            .allow_udp(false)
            .allow_ip_name_lookup(false)
            .max_random_size(RANDOM)
            .build(),
        table: {
            let mut table = ResourceTable::new();
            table.set_max_capacity(cfg.handles);
            table
        },
        http: {
            let mut http = WasiHttpCtx::new();
            http.set_field_size_limit(FIELDS);
            http
        },
        out: Outbound {
            client: Arc::new(Client::new(roots, Duration::from_millis(cfg.connect_timeout_ms), cfg.node.clone())),
            policy: Arc::new(Policy::component(cfg.internet.clone().unwrap_or_default())),
            slots: Arc::new(Semaphore::new(cfg.requests)),
            project: log.project.clone(),
            stats: Arc::default(),
            log: log.clone(),
        },
        limits: Limits {
            memory: cfg.memory_bytes,
            elements: cfg.table_elements,
            instances: cfg.instances,
            used: 0,
            used_elements: 0,
            refused: refused.clone(),
        },
        calls,
        running: running.clone(),
        busy: Some(ticker.enter()),
        ticker,
        started: false,
        stopping: false,
        stop_at,
        cfg,
    };
    let limit = Duration::from_millis(guest.cfg.call_timeout_ms);
    let (instances, handles) = (guest.cfg.instances, guest.cfg.handles);
    let mut store = Store::new(&engine, guest);
    store.limiter(|g| &mut g.limits);
    store.set_epoch_deadline(1);
    // A loop gives the thread back every tick, so that `is_late` gets its turn.
    store.epoch_deadline_callback(|_| Ok(UpdateDeadline::Yield(1)));

    let run = async {
        let command = Command::instantiate_async(&mut store, &component, &linker).await?;
        command.wasi_cli_run().call_run(&mut store).await
    };
    let ended = tokio::select! {
        ended = run => ended,
        () = is_late(late) => {
            return Err(end(DEADLINE_EXCEEDED, match running.id.load(Relaxed) {
                0 if running.method.lock().unwrap().is_empty() => too_slow_to_start(start),
                0 => format!("the component did not ask for its next call within {} after the last one: look for work it does between calls", seconds(limit)),
                _ => format!(
                    "{} did not finish within {} and was stopped: make it faster, or raise component.wasm.call_timeout",
                    running.method.lock().unwrap(), seconds(limit)
                ),
            }));
        }
    };
    let why = match ended {
        _ if store.data().stopping && store.data().started => return Ok(()),
        Ok(ended) => format!(
            "its program ended by itself{}: it has to ask for calls (kild:component/host.next) until there are none. In Rust, main is `kild_component::main(..)`",
            if ended.is_err() { " with an error" } else { "" }
        ),
        Err(e) => {
            let refused = refused.lock().unwrap().take();
            return Err(match refused {
                Some(why) => end(RESOURCE_EXHAUSTED, why),
                None => explain(&e, instances, handles),
            });
        }
    };
    Err(end(INTERNAL, why))
}

/// Returns once the time in `at` is over, wherever it was moved to by then.
async fn is_late(mut at: watch::Receiver<Option<Instant>>) {
    loop {
        let until = *at.borrow_and_update();
        if until.is_some_and(|t| t <= Instant::now()) {
            return;
        }
        tokio::select! {
            () = tokio::time::sleep_until(until.unwrap_or_else(Instant::now)), if until.is_some() => {}
            changed = at.changed() => if changed.is_err() { std::future::pending().await }
        }
    }
}

fn too_slow_to_start(limit: Duration) -> String {
    format!(
        "the component was not ready within {}: Kild compiles a component each time it starts it, which takes longer the larger it is. Build it smaller (in Rust: opt-level = \"s\", lto = true and strip = true for the release profile), or raise component.wasm.start_timeout or component.wasm.compile_threads",
        seconds(limit)
    )
}

fn seconds(d: Duration) -> String {
    format!("{} s", d.as_millis() as f64 / 1000.0)
}

// ---- the file ----

const HOW_TO_BUILD: &str = "Build it with `cargo build --release --target wasm32-wasip2`; the template of `kild components new --lang rust` does it with `sh pack.sh wasm`";

fn recognise(bytes: &[u8]) -> Result<(), String> {
    match bytes.get(..8) {
        Some([0, b'a', b's', b'm', _, _, 1, 0]) => Ok(()),
        Some([0, b'a', b's', b'm', ..]) => {
            Err(format!("this file is a core WebAssembly module, not a component. {HOW_TO_BUILD}"))
        }
        _ if native(bytes) => Err("this file is native code (a program, a library or a precompiled .cwasm). It would run outside the sandbox, so Kild refuses it. Pack the .wasm it was made from, or use run.mode process".into()),
        _ => Err(format!("this file is not WebAssembly. {HOW_TO_BUILD}")),
    }
}

/// What of WASI is there. No files and no sockets are behind it.
const WASI: [&str; 6] = ["wasi:cli", "wasi:clocks", "wasi:filesystem", "wasi:io", "wasi:random", "wasi:sockets"];
const HOST: &str = "kild:component/host@";
/// The version this program has.
const HOST_VERSION: &str = "0.1.0";

fn prepare(bytes: &[u8], internet: bool) -> Result<(Engine, Component, Linker<Guest>), String> {
    let mut config = base(false, false);
    config.parallel_compilation(true);
    let engine = Engine::new(&config).map_err(|e| format!("Wasmtime did not start: {}", one_line(&e)))?;
    let component = Component::from_binary(&engine, bytes)
        .map_err(|e| format!("the component does not compile: {}", one_line(&e)))?;
    check(&engine, &component, internet)?;
    let fail = |e: wasmtime::Error| {
        format!("the component cannot be linked: {}. Build it against WASI 0.2 with a current toolchain", one_line(&e))
    };
    let mut linker = Linker::<Guest>::new(&engine);
    // The whole of WASI, so that every toolchain's imports resolve; the context
    // has no files and no sockets.
    wasmtime_wasi::p2::add_to_linker_async(&mut linker).map_err(fail)?;
    if internet {
        wasmtime_wasi_http::p2::add_only_http_to_linker_async(&mut linker).map_err(fail)?;
    }
    host::add_to_linker::<_, HasSelf<_>>(&mut linker, |g| g).map_err(fail)?;
    linker.instantiate_pre(&component).map_err(fail)?;
    Ok((engine, component, linker))
}

/// Says what is wrong with what the component imports and exports, before the
/// linker says it in its own words.
fn check(engine: &Engine, component: &Component, internet: bool) -> Result<(), String> {
    let ty = component.component_type();
    let mut host = false;
    let (mut http, mut other) = (Vec::new(), Vec::new());
    for (name, item) in ty.imports(engine) {
        let package = name.split('/').next().unwrap_or(name);
        if let Some(version) = name.strip_prefix(HOST) {
            if !version.starts_with("0.1.") || version != HOST_VERSION {
                return Err(format!(
                    "the component is built for kild:component {version} and this Kild has {HOST_VERSION}: update Kild if the component is newer, or build it with the SDK of this Kild"
                ));
            }
            host = true;
        } else if package == "wasi:http" {
            http.push(name.to_string());
        } else if !WASI.contains(&package) && !matches!(item.ty, ComponentItem::Type(_)) {
            other.push(name.to_string());
        }
    }
    if !other.is_empty() {
        return Err(format!(
            "the component imports {}, which Kild does not have for components: it has {HOST}{HOST_VERSION}, {} and, with the permission internet, wasi:http. Build it without that import, or use run.mode process",
            other.join(", "),
            WASI.join(", ")
        ));
    }
    if !http.is_empty() && !internet {
        return Err(format!(
            "the component imports {}, which is a way to the internet, and its package does not declare that. Add `- {{name: internet, values: [api.example.com]}}` with the hosts it needs under permissions in manifest.yaml, and pack it again; or build it without HTTP",
            http.join(", ")
        ));
    }
    if !host || !ty.exports(engine).any(|(name, _)| name.starts_with("wasi:cli/run@0.2.")) {
        return Err(format!(
            "the component is WebAssembly, but no Kild component: one exports wasi:cli/run and imports {HOST}{HOST_VERSION} (wit/kild-component). The Rust SDK does both"
        ));
    }
    Ok(())
}

// ---- what the guest has ----

struct Guest {
    wasi: WasiCtx,
    table: ResourceTable,
    http: WasiHttpCtx,
    out: Outbound,
    limits: Limits,
    calls: mpsc::Receiver<Asked>,
    running: Arc<Current>,
    ticker: Arc<Ticker>,
    /// While it computes, and not while it waits for a call.
    busy: Option<Running>,
    started: bool,
    stopping: bool,
    stop_at: watch::Sender<Option<Instant>>,
    cfg: Settings,
}

impl WasiView for Guest {
    fn ctx(&mut self) -> WasiCtxView<'_> {
        WasiCtxView { ctx: &mut self.wasi, table: &mut self.table }
    }
}

impl WasiHttpView for Guest {
    fn http(&mut self) -> WasiHttpCtxView<'_> {
        WasiHttpCtxView { hooks: &mut self.out, table: &mut self.table, ctx: &mut self.http }
    }
}

impl host::Host for Guest {
    async fn next(&mut self) -> wasmtime::Result<Option<Call>> {
        let forgotten = self.running.id.swap(0, Relaxed);
        if forgotten != 0 {
            answer(
                forgotten,
                INTERNAL,
                b"the component asked for its next call without answering this one: this is a bug in it",
            );
        }
        if !std::mem::replace(&mut self.started, true) {
            answer(0, 0, b"");
        }
        self.busy = None;
        self.stop_at.send_replace(None);
        let Some(Asked { id, method, body }) = self.calls.recv().await else {
            self.stopping = true;
            return Ok(None);
        };
        self.out.log.lines.store(0, Relaxed);
        *self.limits.refused.lock().unwrap() = None; // what it coped with before is not why it fails now
        self.busy = Some(self.ticker.enter());
        method.clone_into(&mut self.running.method.lock().unwrap());
        self.running.id.store(id, Relaxed);
        self.stop_at.send_replace(Some(Instant::now() + Duration::from_millis(self.cfg.call_timeout_ms)));
        Ok(Some(Call { id, method, body }))
    }

    fn reply(&mut self, id: u64, reply: Result<Vec<u8>, Failure>) -> wasmtime::Result<()> {
        if id == 0 || self.running.id.compare_exchange(id, 0, Relaxed, Relaxed).is_err() {
            return Err(wasmtime::Error::msg(format!(
                "the component answered call {id}, which is not the one it has: this is a bug in the component"
            )));
        }
        let max = self.cfg.max_message_bytes;
        match reply {
            Ok(body) if body.len() > max => answer(id, RESOURCE_EXHAUSTED, format!(
                "the component's answer has {} and Kild takes {}: ask it for less at once, or raise component.wasm.max_message",
                size(body.len() as u64), size(max as u64)
            ).as_bytes()),
            Ok(body) => answer(id, 0, &body),
            // 0 would be no error.
            Err(f) => answer(id, if (1..=16).contains(&f.code) { f.code } else { 2 }, cut(&f.message, max).as_bytes()),
        }
        Ok(())
    }

    fn log(&mut self, level: Level, message: String, attributes: String) -> wasmtime::Result<()> {
        let names = ["debug", "info", "warn", "error"];
        let own = names.iter().position(|n| *n == self.cfg.log_level).unwrap_or(1);
        if level as usize >= own {
            let message = cut(&message, self.cfg.log_line_bytes);
            self.out.log.line(
                names[level as usize],
                if attributes.is_empty() { message.into() } else { format!("{message}{ATTRIBUTES}{attributes}") },
            );
        }
        Ok(())
    }
}

/// What the whole component may have.
struct Limits {
    memory: u64,
    elements: usize,
    instances: usize,
    used: u64,
    used_elements: usize,
    /// Why it got no more, for when it then dies of it.
    refused: Arc<Mutex<Option<String>>>,
}

impl Limits {
    fn refuse(&self, why: String) -> wasmtime::Result<bool> {
        *self.refused.lock().unwrap() = Some(why);
        Ok(false)
    }
}

impl ResourceLimiter for Limits {
    fn memory_growing(&mut self, current: usize, desired: usize, _: Option<usize>) -> wasmtime::Result<bool> {
        let want = self.used.saturating_add(desired.saturating_sub(current) as u64);
        if want > self.memory {
            return self.refuse(format!(
                "the component ran out of memory: it asked for {} and may use {}. Make it use less, or raise component.wasm.memory",
                size(want),
                size(self.memory)
            ));
        }
        self.used = want;
        Ok(true)
    }

    fn table_growing(&mut self, current: usize, desired: usize, _: Option<usize>) -> wasmtime::Result<bool> {
        let want = self.used_elements.saturating_add(desired.saturating_sub(current));
        if want > self.elements {
            return self.refuse(format!(
                "the component asked for tables of {want} elements together and may have {}: build it smaller, or raise component.wasm.table_elements",
                self.elements
            ));
        }
        self.used_elements = want;
        Ok(true)
    }

    fn instances(&self) -> usize {
        self.instances
    }
    // An instance has a table and a memory, mostly.
    fn tables(&self) -> usize {
        self.instances
    }
    fn memories(&self) -> usize {
        self.instances
    }
}

/// Says why the component died, in terms of a setting where it can.
fn explain(e: &wasmtime::Error, instances: usize, handles: usize) -> End {
    if let Some(I32Exit(n)) = e.downcast_ref() {
        return end(INTERNAL, format!("the component stopped itself with exit code {n}"));
    }
    if let Some(ResourceTableError::Full) = e.downcast_ref() {
        return end(
            RESOURCE_EXHAUSTED,
            format!(
                "the component holds more than {handles} handles at once (requests, responses, streams, timers): drop the ones it is done with, or raise component.wasm.handles"
            ),
        );
    }
    let cause = e.root_cause().to_string();
    if cause.contains("limit exceeded") {
        return end(
            RESOURCE_EXHAUSTED,
            format!(
                "the component is made of more parts than it may have ({cause}): build it from fewer modules, or raise component.wasm.instances (now {instances})"
            ),
        );
    }
    match e.downcast_ref::<Trap>() {
        Some(Trap::UnreachableCodeReached) => end(INTERNAL, "the component crashed (a panic or an abort)"),
        Some(Trap::StackOverflow) => end(INTERNAL, "the component used up its stack: look for endless recursion"),
        Some(trap) => end(INTERNAL, format!("the component crashed: {trap}")),
        None => end(INTERNAL, format!("the component crashed: {}", one_line(e))),
    }
}

// ---- frames ----

struct Asked {
    id: u64,
    method: String,
    body: Vec<u8>,
}

/// The next frame, or None at the end.
fn frame(from: &mut impl Read, max: usize) -> std::io::Result<Option<Vec<u8>>> {
    let mut length = [0; 4];
    match from.read_exact(&mut length) {
        Err(e) if e.kind() == std::io::ErrorKind::UnexpectedEof => return Ok(None),
        read => read?,
    }
    let length = u32::from_be_bytes(length) as usize;
    if length > max {
        return Err(std::io::Error::other(format!("a message of {length} bytes is over the limit of {max}")));
    }
    let mut bytes = vec![0; length];
    from.read_exact(&mut bytes)?;
    Ok(Some(bytes))
}

/// Reads calls until stdin ends, or has something that is none.
fn read_calls(max: usize, to: &mpsc::Sender<Asked>) {
    let mut stdin = std::io::stdin().lock();
    // A path is a few dozen bytes; its length takes two.
    while let Ok(Some(bytes)) = frame(&mut stdin, max.saturating_add(10 + usize::from(u16::MAX))) {
        let Some(call) = parse(&bytes) else { return };
        if to.blocking_send(call).is_err() {
            return;
        }
    }
}

fn parse(bytes: &[u8]) -> Option<Asked> {
    let (id, rest) = bytes.split_first_chunk::<8>()?;
    let (length, rest) = rest.split_first_chunk::<2>()?;
    let (method, body) = rest.split_at_checked(u16::from_be_bytes(*length).into())?;
    Some(Asked { id: u64::from_be_bytes(*id), method: String::from_utf8(method.into()).ok()?, body: body.into() })
}

fn answer(id: u64, code: u32, body: &[u8]) {
    let mut head = [0; 16];
    head[..4].copy_from_slice(&(12 + body.len() as u32).to_be_bytes());
    head[4..12].copy_from_slice(&id.to_be_bytes());
    head[12..].copy_from_slice(&code.to_be_bytes());
    let mut out = std::io::stdout().lock();
    if out.write_all(&head).and_then(|()| out.write_all(body)).and_then(|()| out.flush()).is_err() {
        std::process::exit(0); // Kild is gone
    }
}

// ---- the log ----

/// The component's log, the way to wait until it is written, and the last
/// error in it.
fn log(cfg: &Settings) -> (Arc<CallLog>, Events, Arc<Mutex<String>>) {
    let (events, mut lines) = Events::channel();
    let (max_lines, max_line) = (cfg.log_lines, cfg.log_line_bytes);
    let last: Arc<Mutex<String>> = Arc::default();
    let to = last.clone();
    std::thread::spawn(move || {
        while let Some(event) = lines.blocking_recv() {
            match event {
                Event::Flush(done) => _ = done.send(()),
                Event::Log(line) => {
                    let waiting = line.project.lines.fetch_sub(1, Relaxed) - 1;
                    // Kild adds what it knows: which component, and when.
                    let mut out = Map::new();
                    // logs.rs names the setting for functions.
                    let text =
                        line.text.replace("logLinesPerCall in the runner's settings", "component.wasm.log_lines");
                    let (text, attributes) = text.split_once(ATTRIBUTES).unwrap_or((&text, ""));
                    match serde_json::from_str(if attributes.len() > max_line { "" } else { attributes }) {
                        Ok(Value::Object(all)) => out = all,
                        _ if !attributes.is_empty() => {
                            _ = out.insert("attributes".into(), cut(attributes, max_line).into())
                        }
                        _ => {}
                    }
                    if line.level == "error" {
                        let err = out.get("err").and_then(Value::as_str).map(|e| format!(": {e}")).unwrap_or_default();
                        *to.lock().unwrap() = format!("{text}{err}").split_whitespace().collect::<Vec<_>>().join(" ");
                    }
                    out.insert("level".into(), line.level.into());
                    out.insert("msg".into(), text.into());
                    let lost = if waiting == 0 { line.lost.swap(0, Relaxed) } else { 0 };
                    let mut all = Value::Object(out).to_string() + "\n";
                    if lost > 0 {
                        all += &(serde_json::json!({"level": "warn", "msg": format!("{lost} log lines are missing here: the component writes them faster than Kild can take them.")}).to_string() + "\n");
                    }
                    if std::io::stderr().write_all(all.as_bytes()).is_err() {
                        std::process::exit(0); // Kild is gone
                    }
                }
                _ => {}
            }
        }
    });
    let log = CallLog {
        events: events.clone(),
        function: "".into(),
        invocation: "".into(),
        trace: "".into(),
        span: "".into(),
        max_lines,
        max_line,
        lines: AtomicU64::new(0),
        // It shares this process with nobody.
        project: Arc::new(Project::new(100, 1, 0, 0)),
        lost: Arc::default(),
    };
    (Arc::new(log), events, last)
}
