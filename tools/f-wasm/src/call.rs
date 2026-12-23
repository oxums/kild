//! One call: its store and instance (new, or warm: reuse.rs), its limits, and
//! what became of it.

use crate::config::Access;
use crate::data_api;
use crate::engine::{Function, Host, Http, one_line};
use crate::held::{FIELDS, Held, unfinished};
use crate::limits::{Limits, Stats, size};
use crate::logs::{CallLog, Output};
use crate::result::{BUSY, FAILED, Outcome, TIMEOUT};
use crate::server::Runner;
use crate::world::{self, Said, Typed};
use bytes::Bytes;
use http::{Request, Response, Uri};
use http_body::{Body, Frame};
use http_body_util::{BodyExt, Full};
use std::future::poll_fn;
use std::pin::Pin;
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering::Relaxed};
use std::task::{Context, Poll, ready};
use std::time::{Duration, Instant};
use tokio::sync::{AcquireError, OwnedSemaphorePermit, Semaphore, oneshot};
use wasmtime::component::{Instance, ResourceTable, ResourceTableError};
use wasmtime::{CallHook, PoolConcurrencyLimitError, Store, Trap, UpdateDeadline, WasmBacktrace};
use wasmtime_wasi::{I32Exit, WasiCtx};
use wasmtime_wasi_http::p2::bindings::http::types::Scheme;
use wasmtime_wasi_http::{WasiBody, WasiHttpCtx, WasiHttpView};

/// The function's answer: its response, or its own word for an error.
pub type Answered = Result<Response<WasiBody>, String>;

/// One call's places: in its project's share and in the pool.
pub type Places = (OwnedSemaphorePermit, OwnedSemaphorePermit);

/// What a call runs in.
pub enum Room {
    Warm(Warm),
    New(Places),
}

/// A store with its instance. It is dropped before its places are given back:
/// the pool must have room again when somebody else gets them.
pub struct Warm {
    store: Store<Host>,
    instance: Option<Instance>,
    ticked: Arc<AtomicBool>,
    calls: u32,
    /// When the KILD_TOKEN in its environment ends; None: it has none.
    token_ends: Option<u64>,
    _places: Places,
}

/// Runs `f` and sends its answer the moment it has one. Returns when the
/// function returned, failed or ran out of time.
#[allow(clippy::too_many_arguments)]
pub async fn run(
    runner: &Runner,
    f: &Arc<Function>,
    room: Room,
    out: crate::egress::Outbound,
    typed: Option<Typed>,
    req: Request<WasiBody>,
    timeout: Duration,
    answer: oneshot::Sender<Answered>,
) -> Outcome {
    let started = Instant::now();
    let (stats, log) = (out.stats.clone(), out.log.clone());
    let _ticking = f.machine.ticker.enter();
    let warm = Warm::ready(runner, f, room, out, &req);
    let ticked = warm.ticked.clone();
    let call = Box::pin(instance(f, warm, typed, req, answer));
    let done = tokio::time::timeout(timeout, Fair { call, ticked, busy: runner.busy.clone(), turn: None }).await;
    let outcome = match done {
        // Only here an instance is whole: after an error or a timeout its store
        // is gone already.
        Ok(Ok((mut warm, answered))) => {
            warm.store.data().prints.iter().for_each(Output::finish);
            if f.reuse && answered && warm.may_serve_again(runner, f, &log) {
                runner.keep(f, warm);
            }
            Outcome::default()
        }
        Ok(Err(e)) => explain(&e, f, &stats),
        Err(_) => Outcome::failed(
            TIMEOUT,
            format!(
                "the function did not finish within {}: make it faster, or raise its timeout (limits.timeoutMs, up to the runner's maxTimeoutMs)",
                seconds(timeout)
            ),
        ),
    };
    Outcome { duration_ms: started.elapsed().as_millis() as u64, log_lines: log.count(), ..outcome.with_usage(&stats) }
}

fn seconds(d: Duration) -> String {
    format!("{} s", d.as_millis() as f64 / 1000.0)
}

/// The most a guest may hand over in one call to the host: twice what a write
/// to a body or a set of headers takes. A request's address and method have no
/// other limit.
const HOSTCALL: usize = 128 << 10;
/// Handles a call may have at once; one more for each so many bytes of memory.
const HANDLES: usize = 1024;
const HANDLE_FOR: u64 = 256 << 10;
/// The most random bytes for one call.
const RANDOM: u64 = 1 << 20;

