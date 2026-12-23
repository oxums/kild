//! The server around the handlers. What it promises is in presets/README.md.
#![allow(dead_code)] // a crate without a handler leaves its half unused

use std::{
    any::type_name,
    env,
    error::Error,
    fmt::{Debug, Display},
    future::{Future, poll_fn},
    panic::{AssertUnwindSafe, catch_unwind},
    pin::{Pin, pin},
    process::exit,
    sync::Arc,
    task::{Context, Poll},
    time::{Duration, SystemTime, UNIX_EPOCH},
};

use http_body_util::{BodyExt, combinators::UnsyncBoxBody};
use hyper::{
    Request, Response, StatusCode,
    body::{Body, Buf, Bytes, Frame, Incoming, SizeHint},
    header::{CONTENT_TYPE, HeaderValue},
    server::conn::http1,
    service::service_fn,
};
use hyper_util::{rt::TokioIo, server::graceful::GracefulShutdown};
use serde::de::{DeserializeOwned, IgnoredAny};
use serde_json::{Value, json};
use tokio::{net::TcpListener, runtime::Runtime, task::block_in_place, time};

const DRAIN: Duration = Duration::from_secs(10);

type BoxError = Box<dyn Error + Send + Sync>;
type Answer = Response<UnsyncBoxBody<Bytes, BoxError>>;
type Outcome = Result<Answer, Failure>;
type Running = Pin<Box<dyn Future<Output = Outcome> + Send>>;
type Handler<A> = Box<dyn Fn(A) -> Running + Send + Sync>;

/// Why a handler has no answer. The log has the rest.
pub struct Failure(String);

impl Failure {
    fn new<E: Display + Debug>(error: E) -> Self {
        let name = type_name::<E>();
        // Box<dyn Error> and &str say nothing to the reader.
        let name = if name.contains(['<', '&']) { "Error" } else { name.rsplit("::").next().unwrap_or(name) };
        eprintln!("{name}: {error}\n{error:?}");
        Failure(format!("{name}: {error}"))
    }
}

#[derive(Default)]
pub struct Handlers {
    handle: Option<Handler<Request<Bytes>>>,
    scheduled: Option<Handler<Value>>,
    queue: Option<Handler<Value>>,
}

impl Handlers {
    pub fn handle<F, R>(mut self, handler: fn(Request<Bytes>) -> F) -> Self
    where
        F: Future<Output = R> + Send + 'static,
        R: IntoAnswer + 'static,
    {
        self.handle = Some(Box::new(move |request| {
            Box::pin(async move { handler(request).await.into_answer() })
        }));
        self
    }

    pub fn scheduled<T, F, R>(mut self, handler: fn(T) -> F) -> Self
    where
        T: DeserializeOwned + Send + 'static,
        F: Future<Output = R> + Send + 'static,
        R: IntoDone + 'static,
    {
        self.scheduled = Some(Box::new(move |mut event| {
            Box::pin(async move {
                or_default(&mut event, "cron", "");
                or_default(&mut event, "scheduledTime", now());
                handler(read("scheduled", event)?).await.into_done()?;
                let mut answer = new_answer(StatusCode::NO_CONTENT, String::new());
                answer.headers_mut().insert("x-kild-retry", HeaderValue::from_static("true"));
                Ok(answer)
            })
        }));
        self
    }

    pub fn queue<T, F, R>(mut self, handler: fn(T) -> F) -> Self
    where
        T: DeserializeOwned + Send + 'static,
        F: Future<Output = R> + Send + 'static,
        R: IntoRetries + 'static,
    {
        self.queue = Some(Box::new(move |mut batch| {
            Box::pin(async move {
                or_default(&mut batch, "queue", "");
                or_default(&mut batch, "messages", json!([]));
                for message in batch["messages"].as_array_mut().into_iter().flatten() {
                    if message.is_object() {
                        or_default(message, "body", Value::Null);
                        or_default(message, "attempts", 1);
                        or_default(message, "timestamp", now());
                    }
                }
                let retry = handler(read("queue", batch)?).await.into_retries()?;
                Ok(json_answer(StatusCode::OK, "application/json", json!({ "retry": retry })))
            })
        }));
        self
    }

