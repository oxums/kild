//! A function with Kild's own exports next to HTTP, and one that remembers:
//! the tests of typed calls and of warm instances call it.

use crate::web::{answer, print, read, write};
use alloc::string::String;
use alloc::vec::Vec;
use alloc::{format, vec};
use core::hint::black_box;
use core::sync::atomic::{AtomicU64, Ordering::Relaxed};
use exports::kild::function::{queue, schedule};
use wasip2::clocks::monotonic_clock::subscribe_duration;
use wasip2::http::types::{Fields, IncomingRequest, OutgoingResponse, ResponseOutparam};

wit_macros::generate!({ path: "../../../wit/kild-function", world: "function", runtime_path: "wit_macros::rt" });

struct Function;
export!(Function);
wasip2::http::proxy::export!(Function);

/// What this instance answered so far: 1 on a new one.
static CALLS: AtomicU64 = AtomicU64::new(0);

fn count() -> u64 {
    CALLS.fetch_add(1, Relaxed) + 1
}

impl schedule::Guest for Function {
    fn scheduled(event: schedule::Event) -> Result<(), String> {
        print(&format!("scheduled {} {} call {}", event.cron, event.scheduled_at, count()));
        match event.cron.as_str() {
            "fail" => Err("not today".into()),
            "panic" => panic!(),
            _ => Ok(()),
        }
    }
}

impl queue::Guest for Function {
    fn queue(batch: queue::Batch) -> Result<Vec<String>, String> {
        print(&format!("batch of {} from {} call {}", batch.messages.len(), batch.queue, count()));
        for m in batch.messages.iter().take(10) {
            print(&format!("{} {} {} {:.40}", m.id, m.attempts, m.sent_at, m.body));
        }
        if batch.messages.iter().any(|m| m.body == "\"fail\"") {
            return Err("the database is away".into());
        }
        Ok(batch.messages.into_iter().filter(|m| m.body.contains("\"again\"")).map(|m| m.id).collect())
    }
}

impl wasip2::exports::http::incoming_handler::Guest for Function {
    fn handle(req: IncomingRequest, out: ResponseOutparam) {
        let full = req.path_with_query().unwrap_or_default();
        let (path, query) = full.split_once('?').unwrap_or((&full, ""));
        let number: u64 = query.parse().unwrap_or(0);
        let calls = format!("{}", count());
        let text = |out| answer(out, 200, "text/plain", calls.as_bytes());
        match path {
            "/count" => {
                let body = read(&req);
                if !body.is_empty() {
                    print(&String::from_utf8_lossy(&body));
                }
                text(out);
            }
            // Keeps so many MiB for good.
            "/leak" => {
                core::mem::forget(black_box(vec![1u8; (number as usize) << 20]));
                text(out);
            }
            // Leaves the end of its answer, or the request, to nobody.
            "/open" => {
                let res = OutgoingResponse::new(Fields::new());
                let body = res.body().unwrap();
                ResponseOutparam::set(out, Ok(res));
                write(&body.write().unwrap(), calls.as_bytes());
                core::mem::forget(body);
            }
            "/forget" => {
                core::mem::forget(req);
                text(out);
            }
            "/nothing" => {}
            // A line without its end.
            "/half" => {
                write(&wasip2::cli::stdout::get_stdout(), format!("half of {calls}").as_bytes());
                text(out);
            }
            "/sleep" => {
                subscribe_duration(number * 1_000_000).block();
                text(out);
            }
            "/spin" => {
                (0..number).for_each(|n| _ = black_box(n));
                text(out);
            }
            "/loop" => loop {
                black_box(0);
            },
            "/panic" => panic!(),
            _ => answer(out, 404, "text/plain", b""),
        }
    }
}
