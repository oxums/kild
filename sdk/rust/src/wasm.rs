//! The component as WebAssembly: no process of its own to start, listen and stop, but a loop that takes calls
//! from the host (wit/kild-component.wit, sdk/BEHAVIOUR.md "WebAssembly").

use std::path::PathBuf;
use std::pin::pin;
use std::process::exit;
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering};
use std::task::{Context, Poll, Wake, Waker};
use std::{env, panic};

use connectrpc::http::HeaderMap;
use connectrpc::{CodecFormat, Dispatcher, MethodKind, Payload};
use serde_json::{Value, json};

use crate::{Component, ConnectError, Env, Logger, RequestContext, Result, Router, service};

#[allow(clippy::all, unsafe_code)]
mod bindings {
    wit_bindgen::generate!({ path: "wit", world: "component" });
}
use bindings::kild::component::host::{self, Call, Failure, Level};

/// Runs a component until the host stops it. `new` builds it, once per start; an error there ends the start.
///
/// Calls come one at a time, and there is no tokio runtime: a handler waits by calling something that blocks, like a
/// client for `wasi:http`. A panic ends the component, which Kild starts again.
pub fn main<C: Component>(new: impl FnOnce(Env) -> Result<C>) -> ! {
    let var = |name| env::var(name).unwrap_or_default();
    let log = Logger::new(&var("KILD_COMPONENT_LOG_LEVEL"));
    panic::set_hook(Box::new(move |p| log.error("panic", json!({"err": p.to_string()}))));
    let component = match new(Env { instance_id: var("KILD_COMPONENT_INSTANCE"), state_dir: PathBuf::new(), log }) {
        Ok(component) => Arc::new(component),
        Err(e) => {
            log.error("start failed", json!({"err": e.to_string()}));
            exit(1)
        }
    };
    let router = service::router(component.clone(), log);
    while let Some(Call { id, method, body }) = host::next() {
        let answer = wait(answer(&router, &method, body)).unwrap_or_else(|| {
            Err(ConnectError::internal(format!("{method} waits for something that never comes: in WebAssembly there is no tokio runtime, so no timers, sockets or spawned tasks. Call something that blocks instead")))
        });
        match answer {
            Ok(body) => host::reply(id, Ok(&body)),
            Err(e) => host::reply(id, Err(&Failure { code: code(&e), message: e.message.unwrap_or_default() })),
        }
    }
    let _ = wait(component.close());
    exit(0)
}

async fn answer(router: &Router, method: &str, body: Vec<u8>) -> Result<Vec<u8>, ConnectError> {
    let path = method.trim_start_matches('/');
    match router.lookup(path).map(|m| m.kind) {
        Some(MethodKind::Unary) => {}
        Some(_) => {
            return Err(ConnectError::unimplemented(format!(
                "{path} is a stream, and a component in WebAssembly has none: run it as a program (run.mode process)"
            )));
        }
        None => return Err(ConnectError::unimplemented(format!("this component does not implement {path}"))),
    }
    let request = Payload::new(body.into(), CodecFormat::Proto);
    let answer = router.call_unary(path, RequestContext::new(HeaderMap::new()), request, CodecFormat::Proto).await?;
    Ok(answer.body.into_contiguous().into())
}

/// Connect's number for the error's code.
fn code(e: &ConnectError) -> u32 {
    e.code.grpc_code()
}

/// Runs a future to its end. None: it waits, and nothing that could wake it is left.
fn wait<F: Future>(future: F) -> Option<F::Output> {
    struct Woken(AtomicBool);
    impl Wake for Woken {
        fn wake(self: Arc<Self>) {
            self.0.store(true, Ordering::Relaxed);
        }
    }
    let woken = Arc::new(Woken(AtomicBool::new(true)));
    let waker = Waker::from(woken.clone());
    let mut future = pin!(future);
    while woken.0.swap(false, Ordering::Relaxed) {
        if let Poll::Ready(done) = future.as_mut().poll(&mut Context::from_waker(&waker)) {
            return Some(done);
        }
    }
    None
}

pub(crate) fn log(level: u8, msg: &str, attrs: Option<Value>) {
    let level = [Level::Debug, Level::Info, Level::Warn, Level::Error][usize::from(level.min(3))];
    host::log(level, msg, &attrs.map(|a| a.to_string()).unwrap_or_default());
}
