//! The data channel: HTTP/2 without TLS on a unix socket (loopback TCP on
//! Windows). It checks who asks, admits the call and streams the answer; the
//! x-kild-fn-result trailer says how it ended.

use crate::cache::Settings;
use crate::call::{self, Answered, Room, Warm};
use crate::config::{Config, FunctionSpec};
use crate::control::{Events, Loaded};
use crate::egress::{Client, Outbound};
use crate::engine::{self, Function, Machine};
use crate::held::{FIELDS, WINDOW, sent};
use crate::limits::{LOOKUPS, Project, Stats, Total, size};
use crate::logs::CallLog;
use crate::result::{BUSY, FAILED, NOT_FOUND, Outcome, UNAUTHORIZED};
use crate::reuse::Idle;
use crate::sign::{self, Call, Verifier};
use crate::unix_ms;
use crate::world::Typed;
use bytes::Bytes;
use http::request::Parts;
use http::{HeaderMap, HeaderName, HeaderValue, Method, Request, Response, StatusCode, header};
use http_body::{Body, Frame};
use http_body_util::BodyExt;
use hyper::body::Incoming;
use std::collections::HashMap;
use std::convert::Infallible;
use std::future::Future;
use std::pin::Pin;
use std::sync::atomic::{AtomicU32, AtomicU64, Ordering::Relaxed};
use std::sync::{Arc, Mutex, RwLock, Weak};
use std::task::{Context, Poll, ready};
use std::time::Duration;
use tokio::io::{AsyncRead, AsyncWrite};
use tokio::sync::{OwnedSemaphorePermit, Semaphore, oneshot, watch};
use tokio::time::Instant;
use wasmtime::Engine;
use wasmtime_wasi_http::WasiBody;
use wasmtime_wasi_http::io::TokioIo;

pub const RESULT: &str = "x-kild-fn-result";
pub const ERROR: &str = "x-kild-fn-error";

fn threads() -> usize {
    std::thread::available_parallelism().map_or(2, |n| n.get()).max(2)
}

/// The threads that run guests and connections.
pub fn runtime() -> std::io::Result<tokio::runtime::Runtime> {
    tokio::runtime::Builder::new_multi_thread()
        .worker_threads(threads())
        .max_blocking_threads(2 * LOOKUPS as usize)
        .enable_all()
        .build()
}

pub struct Runner {
    pub cfg: Config,
    machine: Arc<Machine>,
    /// Its target, and that of the one below (cache.rs).
    pub targets: [String; 2],
    /// The one that counts fuel, once a function asks for it.
    counting: Mutex<Option<Arc<Machine>>>,
    pub idle: Arc<Idle>,
    pub memory: Arc<Total>,
    /// Turns for guests that compute without a pause: one thread fewer than
    /// there are, so that loops never keep connections and short calls waiting.
    pub busy: Arc<Semaphore>,
    pub client: Arc<Client>,
    pub events: Events,
    functions: RwLock<HashMap<String, Arc<Function>>>,
    verifier: Verifier,
    pool: Arc<Semaphore>,
    projects: Mutex<HashMap<String, Weak<Project>>>,
    compiling: Semaphore,
    /// The newest deploy of each function that is still under way.
    deploying: Mutex<HashMap<String, u64>>,
    deploys: AtomicU64,
    /// Turns true once; every open connection holds a receiver.
    draining: watch::Sender<bool>,
}

/// What a call got: its function, one of that function's own places, its log,
/// and where it runs.
type Admitted = (Arc<Function>, OwnedSemaphorePermit, Arc<CallLog>, Room);

impl Runner {
    pub fn new(cfg: Config, engine: Engine, client: Client, events: Events) -> Result<Arc<Runner>, String> {
        let machine = Machine::start(engine, &cfg, false);
        let targets = machine
            .target
            .clone()
            .map(|(settings, name)| [name, Settings { fuel: true, ..settings }.target().unwrap_or_default()]);
        Ok(Arc::new(Runner {
            targets: targets.unwrap_or_default(),
            machine,
            counting: Mutex::default(),
            idle: Arc::default(),
            memory: Arc::new(Total::new(cfg.max_memory_total)),
            busy: Arc::new(Semaphore::new(threads() - 1)),
            client: Arc::new(client),
            events,
            functions: RwLock::default(),
            verifier: Verifier::new(&cfg.key, cfg.max_age_ms, cfg.pool_wait_ms)?,
            pool: Arc::new(Semaphore::new(cfg.pool_slots as usize)),
            projects: Mutex::default(),
            compiling: Semaphore::new(cfg.compile_jobs),
            deploying: Mutex::default(),
            deploys: AtomicU64::new(0),
            draining: watch::Sender::new(false),
            cfg,
        }))
    }

