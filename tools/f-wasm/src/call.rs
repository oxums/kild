//! One call: a fresh store and instance, its limits, and what became of it.

use crate::engine::{Function, Host, Pre, one_line};
use crate::held::{FIELDS, Held};
use crate::limits::{Limits, Stats, size};
use crate::logs::Output;
use crate::result::{BUSY, FAILED, Outcome, TIMEOUT};
use crate::server::Runner;
use bytes::Bytes;
use http::{Request, Response, Uri};
use http_body::{Body, Frame};
use http_body_util::BodyExt;
use std::future::poll_fn;
use std::pin::Pin;
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering::Relaxed};
use std::task::{Context, Poll, ready};
use std::time::{Duration, Instant};
use tokio::sync::{AcquireError, OwnedSemaphorePermit, Semaphore, oneshot};
use wasmtime::component::{ResourceTable, ResourceTableError};
use wasmtime::{CallHook, PoolConcurrencyLimitError, Store, Trap, UpdateDeadline, WasmBacktrace};
use wasmtime_wasi::{I32Exit, WasiCtx};
use wasmtime_wasi_http::p2::bindings::http::types::Scheme;
use wasmtime_wasi_http::{WasiBody, WasiHttpCtx, WasiHttpView};

/// The function's answer: its response, or its own word for an error.
pub type Answered = Result<Response<WasiBody>, String>;

/// Runs `f` and sends its answer the moment it has one. Returns when the
/// function returned, failed or ran out of time.
pub async fn run(
    runner: &Runner,
    f: &Function,
    out: crate::egress::Outbound,
    req: Request<WasiBody>,
    timeout: Duration,
    answer: oneshot::Sender<Answered>,
) -> Outcome {
    let started = Instant::now();
    let (stats, log) = (out.stats.clone(), out.log.clone());
    let _ticking = runner.ticker.enter();
    let ticked = Arc::new(AtomicBool::new(false));
    let call = Box::pin(instance(runner, f, out, req, answer, ticked.clone()));
    let done = tokio::time::timeout(timeout, Fair { call, ticked, busy: runner.busy.clone(), turn: None }).await;
    let outcome = match done {
        Ok(Ok(())) => Outcome::default(),
        Ok(Err(e)) => explain(&e, &stats),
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

async fn instance(
    runner: &Runner,
    f: &Function,
    out: crate::egress::Outbound,
    req: Request<WasiBody>,
    answer: oneshot::Sender<Answered>,
    ticked: Arc<AtomicBool>,
) -> wasmtime::Result<()> {
    let mut wasi = WasiCtx::builder();
    wasi.envs(&f.env)
        .stdout(Output::new("info", out.log.clone()))
        .stderr(Output::new("error", out.log.clone()))
        .allow_tcp(false)
        .allow_udp(false)
        .allow_ip_name_lookup(false)
        .max_random_size(RANDOM);
    let mut table = ResourceTable::new();
    table.set_max_capacity(((f.memory / HANDLE_FOR) as usize).max(HANDLES));
    let mut http = WasiHttpCtx::new();
    http.set_field_size_limit(FIELDS);
    let limits =
        Limits::new(f.memory, runner.cfg.table_elements, f.project.clone(), runner.memory.clone(), out.stats.clone());
    let mut held = Held::new(&req, out.stats.clone());
    let host = Host { wasi: wasi.build(), table, http, out, vars: f.vars.clone(), limits };
    let mut store = Store::new(&runner.engine, host);
    store.limiter(|h| &mut h.limits);
    store.set_hostcall_fuel(HOSTCALL);
    store.set_epoch_deadline(1);
    store.epoch_deadline_callback(move |_| {
        ticked.store(true, Relaxed);
        Ok(UpdateDeadline::Yield(1))
    });
    store.call_hook(move |mut cx, hook| {
        if matches!(hook, CallHook::ReturningFromHost) {
            let host = cx.data_mut();
            host.limits.hold(held.count(&mut host.table))?;
        }
        Ok(())
    });
    match &f.pre {
        Pre::P2(pre) => {
            let scheme =
                if req.uri().scheme() == Some(&http::uri::Scheme::HTTPS) { Scheme::Https } else { Scheme::Http };
            let mut http = store.data_mut().http();
            let req = http.new_incoming_request(scheme, req)?;
            let param = http.new_response_outparam_from_callback(move |res| {
                _ = answer.send(res.map_err(|code| format!("{code:?}")));
            })?;
            let proxy = pre.instantiate_async(&mut store).await?;
            proxy.wasi_http_incoming_handler().call_handle(&mut store, req, param).await
        }
        Pre::P3(pre) => {
            let service = pre.instantiate_async(&mut store).await?;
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
fn explain(e: &wasmtime::Error, stats: &Stats) -> Outcome {
    // A refused allocation the guest coped with is no failure.
    if matches!(e.downcast_ref(), Some(I32Exit(0))) {
        return Outcome::default();
    }
    if let Some(why) = stats.refused.lock().unwrap().take() {
        return Outcome::failed(FAILED, why);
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
