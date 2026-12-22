//! What a new WASM function runs until its own component is uploaded: it
//! answers HTTP, a schedule and a queue batch, and prints a line for each.

use crate::web::{answer, header, json, print, read, var};
use alloc::string::String;
use alloc::vec::Vec;
use wasip2::http::types::{IncomingRequest, Method, ResponseOutparam};

struct Function;
wasip2::http::proxy::export!(Function);

impl wasip2::exports::http::incoming_handler::Guest for Function {
    fn handle(req: IncomingRequest, out: ResponseOutparam) {
        let body = String::from_utf8_lossy(&read(&req)).into_owned();
        // Kild removes this header from every request it did not send itself.
        match header(&req, "x-kild-trigger").as_str() {
            "schedule" => {
                print(&["schedule: ", &header(&req, "ce-subject")].concat());
                answer(out, 204, "text/plain", b"");
            }
            "queue" => {
                let retry = retries(&body);
                print(if retry.is_empty() { "queue: all done" } else { "queue: some again" });
                // The messages to deliver again; the others are done.
                answer(out, 200, "application/json", ["{\"retry\":[", &retry.join(","), "]}"].concat().as_bytes());
            }
            _ => {
                let method = name(req.method());
                let path = req.path_with_query().unwrap_or_default();
                let path = path.split('?').next().unwrap_or("/");
                print(&[&method, " ", path].concat());
                let text = [
                    "{\"message\":\"Hello from WebAssembly on Kild\",\"version\":",
                    &json(&var("VERSION").unwrap_or("starter".into())),
                    ",\"method\":",
                    &json(&method),
                    ",\"path\":",
                    &json(path),
                    ",\"body\":",
                    &json(&body),
                    "}",
                ];
                answer(out, 200, "application/json", text.concat().as_bytes());
            }
        }
    }
}

fn name(method: Method) -> String {
    let known = match method {
        Method::Get => "GET",
        Method::Post => "POST",
        Method::Put => "PUT",
        Method::Delete => "DELETE",
        Method::Patch => "PATCH",
        Method::Head => "HEAD",
        Method::Options => "OPTIONS",
        Method::Connect => "CONNECT",
        Method::Trace => "TRACE",
        Method::Other(other) => return other,
    };
    known.into()
}

/// The ids, as JSON, of the messages whose body has "retry":true. A real
/// function would use a JSON library; this keeps the file small.
fn retries(batch: &str) -> Vec<String> {
    let text: String = batch.chars().filter(|c| !c.is_ascii_whitespace()).collect();
    text.split("{\"id\":\"")
        .skip(1)
        .filter(|message| message.contains("\"retry\":true"))
        .filter_map(|message| message.split('"').next().map(json))
        .collect()
}