    /// Loads a function and puts it in place of the version that serves.
    ///
    /// shortcut: compiling happens in this process, so a component made to
    /// blow up the compiler costs every function its memory; move it to a child
    /// process if maxArtifactBytes is ever raised for untrusted uploads.
    ///
    /// Compiling takes from microseconds to minutes, so deploys overtake each
    /// other: the order is that of the calls of this function, and a deploy
    /// that a newer one or a removal overtook changes nothing. Returns what the
    /// function answers.
    pub fn deploy(
        self: &Arc<Runner>,
        spec: FunctionSpec,
    ) -> impl Future<Output = Result<Loaded, String>> + Send + use<> {
        let (runner, id) = (self.clone(), spec.id.clone());
        let turn = self.deploys.fetch_add(1, Relaxed);
        self.deploying.lock().unwrap().insert(id.clone(), turn);
        async move {
            let loaded = runner.load(spec).await;
            let (loaded, old) = {
                let mut functions = runner.functions.write().unwrap();
                let mut deploying = runner.deploying.lock().unwrap();
                if deploying.get(&id) != Some(&turn) {
                    return Err("the function was deployed again or removed before this version was ready: nothing to do, the newer change counts".into());
                }
                deploying.remove(&id);
                let (new, unused) = loaded?;
                (Loaded { exports: new.exports(), unused }, functions.insert(id, Arc::new(new)))
            };
            // After the change: a call that ends from now on keeps no instance
            // of the old version (`keep`).
            if let Some(old) = old {
                runner.idle.forget(&old);
            }
            Ok(loaded)
        }
    }

    async fn load(self: &Arc<Runner>, spec: FunctionSpec) -> Result<(Function, String), String> {
        let _turn = self.compiling.acquire().await.map_err(|e| e.to_string())?;
        let old = self.functions.read().unwrap().get(&spec.id).cloned();
        let (runner, project) = (self.clone(), self.project(&spec.project));
        let loaded = tokio::task::spawn_blocking(move || {
            let machine = if spec.fuel > 0 { runner.counting()? } else { runner.machine.clone() };
            engine::load(machine, &runner.cfg, spec, project, old.as_deref())
        });
        loaded
            .await
            .map_err(|e| format!("Wasmtime failed while compiling the component ({e}): report it with the file"))?
    }

    fn counting(&self) -> Result<Arc<Machine>, String> {
        let mut counting = self.counting.lock().unwrap();
        if let Some(machine) = &*counting {
            return Ok(machine.clone());
        }
        let (engine, warnings) =
            engine::engine(&self.cfg, true).map_err(|e| format!("the engine that counts fuel did not start: {e}"))?;
        // Its component writes stderr to the server's log.
        warnings.iter().for_each(|w| eprintln!("the engine for functions with a fuel limit: {w}"));
        Ok(counting.insert(Machine::start(engine, &self.cfg, true)).clone())
    }

    /// A project's share; it lasts as long as one of its functions or calls.
    fn project(&self, id: &str) -> Arc<Project> {
        let mut projects = self.projects.lock().unwrap();
        if let Some(p) = projects.get(id).and_then(Weak::upgrade) {
            return p;
        }
        projects.retain(|_, p| p.strong_count() > 0);
        let c = &self.cfg;
        let p = Arc::new(Project::new(c.project_share, c.pool_slots, c.max_memory_total, c.memory_bytes));
        projects.insert(id.into(), Arc::downgrade(&p));
        p
    }

    pub fn remove(&self, id: &str) {
        let old = {
            let mut functions = self.functions.write().unwrap();
            self.deploying.lock().unwrap().remove(id);
            functions.remove(id)
        };
        self.client.data_api.remove(id);
        if let Some(old) = old {
            self.idle.forget(&old);
        }
    }

    /// Puts an instance aside for the next call, if its version still serves.
    pub fn keep(&self, f: &Arc<Function>, warm: Warm) {
        let functions = self.functions.read().unwrap();
        let _unused = match functions.get(&*f.id) {
            Some(now) if Arc::ptr_eq(now, f) => self.idle.put(f, warm, Duration::from_millis(self.cfg.reuse_idle_ms)),
            _ => Some(warm),
        };
        drop(functions);
    }