    pub fn serve(self) {
        let entry = env::var("KILD_ENTRY").unwrap_or("/app/src/lib.rs".into());
        let port = env::var("PORT").unwrap_or("8080".into());
        let token = env::var("KILD_TRIGGER_TOKEN").unwrap_or_default();
        // SAFETY: no other thread runs yet.
        unsafe {
            env::remove_var("KILD_TRIGGER_TOKEN"); // the handlers never see it
            if env::var_os("RUST_BACKTRACE").is_none() {
                env::set_var("RUST_BACKTRACE", "1"); // a panic logs its stack
            }
        }
        let runtime = Runtime::new().unwrap_or_else(|e| fail(format!("the runtime cannot start: {e}. Give the function more memory or processes.")));
        runtime.block_on(run(Arc::new(self), Arc::new(token), &entry, &port));
        exit(0) // without waiting for threads that the handlers left behind
    }
}

fn fail(message: String) -> ! {
    eprintln!("kild: {message}");
    exit(1)
}

async fn run(handlers: Arc<Handlers>, token: Arc<String>, entry: &str, port: &str) {
    let Ok(number) = port.parse::<u16>() else {
        fail(format!("PORT is {port:?}, which is not a port. Set it to a number from 1 to 65535, or remove it for 8080."));
    };
    let listener = TcpListener::bind(("0.0.0.0", number)).await;
    let listener = listener.unwrap_or_else(|e| fail(format!("port {port} cannot be opened: {e}. If the function's own code listens on it, use another port there.")));
    let connections = GracefulShutdown::new();
    let stop = stop_signal();
    println!("kild: {entry} listening on :{port}");
    {
        let mut stop = pin!(stop);
        let mut accept = pin!(accept(listener, &connections, handlers, token));
        poll_fn(|cx| match stop.as_mut().poll(cx) {
            Poll::Ready(()) => Poll::Ready(()),
            Poll::Pending => accept.as_mut().poll(cx),
        })
        .await;
    } // the listener is closed here
    let _ = time::timeout(DRAIN, connections.shutdown()).await;
}

async fn accept(listener: TcpListener, connections: &GracefulShutdown, handlers: Arc<Handlers>, token: Arc<String>) {
    loop {
        let stream = match listener.accept().await {
            Ok((stream, _)) => stream,
            Err(e) => {
                eprintln!("kild: a connection was not accepted: {e}");
                time::sleep(Duration::from_millis(100)).await; // out of file handles, most likely: wait for one
                continue;
            }
        };
        let _ = stream.set_nodelay(true); // what a handler flushes leaves at once
        let (handlers, token) = (handlers.clone(), token.clone());
        let service = service_fn(move |request| answer(handlers.clone(), token.clone(), request));
        // Its error is a client that left, or a body that failed and has logged why.
        tokio::spawn(connections.watch(http1::Builder::new().serve_connection(TokioIo::new(stream), service)));
    }
}

/// SIGTERM. It is registered now, not when the future first runs.
#[cfg(unix)]
fn stop_signal() -> impl Future<Output = ()> {
    use tokio::signal::unix::{SignalKind, signal};
    let mut term = signal(SignalKind::terminate()).unwrap_or_else(|e| fail(format!("SIGTERM cannot be handled: {e}")));
    async move {
        term.recv().await;
    }
}

#[cfg(not(unix))]
async fn stop_signal() {
    let _ = tokio::signal::ctrl_c().await;
}

/// An error, instead of an answer, closes the connection: the request never arrived whole.
async fn answer(handlers: Arc<Handlers>, token: Arc<String>, request: Request<Incoming>) -> Result<Answer, hyper::Error> {
    let (mut head, body) = request.into_parts();
    let body = body.collect().await?.to_bytes();
    // Without the right token these are someone else's: the handler never sees them.
    let kind = head.headers.remove("x-kild-trigger");
    let sent = head.headers.remove("x-kild-trigger-token");
    let trusted = !token.is_empty() && sent.is_some_and(|sent| same(sent.as_bytes(), token.as_bytes()));
    let outcome = match kind.filter(|kind| trusted && !kind.is_empty()) {
        Some(kind) => trigger(&handlers, kind.to_str().unwrap_or("?"), &body).await,
        None => match &handlers.handle {
            Some(handle) => call(handle(Request::from_parts(head, body))).await,
            None => Ok(problem(
                StatusCode::NOT_IMPLEMENTED,
                "No fetch handler",
                "This function has no pub async fn handle, so it cannot answer HTTP. Add one: pub async fn handle(req: http::Request<bytes::Bytes>) -> http::Response<String> { http::Response::new(\"hi\".into()) }",
            )),
        },
    };
    Ok(outcome.unwrap_or_else(|Failure(why)| {
        problem(StatusCode::INTERNAL_SERVER_ERROR, "The function threw", &format!("{why}. The stack trace is in the function's logs."))
    }))
}

