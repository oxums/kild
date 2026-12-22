//! The process: the handshake, serving, and the stop (sdk/BEHAVIOUR.md).

use std::convert::Infallible;
use std::future::ready;
use std::io::{self, Write};
use std::path::PathBuf;
use std::pin::Pin;
use std::process::exit;
use std::sync::{Arc, mpsc};
use std::task::{Context, Poll};
use std::time::Duration;
use std::{env, fs, hint, panic, process, thread};

use buffa::bytes::Bytes;
use connectrpc::http::header::AUTHORIZATION;
use connectrpc::http::{self, HeaderMap, Request};
use connectrpc::http_body::{Body, Frame};
use connectrpc::server::{ConnectionConfig, ConnectionInfo, serve_connection};
use connectrpc::{ConnectRpcBody, ConnectRpcService, Limits};
use serde_json::json;
use tokio::io::{AsyncRead, AsyncWrite};
use tokio::net::TcpListener;
use tokio::runtime::{Builder, Runtime};
use tokio::sync::{Notify, watch};
use tokio::task::{JoinSet, block_in_place};
use tokio::time::{sleep, timeout};
use tower_service::Service;

use crate::{Component, ConnectError, Env, Logger, Result, service};

const MAGIC: &str = "6f1d3c2e-kild-component-v1";
const PROTOCOL: u32 = 1;

/// Runs a component until the host stops it. `new` builds it, once per process; an error there ends the start.
///
/// It runs inside a tokio runtime, so `new` may spawn tasks. A handler that has to wait in blocking code should use
/// [`tokio::task::spawn_blocking`](https://docs.rs/tokio/latest/tokio/task/fn.spawn_blocking.html); one that does not
/// holds up neither the other calls nor the health check.
pub fn main<C: Component>(new: impl FnOnce(Env) -> Result<C>) -> ! {
    let var = |name| env::var(name).unwrap_or_default();
    if var("KILD_COMPONENT_MAGIC") != MAGIC {
        let me = env::args().next().unwrap_or_default();
        refuse(&format!("This is a Kild component. It is started by kild, not by hand.\nTo test it, run:  kild conformance --kind <kind> {me}"));
    }
    let host = var("KILD_COMPONENT_PROTOCOL");
    if !host.is_empty() && !host.split(',').any(|v| v.trim().parse() == Ok(PROTOCOL)) {
        refuse(&format!("kild host speaks protocol {host:?}; this component speaks {PROTOCOL}. Update one of them."));
    }
    let log = Logger::new(&var("KILD_COMPONENT_LOG_LEVEL"));
    panic::set_hook(Box::new(move |p| log.error("panic", json!({"err": p.to_string()}))));
    let env = Env { instance_id: var("KILD_COMPONENT_INSTANCE"), state_dir: env::var_os("KILD_COMPONENT_STATE_DIR").unwrap_or_default().into(), log };
    // Never dropped: that would wait for blocking code. The process ends with exit.
    let Err(e) = runtime().and_then(|runtime| run(runtime, new, env, &var("KILD_COMPONENT_TOKEN")));
    log.error("start failed", json!({"err": e.to_string()}));
    exit(1)
}

fn refuse(why: &str) -> ! {
    let _ = writeln!(io::stderr(), "{why}");
    exit(1)
}

fn runtime() -> Result<&'static Runtime> {
    let workers = thread::available_parallelism().map_or(4, |n| n.get().max(4));
    Ok(Box::leak(Box::new(Builder::new_multi_thread().worker_threads(workers).enable_all().build()?)))
}