    /// A warm instance or places for a new one; waits for places up to
    /// poolWaitMs. The error says what was full.
    async fn room(&self, f: &Arc<Function>, log: &CallLog) -> Result<Room, String> {
        while f.reuse
            && let Some(warm) = self.idle.take(f)
        {
            let access = self.client.data_api.of(&f.id);
            if warm.fits(f, access.as_deref()) {
                return Ok(Room::Warm(warm));
            }
            if access.is_some_and(|a| !f.over_before(a.ends)) {
                f.cold(log, "its token for Kild's data API (KILD_TOKEN) ends before another call would surely be over: shorten the function's timeout (limits.timeoutMs), or raise functions.token.ttl");
            }
        }
        let project = &f.project;
        let until = Instant::now() + Duration::from_millis(self.cfg.pool_wait_ms);
        let waited = format!(
            "and none came free within {} ms (poolWaitMs): try again shortly, make calls faster",
            self.cfg.pool_wait_ms
        );
        let own = self.places(&project.slots, &project.waiting, project.max_slots, Some(project), f.weight, until);
        let own = own.await.ok_or_else(|| {
            format!(
                "all {} calls this project's functions may answer at once on this server are running, {waited}, or raise projectShare or poolSlots in the runner's settings",
                project.max_slots
            )
        })?;
        let slots = self.cfg.pool_slots;
        let shared = self.places(&self.pool, &self.idle.waiting, slots, None, f.weight, until);
        let shared = shared.await.ok_or_else(|| {
            format!("all {slots} slots of the runner are taken by running calls, {waited}, or raise poolSlots in the runner's settings")
        })?;
        Ok(Room::New((own, shared)))
    }

    /// Takes `n` of `slots`, from idle instances (of the project `of`, or any)
    /// if they have the last ones. At most `max` wait, so that who waits holds
    /// no more than who runs.
    async fn places(
        &self,
        slots: &Arc<Semaphore>,
        queue: &AtomicU32,
        max: u32,
        of: Option<&Arc<Project>>,
        n: u32,
        until: Instant,
    ) -> Option<OwnedSemaphorePermit> {
        if let Ok(p) = slots.clone().try_acquire_many_owned(n) {
            return Some(p);
        }
        let _waiting = self.idle.wait(queue, max)?;
        loop {
            if let Ok(p) = slots.clone().try_acquire_many_owned(n) {
                return Some(p);
            }
            if !self.idle.evict(of) {
                break;
            }
        }
        tokio::time::timeout_at(until, slots.clone().acquire_many_owned(n)).await.ok()?.ok()
    }

    /// Lets running calls finish and their answers leave, up to the drain time.
    pub async fn drain(&self) {
        self.draining.send_replace(true);
        // A connection ends with its last answer.
        _ = tokio::time::timeout(Duration::from_millis(self.cfg.drain_ms), self.draining.closed()).await;
        self.events.flush().await;
    }