impl Warm {
    /// A new store, or the warm one with everything of its last call replaced.
    fn ready(
        runner: &Runner,
        f: &Arc<Function>,
        room: Room,
        out: crate::egress::Outbound,
        req: &Request<WasiBody>,
    ) -> Warm {
        let held = Held::new(req, out.stats.clone());
        let mut warm = match room {
            Room::New(places) => Warm::new(runner, f, places, out, held),
            Room::Warm(mut warm) => {
                let host = warm.store.data_mut();
                host.prints.iter().for_each(|p| p.next(out.log.clone()));
                host.limits.next(out.stats.clone());
                (host.held, host.out) = (held, out);
                warm.ticked.store(false, Relaxed);
                warm
            }
        };
        warm.store.set_hostcall_fuel(HOSTCALL);
        warm.store.set_epoch_deadline(1);
        if f.fuel > 0 {
            warm.store.set_fuel(f.fuel).expect("a function with a fuel limit has the engine that counts it");
        }
        warm
    }

    fn new(runner: &Runner, f: &Arc<Function>, places: Places, out: crate::egress::Outbound, held: Held) -> Warm {
        let prints = [Output::new("info", out.log.clone()), Output::new("error", out.log.clone())];
        let mut wasi = WasiCtx::builder();
        wasi.envs(&f.env)
            .stdout(prints[0].clone())
            .stderr(prints[1].clone())
            .allow_tcp(false)
            .allow_udp(false)
            .allow_ip_name_lookup(false)
            .max_random_size(RANDOM);
        let access = runner.client.data_api.of(&f.id);
        if let Some(a) = &access {
            for (name, value) in [("KILD_TOKEN", a.token.0.as_str()), ("KILD_API", data_api::URL)] {
                // A variable the function was given under this name stays what it is.
                if !f.env.iter().any(|(k, _)| k == name) {
                    wasi.env(name, value);
                }
            }
        }
        let mut table = ResourceTable::new();
        table.set_max_capacity(((f.memory / HANDLE_FOR) as usize).max(HANDLES));
        let mut http = WasiHttpCtx::new();
        http.set_field_size_limit(FIELDS);
        let limits = Limits::new(
            f.memory,
            runner.cfg.table_elements,
            f.project.clone(),
            runner.memory.clone(),
            Arc::downgrade(&runner.idle),
            out.stats.clone(),
        );
        let host =
            Host { of: f.clone(), wasi: wasi.build(), table, http, vars: Arc::default(), limits, prints, held, out };
        let mut store = Store::new(&f.machine.engine, host);
        store.limiter(|h| &mut h.limits);
        let ticked = Arc::new(AtomicBool::new(false));
        let (tick, fuel) = (ticked.clone(), f.fuel);
        store.epoch_deadline_callback(move |cx| {
            tick.store(true, Relaxed);
            // A call that runs out of time never comes back to say what it used.
            // It is a lower bound: a loop writes its counter down only when it ends.
            used(&cx.data().out.stats, fuel, cx.get_fuel());
            Ok(UpdateDeadline::Yield(1))
        });
        store.call_hook(|mut cx, hook| {
            if matches!(hook, CallHook::ReturningFromHost) {
                let host = cx.data_mut();
                host.held.now = 0;
                host.limits.hold(host.held.count(&mut host.table))?;
            }
            Ok(())
        });
        let token_ends = access.map(|a| a.ends);
        Warm { store, instance: None, ticked, calls: 0, token_ends, _places: places }
    }

    /// Whether the next call may have it. Its environment stays as it was when
    /// it started: the token in there must outlast the call, and one that was
    /// given or taken away since then takes a new instance.
    pub fn fits(&self, f: &Function, access: Option<&Access>) -> bool {
        match (self.token_ends, access) {
            (None, None) => true,
            (Some(ends), Some(_)) => f.over_before(ends),
            _ => false,
        }
    }

    /// Whether the next call may have this instance, after one that went well.
    fn may_serve_again(&mut self, runner: &Runner, f: &Function, log: &CallLog) -> bool {
        self.calls += 1;
        let host = self.store.data_mut();
        let cold = if matches!(f.http, Http::P3(_)) {
            Some("components for WASI 0.3 always start fresh")
        } else if unfinished(&mut host.table) {
            Some(
                "it returned with a request, a response or a body still open: drop them (in Rust they drop by themselves, elsewhere call their dispose or finish)",
            )
        } else {
            None
        };
        if let Some(why) = cold {
            f.cold(log, why);
            return false;
        }
        host.held.over();
        let held = host.held.count(&mut host.table);
        host.limits.hold(held).is_ok()
            && self.calls < runner.cfg.reuse_max_requests
            && host.limits.percent() < runner.cfg.reuse_memory_percent.into()
            && host.out.stats.refused.lock().unwrap().is_none()
    }
}