fn run<C: Component>(runtime: &Runtime, new: impl FnOnce(Env) -> Result<C>, env: Env, token: &str) -> Result<Infallible> {
    if token.is_empty() {
        // Loopback TCP is open to every user of the machine.
        return Err("KILD_COMPONENT_TOKEN is empty: the host gives every component a token, and this one does not serve without it. Start it through kild, or test it with `kild conformance`".into());
    }
    let log = env.log;
    let _in = runtime.enter();
    let component = Arc::new(new(env)?);
    let grace = component.grace();
    let rpc = ConnectRpcService::new(service::router(component.clone(), log)).with_limits(Limits::unlimited()); // only the host can call it
    let guard = Guard { want: format!("Bearer {token}").into_bytes().into(), rpc };

    // Signals have a runtime of their own, so no code of the author can hold them up.
    let signals = Builder::new_current_thread().enable_all().build()?;
    let signal = signals.block_on(async { signal() })?;
    let (listener, socket, address) = runtime.block_on(listen(log))?;
    let mut out = io::stdout().lock();
    writeln!(out, "kild|{PROTOCOL}|{address}").and_then(|()| out.flush()).map_err(|e| format!("cannot write the start line to standard output: {e}"))?;
    drop(out);

    let (ask, asked) = mpsc::channel();
    let end_of_stdin = ask.clone();
    thread::spawn(move || {
        let _ = io::copy(&mut io::stdin().lock(), &mut io::sink());
        let _ = end_of_stdin.send(());
    });
    thread::spawn(move || {
        signals.block_on(signal);
        let _ = ask.send(());
    });
    let stop = Arc::new(Notify::new());
    let stopping = stop.clone();
    let stale = socket.clone();
    thread::spawn(move || {
        let _ = asked.recv();
        stopping.notify_one();
        thread::sleep(grace.saturating_add(Duration::from_secs(1)));
        log.warn("the stop took too long; exiting without waiting for the rest", None);
        leave(&stale)
    });

    runtime.block_on(async {
        serve(listener, guard, &stop, grace, log).await;
        let _ = tokio::spawn(async move { component.close().await }).await; // a panic in close is logged by the hook
    });
    leave(&socket)
}

fn leave(socket: &Option<PathBuf>) -> ! {
    if let Some(path) = socket {
        let _ = fs::remove_file(path);
    }
    exit(0)
}

#[cfg(unix)]
fn signal() -> io::Result<impl Future<Output = ()> + Send> {
    use tokio::signal::unix::{SignalKind, signal};
    let (mut term, mut int) = (signal(SignalKind::terminate())?, signal(SignalKind::interrupt())?);
    Ok(async move {
        tokio::select! {
            _ = term.recv() => {}
            _ = int.recv() => {}
        }
    })
}

#[cfg(windows)]
fn signal() -> io::Result<impl Future<Output = ()> + Send> {
    let mut int = tokio::signal::windows::ctrl_c()?;
    Ok(async move {
        int.recv().await;
    })
}

// ---- listening ----

enum Listener {
    #[cfg(unix)]
    Unix(tokio::net::UnixListener),
    Tcp(TcpListener),
}

trait Io: AsyncRead + AsyncWrite + Send + Unpin {}
impl<T: AsyncRead + AsyncWrite + Send + Unpin> Io for T {}

impl Listener {
    async fn accept(&self) -> io::Result<Box<dyn Io>> {
        Ok(match self {
            #[cfg(unix)]
            Self::Unix(l) => Box::new(l.accept().await?.0),
            Self::Tcp(l) => {
                let conn = l.accept().await?.0;
                conn.set_nodelay(true)?;
                Box::new(conn)
            }
        })
    }
}

#[cfg(unix)]
fn listen_unix(socket: &PathBuf) -> io::Result<Listener> {
    let _ = fs::remove_file(socket); // a stale one, from a run that crashed
    tokio::net::UnixListener::bind(socket).map(Listener::Unix)
}

#[cfg(windows)]
fn listen_unix(_: &PathBuf) -> io::Result<Listener> {
    Err(io::Error::other("Rust has no unix sockets on Windows"))
}

/// The listener, its socket file, and the rest of the start line.
async fn listen(log: Logger) -> Result<(Listener, Option<PathBuf>, String)> {
    let transport = env::var("KILD_COMPONENT_TRANSPORT").unwrap_or_default();
    if transport != "tcp" {
        let socket = match env::var_os("KILD_COMPONENT_SOCKET").filter(|s| !s.is_empty()) {
            Some(s) => PathBuf::from(s),
            None => env::temp_dir().join(format!("kild-c-{}.sock", process::id())),
        };
        let path = socket.display();
        match listen_unix(&socket) {
            Ok(l) => {
                let address = format!("unix|{path}");
                return Ok((l, Some(socket), address));
            }
            Err(e) => {
                let why = match socket.as_os_str().len() {
                    n if cfg!(unix) && n > 103 => format!("{e} (the path is {n} bytes long; Linux allows 107, macOS 103)"),
                    _ => e.to_string(),
                };
                if transport == "unix" {
                    return Err(format!("cannot listen on the unix socket {path}: {why}. Set component.socket.dir to a short folder this user can write to, or component.transport to auto or tcp").into());
                }
                log.warn("no unix socket; using loopback TCP", json!({"socket": path.to_string(), "err": why}));
            }
        }
    }
    let l = TcpListener::bind("127.0.0.1:0")
        .await
        .map_err(|e| format!("cannot listen on 127.0.0.1: {e}. Check that the loopback interface is up and this user may open ports"))?;
    let address = format!("tcp|{}", l.local_addr()?);
    Ok((Listener::Tcp(l), None, address))
}