    /// Serves one connection. Flow control is per call: a guest that never
    /// reads its request holds back its own upload and no other, because the
    /// connection's window is far above what all streams may hold.
    pub fn serve<S: AsyncRead + AsyncWrite + Unpin + Send + 'static>(
        self: Arc<Runner>,
        stream: S,
    ) -> impl Future<Output = ()> + Send {
        // Taken before the first poll, so that a drain waits for this one too.
        let draining = self.draining.subscribe();
        self.connection(stream, draining)
    }

    async fn connection<S: AsyncRead + AsyncWrite + Unpin + Send + 'static>(
        self: Arc<Runner>,
        stream: S,
        mut draining: watch::Receiver<bool>,
    ) {
        let runner = self.clone();
        let service = hyper::service::service_fn(move |req| {
            let runner = runner.clone();
            async move {
                let head = req.method() == Method::HEAD;
                let mut res = runner.handle(req).await;
                if head {
                    // A body would break the stream, also that of a refusal.
                    *res.body_mut() = Reply::Empty;
                }
                Ok::<_, Infallible>(res)
            }
        });
        let streams = self.cfg.pool_slots.saturating_mul(2).saturating_add(256);
        let conn = hyper::server::conn::http2::Builder::new(Spawn)
            .initial_stream_window_size(WINDOW)
            .initial_connection_window_size((1 << 31) - 1)
            // Over what may run and wait, so that a full pool answers "busy".
            .max_concurrent_streams(streams)
            // Only Kild connects. Its clients may all go away at once, and that
            // must not end the connection every other call is on.
            .max_pending_accept_reset_streams(streams as usize)
            .max_header_list_size(1 << 20)
            .serve_connection(TokioIo::new(stream), service);
        tokio::pin!(conn);
        tokio::select! {
            _ = conn.as_mut() => return,
            _ = draining.wait_for(|d| *d) => conn.as_mut().graceful_shutdown(),
        }
        _ = conn.await;
    }

    /// Finds a call's function and a place to run it, or says why there is none.
    #[allow(clippy::result_large_err)] // the refusal is the response itself
    async fn admit(&self, call: &Call, parts: &Parts) -> Result<Admitted, Response<Reply>> {
        let Some(f) = self.functions.read().unwrap().get(&call.id).cloned() else {
            return Err(refuse(
                404,
                Outcome::failed(NOT_FOUND, format!("the runner has no function {}: deploy it again", call.id)),
            ));
        };
        let later = self.later();
        let Ok(own) = f.slots.clone().try_acquire_owned() else {
            return Err(busy(
                429,
                later,
                Outcome::failed(
                    BUSY,
                    format!(
                        "all {} calls this function may answer at once are running: try again shortly, make calls faster, or raise its concurrency (limits.concurrency)",
                        f.concurrency
                    ),
                ),
            ));
        };
        let (trace, span) = trace(&parts.headers);
        let log = Arc::new(CallLog {
            events: self.events.clone(),
            function: f.id.clone(),
            invocation: call.invocation.as_str().into(),
            trace,
            span,
            max_lines: self.cfg.log_lines_per_call,
            max_line: self.cfg.log_line_bytes,
            lines: AtomicU64::new(0),
            project: f.project.clone(),
            lost: f.lost.clone(),
        });
        let room = match self.room(&f, &log).await {
            Ok(room) => room,
            Err(why) => {
                // Once a second: a full pool refuses many calls.
                let now = unix_ms();
                if now.saturating_sub(f.told_full.load(Relaxed)) >= 1000 {
                    f.told_full.store(now, Relaxed);
                    log.line("warn", format!("Kild refused a call with 503: {why}."));
                }
                return Err(busy(503, later, Outcome { log_lines: log.count(), ..Outcome::failed(BUSY, why) }));
            }
        };
        Ok((f, own, log, room))
    }

    /// Seconds after which a refused call may find a place.
    fn later(&self) -> u64 {
        self.cfg.pool_wait_ms.div_ceil(1000).max(1)
    }

    async fn handle(self: Arc<Runner>, req: Request<Incoming>) -> Response<Reply> {
        let (mut parts, body) = req.into_parts();
        let now = unix_ms();
        let unauthorized = |why: String| {
            refuse(401, Outcome::failed(UNAUTHORIZED, format!("the request is not a new one signed by Kild: {why}")))
        };
        let call = match self.verifier.verify(&parts, now) {
            Ok(call) => call,
            Err(why) => return unauthorized(why),
        };
        let (f, own, log, room) = loop {
            let let_in = match self.admit(&call, &parts).await {
                Ok(let_in) => let_in,
                Err(refusal) => return refusal,
            };
            // It may have waited: a function that was removed meanwhile, or has
            // a stricter policy now, must not run as it was.
            if self.functions.read().unwrap().get(&call.id).is_some_and(|now| Arc::ptr_eq(now, &let_in.0)) {
                break let_in;
            }
        };
        if let Err(why) = self.verifier.first(&call, now) {
            return unauthorized(why);
        }

        let out = Outbound {
            client: self.client.clone(),
            policy: f.policy.clone(),
            slots: f.outbound.clone(),
            project: f.project.clone(),
            stats: Arc::new(Stats::default()),
            log,
        };
        clean_request(&mut parts.headers, &f.trigger_token);
        parts.uri = call::public_uri(&parts);
        let head = parts.method == Method::HEAD;
        // The signature covers the trigger, so nobody else gets a typed call.
        let typed = match call.trigger.as_str() {
            "schedule" => f.world.schedule.map(Typed::Schedule),
            "queue" => f.world.queue.map(Typed::Queue),
            _ => None,
        };
        let timeout = if call.timeout.is_zero() { f.timeout } else { call.timeout.min(f.timeout) };
        let guest = Request::from_parts(parts, call::unsync(body));

        let (answer, answered) = oneshot::channel::<Answered>();
        let (finish, finished) = oneshot::channel::<Outcome>();
        let later = self.later();
        let runner = self.clone();
        // Its own task: a panic in it ends this call and nothing else. When the
        // client goes away the reply is dropped, and the call stops with it.
        let task = Task(tokio::spawn(async move {
            let outcome = call::run(&runner, &f, room, out, typed, guest, timeout, answer).await;
            drop(own);
            _ = finish.send(outcome);
        }));

        let res = match answered.await {
            Ok(Ok(res)) => res,
            Ok(Err(code)) => {
                let o = outcome(finished).await;
                let error = if o.error.is_empty() {
                    format!("the function answered with an error instead of a response: {code}")
                } else {
                    o.error
                };
                return refuse(502, Outcome { word: FAILED, error, ..o });
            }
            Err(_) => {
                let o = outcome(finished).await;
                return match o.word {
                    "" => refuse(
                        502,
                        Outcome {
                            word: FAILED,
                            error: "the function returned without answering: it must set a response for every request"
                                .into(),
                            ..o
                        },
                    ),
                    crate::result::TIMEOUT => refuse(504, o),
                    BUSY => busy(503, later, o),
                    _ => refuse(502, o),
                };
            }
        };
        let (mut parts, body) = res.into_parts();
        if parts.status.is_informational() {
            return refuse(
                502,
                Outcome::failed(
                    FAILED,
                    format!(
                        "the function answered with status {}, which only a server may send: use 200 to 599",
                        parts.status.as_u16()
                    ),
                ),
            );
        }
        let ours: Vec<HeaderName> = parts.headers.keys().filter(|k| is_ours(k)).cloned().collect();
        ours.iter().for_each(|k| _ = parts.headers.remove(k));
        if let Err(why) = small(&mut parts.headers, "headers") {
            return refuse(502, Outcome::failed(FAILED, why));
        }
        let status = parts.status.as_u16();
        if head || parts.status == StatusCode::NO_CONTENT || parts.status == StatusCode::NOT_MODIFIED {
            // No body, so no trailer can follow: the result is a header. What the
            // function writes anyway is read and thrown away.
            let mut body = body;
            let ignore = async { while let Some(Ok(_)) = body.frame().await {} };
            let ((), o) = tokio::join!(ignore, outcome(finished));
            if !o.word.is_empty() {
                return refuse(if o.word == crate::result::TIMEOUT { 504 } else { 502 }, o);
            }
            parts.headers.insert(RESULT, value(&o, status));
            return Response::from_parts(parts, Reply::Empty);
        }
        Response::from_parts(
            parts,
            Reply::Stream(Box::new(Stream {
                body: Some(body),
                broken: None,
                trailers: HeaderMap::new(),
                finished,
                status,
                _task: task,
            })),
        )
    }
}