/// Takes as long for a wrong guess as for a nearly right one.
fn same(a: &[u8], b: &[u8]) -> bool {
    a.len() == b.len() && std::hint::black_box(a.iter().zip(b).fold(0, |diff, (a, b)| diff | (a ^ b))) == 0
}

async fn trigger(handlers: &Handlers, kind: &str, body: &[u8]) -> Outcome {
    let (handler, title, detail) = match kind {
        "schedule" => (
            &handlers.scheduled,
            "No scheduled handler",
            "This function has a schedule but no pub async fn scheduled. Add one, or remove the schedule: pub async fn scheduled(event: serde_json::Value) { println!(\"{event}\"); }",
        ),
        "queue" => (
            &handlers.queue,
            "No queue handler",
            "This function consumes a queue but has no pub async fn queue. Add one, or remove the queue trigger: pub async fn queue(batch: serde_json::Value) { println!(\"{batch}\"); }",
        ),
        _ => return Ok(problem(StatusCode::BAD_REQUEST, "Unknown trigger", &format!("x-kild-trigger {kind} is not one of schedule, queue."))),
    };
    let Some(handler) = handler else {
        return Ok(problem(StatusCode::NOT_IMPLEMENTED, title, detail));
    };
    let event = match serde_json::from_slice::<Value>(body) {
        Ok(event) if event.is_object() => event,
        // JSON that a Value cannot hold (nested too deep, a number too large) is not {}: that would lose the messages.
        Err(e) if serde_json::from_slice::<IgnoredAny>(body).is_ok() => return Err(Failure::new(e)),
        _ => json!({}),
    };
    call(handler(event)).await
}

/// Runs a handler; a panic is a failure like any other. Dropping it, when the client leaves, drops the handler.
async fn call(mut handler: Running) -> Outcome {
    // block_in_place: while a handler blocks its thread, another one serves the other requests.
    let outcome = poll_fn(|cx| match catch_unwind(AssertUnwindSafe(|| block_in_place(|| handler.as_mut().poll(cx)))) {
        Ok(poll) => poll.map(Ok),
        Err(panic) => Poll::Ready(Err(panic)),
    });
    outcome.await.unwrap_or_else(|panic| {
        let message = panic.downcast_ref::<String>().map(String::as_str).or(panic.downcast_ref::<&str>().copied());
        Err(Failure(format!("panic: {}", message.unwrap_or("no message")))) // Rust has logged it
    })
}

fn or_default(event: &mut Value, field: &str, value: impl Into<Value>) {
    if event[field].is_null() {
        event[field] = value.into();
    }
}

fn now() -> u64 {
    SystemTime::now().duration_since(UNIX_EPOCH).map_or(0, |t| t.as_millis() as u64)
}

fn read<T: DeserializeOwned>(handler: &str, event: Value) -> Result<T, Failure> {
    serde_json::from_value(event).map_err(|e| {
        let why = format!("{handler} was not called: what arrived does not fit its argument, {}: {e}", type_name::<T>());
        Failure::new(BoxError::from(why))
    })
}

fn new_answer<B>(status: StatusCode, body: B) -> Answer
where
    B: Body<Data: Send, Error: Into<BoxError>> + Send + 'static,
{
    let mut answer = Response::new(UnsyncBoxBody::new(AnyBody(Box::pin(body), None)));
    *answer.status_mut() = status;
    answer
}

fn json_answer(status: StatusCode, content_type: &'static str, body: Value) -> Answer {
    let mut answer = new_answer(status, body.to_string());
    answer.headers_mut().insert(CONTENT_TYPE, HeaderValue::from_static(content_type));
    answer
}