fn used(stats: &Stats, limit: u64, left: wasmtime::Result<u64>) {
    if let (true, Ok(left)) = (limit > 0, left) {
        stats.fuel.store(limit.saturating_sub(left), Relaxed);
    }
}

/// The call itself. Gives the instance back, and whether it answered; an error
/// drops it with everything it had.
async fn instance(
    f: &Function,
    mut warm: Warm,
    typed: Option<Typed>,
    req: Request<WasiBody>,
    answer: oneshot::Sender<Answered>,
) -> wasmtime::Result<(Warm, bool)> {
    let answered = Arc::new(AtomicBool::new(false));
    let done = guest(f, &mut warm, typed, req, answer, answered.clone()).await;
    used(&warm.store.data().out.stats, f.fuel, warm.store.get_fuel());
    done?;
    Ok((warm, answered.load(Relaxed)))
}

async fn guest(
    f: &Function,
    warm: &mut Warm,
    typed: Option<Typed>,
    req: Request<WasiBody>,
    answer: oneshot::Sender<Answered>,
    answered: Arc<AtomicBool>,
) -> wasmtime::Result<()> {
    let mut store = &mut warm.store;
    let instance = match warm.instance {
        Some(instance) => instance,
        None => *warm.instance.insert(f.pre.instantiate_async(&mut store).await?),
    };
    if let Some(typed) = typed {
        let body = whole(store, f, req.into_body()).await?;
        // Every byte goes into the guest, and an id may come back.
        store.set_hostcall_fuel(HOSTCALL.max(2 * body.len()));
        let res = world::call(store, &instance, typed, &body).await?;
        answered.store(true, Relaxed);
        _ = answer.send(Ok(res.map(|b| Full::new(b).map_err(|e| match e {}).boxed_unsync())));
        return Ok(());
    }
    match &f.http {
        Http::P2(proxy) => {
            let scheme =
                if req.uri().scheme() == Some(&http::uri::Scheme::HTTPS) { Scheme::Https } else { Scheme::Http };
            let mut http = store.data_mut().http();
            let req = http.new_incoming_request(scheme, req)?;
            let param = http.new_response_outparam_from_callback(move |res| {
                answered.store(res.is_ok(), Relaxed);
                _ = answer.send(res.map_err(|code| format!("{code:?}")));
            })?;
            let proxy = proxy.load(&mut store, &instance)?;
            proxy.wasi_http_incoming_handler().call_handle(&mut store, req, param).await
        }
        Http::P3(service) => {
            let service = service.load(&mut store, &instance)?;
            let (req, _) = wasmtime_wasi_http::p3::Request::from_http(store.data_mut().http().hooks, req);
            store
                .run_concurrent(async |access| -> wasmtime::Result<()> {
                    let res = match service.handle(access, req).await? {
                        Ok(res) => access.with(|store| res.into_http(store, async { Ok(()) }))?,
                        Err(code) => {
                            _ = answer.send(Err(format!("{code:?}")));
                            return Ok(());
                        }
                    };
                    // The guest writes the body while this store is driven, so
                    // stay until the body is over and its tasks are done.
                    let (over, wait) = oneshot::channel();
                    _ = answer.send(Ok(res.map(|inner| Watched { inner, _over: over }.boxed_unsync())));
                    _ = wait.await;
                    poll_fn(|cx| access.poll_no_interesting_tasks(cx)).await;
                    Ok(())
                })
                .await?
        }
    }
}

/// Reads the body of a typed call. It is held once as it came and once as what
/// the guest gets, and both count.
async fn whole(store: &mut Store<Host>, f: &Function, mut body: WasiBody) -> wasmtime::Result<Vec<u8>> {
    let mut all = Vec::new();
    while let Some(frame) = body.frame().await {
        let Ok(data) = frame.map_err(|e| Said(format!("reading the call: {e}")))?.into_data() else { continue };
        if (all.len() + data.len()) as u64 > f.memory {
            return Err(Said(format!(
                "the batch is larger than the function's memory ({}): take fewer messages at once, or raise its memory limit (limits.memoryMb)",
                size(f.memory)
            ))
            .into());
        }
        all.extend_from_slice(&data);
        let host = store.data_mut();
        host.held.add(3 * data.len() as u64);
        host.limits.hold(host.held.count(&mut host.table))?;
    }
    Ok(all)
}

/// Runs a call. One that computed until the engine's clock stopped it has to
/// take a turn for its next piece, which lasts until the clock stops it again
/// or it waits for something.
struct Fair<F> {
    call: Pin<Box<F>>,
    ticked: Arc<AtomicBool>,
    busy: Arc<Semaphore>,
    turn: Option<Pin<Box<Turn>>>,
}

type Turn = dyn Future<Output = Result<OwnedSemaphorePermit, AcquireError>> + Send;