async fn outcome(finished: oneshot::Receiver<Outcome>) -> Outcome {
    finished.await.unwrap_or_else(|_| lost())
}

fn lost() -> Outcome {
    Outcome::failed(
        FAILED,
        "the runner broke while running the function: a bug in Kild or Wasmtime, please report it with the runner's log",
    )
}

fn is_ours(name: &HeaderName) -> bool {
    name.as_str().starts_with("x-kild-fn-")
}

/// Too large an answer would end the connection and every call on it.
fn small(headers: &mut HeaderMap, what: &str) -> Result<(), String> {
    // Go counts each name in it, and nobody needs it: HTTP/2 has no use for it.
    headers.remove(header::TRAILER);
    if sent(headers) <= FIELDS {
        return Ok(());
    }
    Err(format!(
        "the {what} of the function's response take {} when sent and may take {}, where a name counts again for each of its values: send fewer or shorter ones",
        size(sent(headers) as u64),
        size(FIELDS as u64)
    ))
}

/// Takes out what the function must not see or believe: the signed headers,
/// and trigger headers without the deployment's token (D93).
fn clean_request(headers: &mut HeaderMap, token: &str) {
    let sent = headers.get("x-kild-trigger-token").map(|v| v.as_bytes().to_vec());
    let trusted = !token.is_empty() && sent.is_some_and(|t| sign::same(&t, token.as_bytes()));
    let gone: Vec<HeaderName> = headers
        .keys()
        .filter(|k| is_ours(k) || (!trusted && k.as_str().starts_with("x-kild-trigger")))
        .cloned()
        .collect();
    gone.iter().for_each(|k| _ = headers.remove(k));
    // HTTP/2 splits cookies; a function expects one header (RFC 9113, 8.2.3).
    let cookies: Vec<&[u8]> = headers.get_all(header::COOKIE).iter().map(HeaderValue::as_bytes).collect();
    if cookies.len() > 1
        && let Ok(all) = HeaderValue::from_bytes(&cookies.join(&b"; "[..]))
    {
        headers.insert(header::COOKIE, all);
    }
}