// ---- serving ----

/// Serves until `stop`, then gives the running calls `grace`.
async fn serve(listener: Listener, guard: Guard, stop: &Notify, grace: Duration, log: Logger) {
    let (down, draining) = watch::channel(());
    let mut connections = JoinSet::new();
    loop {
        tokio::select! {
            () = stop.notified() => break,
            Some(_) = connections.join_next() => {}
            io = listener.accept() => match io {
                Ok(io) => {
                    let mut draining = draining.clone();
                    let end = async move { drop(draining.changed().await) };
                    connections.spawn(serve_connection(io, ConnectionInfo::new(), guard.clone(), ConnectionConfig::new(), end));
                }
                Err(e) => {
                    log.warn("cannot accept a connection; trying again", json!({"err": e.to_string()}));
                    sleep(Duration::from_millis(100)).await; // out of file descriptors: it would fail again at once
                }
            }
        }
    }
    drop(listener);
    drop(down);
    let _ = timeout(grace, async { while connections.join_next().await.is_some() {} }).await;
    connections.abort_all(); // which cancels the calls that are left
}

/// Asks for the token before anything else looks at the request.
#[derive(Clone)]
struct Guard {
    want: Arc<[u8]>,
    rpc: ConnectRpcService,
}

impl<B> Service<Request<B>> for Guard
where
    B: Body<Data = Bytes> + Send + 'static,
    B::Error: std::error::Error + Send + Sync + 'static,
{
    type Response = http::Response<Unblocked<ConnectRpcBody>>;
    type Error = Infallible;
    type Future = Pin<Box<dyn Future<Output = Result<Self::Response, Infallible>> + Send>>;

    fn poll_ready(&mut self, _: &mut Context<'_>) -> Poll<Result<(), Infallible>> {
        Poll::Ready(Ok(()))
    }

    fn call(&mut self, request: Request<B>) -> Self::Future {
        if !request.headers().get(AUTHORIZATION).is_some_and(|got| same(got.as_bytes(), &self.want)) {
            // Without the request's headers it is a plain HTTP 401 for every kind of call.
            let answer = ConnectError::unauthenticated("missing or wrong component token").into_http_response(&HeaderMap::new());
            return Box::pin(ready(Ok(answer.map(Unblocked))));
        }
        let call = Unblocked(self.rpc.call(request));
        Box::pin(async { Ok(call.await?.map(Unblocked)) })
    }
}

/// Compares in constant time; only the length can be learnt.
fn same(a: &[u8], b: &[u8]) -> bool {
    a.len() == b.len() && hint::black_box(a.iter().zip(b).fold(0, |d, (x, y)| hint::black_box(d | (x ^ y)))) == 0
}

/// Runs a handler, or the stream it answers with, where blocking code is allowed: tokio moves the
/// worker's other tasks to another thread first. Without it one `thread::sleep` in a handler can stop all
/// input and output, also with idle workers, because a blocked worker may hold the connection's own task
/// (https://github.com/tokio-rs/tokio/issues/4730).
struct Unblocked<T>(T);

impl<T: Future + Unpin> Future for Unblocked<T> {
    type Output = T::Output;

    fn poll(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<T::Output> {
        block_in_place(|| Pin::new(&mut self.0).poll(cx))
    }
}

impl<T: Body + Unpin> Body for Unblocked<T> {
    type Data = T::Data;
    type Error = T::Error;

    fn poll_frame(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<Option<Result<Frame<T::Data>, T::Error>>> {
        block_in_place(|| Pin::new(&mut self.0).poll_frame(cx))
    }
}

#[cfg(test)]
mod tests {
    #[test]
    fn same() {
        assert!(super::same(b"Bearer abc", b"Bearer abc"));
        for wrong in ["", "Bearer ab", "Bearer abd", "Bearer abcd", "bearer abc"] {
            assert!(!super::same(wrong.as_bytes(), b"Bearer abc"), "{wrong}");
        }
    }
}