fn problem(status: StatusCode, title: &str, detail: &str) -> Answer {
    json_answer(status, "application/problem+json", json!({ "title": title, "detail": detail }))
}

/// Gives every body the same data and error type. An error or a panic in it makes hyper end the
/// connection without the last chunk, so the client sees the cut. The error comes one turn late:
/// hyper sends what it has first, because a client may send a request again whose connection
/// closed without a byte.
struct AnyBody<B>(Pin<Box<B>>, Option<BoxError>);

impl<B: Body<Error: Into<BoxError>>> Body for AnyBody<B> {
    type Data = Bytes;
    type Error = BoxError;

    fn poll_frame(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<Option<Result<Frame<Bytes>, BoxError>>> {
        if let Some(e) = self.1.take() {
            return Poll::Ready(Some(Err(e)));
        }
        let e: BoxError = match catch_unwind(AssertUnwindSafe(|| self.0.as_mut().poll_frame(cx))) {
            Ok(Poll::Pending) => return Poll::Pending,
            Ok(Poll::Ready(None)) => return Poll::Ready(None),
            Ok(Poll::Ready(Some(Ok(frame)))) => return Poll::Ready(Some(Ok(frame.map_data(|mut data| data.copy_to_bytes(data.remaining()))))),
            Ok(Poll::Ready(Some(Err(e)))) => e.into(),
            Err(_) => "the body panicked".into(), // Rust has logged where
        };
        eprintln!("kild: the answer was cut: {e}\n{e:?}");
        self.1 = Some(e);
        cx.waker().wake_by_ref();
        Poll::Pending
    }

    fn is_end_stream(&self) -> bool {
        self.1.is_none() && self.0.is_end_stream()
    }

    fn size_hint(&self) -> SizeHint {
        self.0.size_hint()
    }
}

#[diagnostic::on_unimplemented(
    message = "`handle` cannot return `{Self}`",
    label = "not an answer",
    note = "return http::Response<B>, or Result<http::Response<B>, E> with an error that has Display and Debug",
    note = "B is a String, an http_body_util::Full<bytes::Bytes>, or another http_body::Body that is Send"
)]
pub trait IntoAnswer {
    fn into_answer(self) -> Outcome;
}

impl<B> IntoAnswer for Response<B>
where
    B: Body<Data: Send, Error: Into<BoxError>> + Send + 'static,
{
    fn into_answer(self) -> Outcome {
        let (head, body) = self.into_parts();
        Ok(Response::from_parts(head, new_answer(StatusCode::OK, body).into_body()))
    }
}

impl<B, E: Display + Debug> IntoAnswer for Result<Response<B>, E>
where
    Response<B>: IntoAnswer,
{
    fn into_answer(self) -> Outcome {
        self.map_err(Failure::new)?.into_answer()
    }
}

#[diagnostic::on_unimplemented(
    message = "`scheduled` cannot return `{Self}`",
    label = "not (), and not a Result",
    note = "return nothing, or Result<(), E> with an error that has Display and Debug"
)]
pub trait IntoDone {
    fn into_done(self) -> Result<(), Failure>;
}

impl IntoDone for () {
    fn into_done(self) -> Result<(), Failure> {
        Ok(())
    }
}

impl<E: Display + Debug> IntoDone for Result<(), E> {
    fn into_done(self) -> Result<(), Failure> {
        self.map_err(Failure::new)
    }
}

#[diagnostic::on_unimplemented(
    message = "`queue` cannot return `{Self}`",
    label = "not a list of message ids",
    note = "return nothing, the ids to deliver again as Vec<String>, or a Result of one of them with an error that has Display and Debug"
)]
pub trait IntoRetries {
    fn into_retries(self) -> Result<Vec<String>, Failure>;
}

impl IntoRetries for () {
    fn into_retries(self) -> Result<Vec<String>, Failure> {
        Ok(Vec::new())
    }
}

impl IntoRetries for Vec<String> {
    fn into_retries(self) -> Result<Vec<String>, Failure> {
        Ok(self)
    }
}

impl<T: IntoRetries, E: Display + Debug> IntoRetries for Result<T, E> {
    fn into_retries(self) -> Result<Vec<String>, Failure> {
        self.map_err(Failure::new)?.into_retries()
    }
}