/// The trace and span ids of a W3C traceparent.
fn trace(headers: &HeaderMap) -> (Arc<str>, Arc<str>) {
    let hex = |s: &str, n| s.len() == n && s.bytes().all(|b| b.is_ascii_hexdigit());
    let parts: Vec<&str> = headers.get("traceparent").and_then(|v| v.to_str().ok()).unwrap_or("").split('-').collect();
    match parts[..] {
        [_, t, s, ..] if hex(t, 32) && hex(s, 16) => (t.into(), s.into()),
        _ => ("".into(), "".into()),
    }
}

fn value(o: &Outcome, status: u16) -> HeaderValue {
    HeaderValue::from_str(&o.encode(status)).expect("base64 is a header value")
}

/// An answer the runner gives in the function's place.
fn refuse(status: u16, o: Outcome) -> Response<Reply> {
    Response::builder()
        .status(status)
        .header(ERROR, o.word)
        .header(RESULT, value(&o, status))
        .header(header::CONTENT_TYPE, "text/plain; charset=utf-8")
        .body(Reply::Text(Some(format!("{}\n", o.error).into())))
        .expect("a valid response")
}

/// The function did not run: the same call may come again in `later` seconds.
fn busy(status: u16, later: u64, o: Outcome) -> Response<Reply> {
    let mut res = refuse(status, o);
    res.headers_mut().insert(header::RETRY_AFTER, later.into());
    res
}

/// Runs hyper's work on tokio.
#[derive(Clone)]
struct Spawn;
impl<F: Future<Output: Send> + Send + 'static> hyper::rt::Executor<F> for Spawn {
    fn execute(&self, f: F) {
        tokio::spawn(f);
    }
}

struct Task(tokio::task::JoinHandle<()>);
impl Drop for Task {
    fn drop(&mut self) {
        self.0.abort();
    }
}

pub enum Reply {
    Empty,
    Text(Option<Bytes>),
    Stream(Box<Stream>),
}

/// The function's body, then the trailer with how the call ended: it comes
/// when the function has returned.
pub struct Stream {
    body: Option<WasiBody>,
    broken: Option<String>,
    trailers: HeaderMap,
    finished: oneshot::Receiver<Outcome>,
    status: u16,
    _task: Task,
}

impl Body for Reply {
    type Data = Bytes;
    type Error = Infallible;

    fn poll_frame(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<Option<Result<Frame<Bytes>, Infallible>>> {
        let s = match &mut *self {
            Reply::Empty => return Poll::Ready(None),
            Reply::Text(t) => return Poll::Ready(t.take().map(|t| Ok(Frame::data(t)))),
            Reply::Stream(s) => s,
        };
        while let Some(body) = &mut s.body {
            match ready!(Pin::new(body).poll_frame(cx)) {
                Some(Ok(frame)) => match frame.into_data() {
                    Ok(data) => return Poll::Ready(Some(Ok(Frame::data(data)))),
                    Err(frame) => s.trailers.extend(frame.into_trailers().unwrap_or_default()),
                },
                Some(Err(e)) => {
                    s.broken = Some(e.to_string());
                    s.body = None;
                }
                None => s.body = None,
            }
        }
        let mut o = ready!(Pin::new(&mut s.finished).poll(cx)).unwrap_or_else(|_| lost());
        if let (Some(e), true) = (s.broken.take(), o.word.is_empty()) {
            o.word = FAILED;
            o.error =
                format!("the function stopped in the middle of its response ({e}): it must finish the body it started");
        }
        let mut trailers = std::mem::take(&mut s.trailers);
        let ours: Vec<HeaderName> = trailers.keys().filter(|k| is_ours(k)).cloned().collect();
        ours.iter().for_each(|k| _ = trailers.remove(k));
        if let Err(why) = small(&mut trailers, "trailers") {
            trailers.clear();
            if o.word.is_empty() {
                (o.word, o.error) = (FAILED, why);
            }
        }
        trailers.insert(RESULT, value(&o, s.status));
        *self = Reply::Empty;
        Poll::Ready(Some(Ok(Frame::trailers(trailers))))
    }

    fn is_end_stream(&self) -> bool {
        matches!(self, Reply::Empty)
    }
}