impl<F: Future> Future for Fair<F> {
    type Output = F::Output;
    fn poll(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<F::Output> {
        let _turn = match &mut self.turn {
            Some(turn) => Some(ready!(turn.as_mut().poll(cx))),
            None => None,
        };
        let done = self.call.as_mut().poll(cx);
        let again = self.ticked.swap(false, Relaxed);
        self.turn = again.then(|| Box::pin(self.busy.clone().acquire_owned()) as Pin<Box<Turn>>);
        done
    }
}

/// A body that tells when it was read or given up: `_over` drops with it.
struct Watched {
    inner: WasiBody,
    _over: oneshot::Sender<()>,
}

impl Body for Watched {
    type Data = Bytes;
    type Error = wasmtime_wasi_http::Error;
    fn poll_frame(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<Option<Result<Frame<Bytes>, Self::Error>>> {
        Pin::new(&mut self.inner).poll_frame(cx)
    }
}

/// Says why a call died, in terms of the function's settings where it can.
fn explain(e: &wasmtime::Error, f: &Function, stats: &Stats) -> Outcome {
    // A refused allocation the guest coped with is no failure.
    if matches!(e.downcast_ref(), Some(I32Exit(0))) {
        return Outcome::default();
    }
    if let Some(why) = stats.refused.lock().unwrap().take() {
        return Outcome::failed(FAILED, why);
    }
    if let Some(Said(why)) = e.downcast_ref() {
        return Outcome::failed(FAILED, why.as_str());
    }
    if e.is::<PoolConcurrencyLimitError>() {
        return Outcome::failed(
            BUSY,
            format!(
                "the runner has no room for another call ({e}). Try again shortly, or raise poolSlots in the runner's settings"
            ),
        );
    }
    if let Some(I32Exit(n)) = e.downcast_ref() {
        return Outcome::failed(FAILED, format!("the function stopped itself with exit code {n}: see its logs"));
    }
    if let Some(ResourceTableError::Full) = e.downcast_ref() {
        return Outcome::failed(
            FAILED,
            "the function holds too many handles at once (requests, responses, headers, streams, timers): drop the ones it is done with, or raise its memory limit (limits.memoryMb), which also raises this one",
        );
    }
    // Wasmtime's own type for this is private.
    if e.root_cause().to_string().contains("fuel allocated for hostcalls") {
        return Outcome::failed(
            FAILED,
            format!(
                "the function handed over more than {} in one call to the runner (a header, an address or one write): use shorter ones, or write in smaller pieces",
                size(HOSTCALL as u64)
            ),
        );
    }
    let mut why = match e.downcast_ref::<Trap>() {
        Some(Trap::OutOfFuel) => format!(
            "the function used up its fuel: one call may compute {} units, about one for each instruction. Look for a loop that does not end or work that grows with its input, or raise limits.fuel (fuelDefault in the runner's settings, if the function sets none)",
            f.fuel
        ),
        Some(Trap::UnreachableCodeReached) => "the function crashed (a panic or an abort): see its logs".to_string(),
        Some(Trap::StackOverflow) => "the function used up its stack: look for endless recursion".to_string(),
        Some(trap) => format!("the function crashed: {trap}"),
        None => return Outcome::failed(FAILED, format!("the function failed: {}", one_line(e))),
    };
    if let Some(at) = e.downcast_ref::<WasmBacktrace>() {
        let names: Vec<_> = at.frames().iter().filter_map(|f| f.func_name()).take(5).map(str::to_string).collect();
        if !names.is_empty() {
            why += &format!(". It was in {}", names.join(" < "));
        }
    }
    Outcome::failed(FAILED, why)
}

/// The function sees the address its client used, not the socket's.
pub fn public_uri(req: &http::request::Parts) -> Uri {
    let scheme = match req.headers.get("x-forwarded-proto").and_then(|v| v.to_str().ok()) {
        Some("https") => "https",
        _ => "http",
    };
    let host = req.uri.authority().map(|a| a.as_str().to_string());
    let host = host
        .or_else(|| Some(req.headers.get("host")?.to_str().ok()?.to_string()))
        .unwrap_or_else(|| "localhost".into());
    let path = req.uri.path_and_query().map_or("/", |p| p.as_str());
    let built = Uri::builder().scheme(scheme).authority(host).path_and_query(path).build();
    built.unwrap_or_else(|_| Uri::from_static("http://localhost/"))
}

pub fn unsync<B>(body: B) -> WasiBody
where
    B: Body<Data = Bytes> + Send + 'static,
    B::Error: Into<wasmtime_wasi_http::Error>,
{
    body.map_err(Into::into).boxed_unsync()
}
