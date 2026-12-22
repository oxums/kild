//! Small helpers over wasi:http and wasi:cli.

use alloc::string::String;
use alloc::vec::Vec;
use wasip2::http::types::{Fields, IncomingBody, IncomingRequest, OutgoingBody, OutgoingResponse, ResponseOutparam};
use wasip2::io::streams::OutputStream;

#[cfg(feature = "starter")]
pub fn header(req: &IncomingRequest, name: &str) -> String {
    let values = req.headers().get(name);
    values.first().map(|v| String::from_utf8_lossy(v).into_owned()).unwrap_or_default()
}

pub fn read(req: &IncomingRequest) -> Vec<u8> {
    let mut all = Vec::new();
    let Ok(body) = req.consume() else { return all };
    if let Ok(stream) = body.stream() {
        while let Ok(part) = stream.blocking_read(64 * 1024) {
            all.extend_from_slice(&part);
        }
    }
    IncomingBody::finish(body);
    all
}

pub fn answer(out: ResponseOutparam, status: u16, kind: &str, body: &[u8]) {
    let headers = Fields::new();
    let _ = headers.set("content-type", &[kind.as_bytes().to_vec()]);
    let res = OutgoingResponse::new(headers);
    let _ = res.set_status_code(status);
    let Ok(sink) = res.body() else { return };
    ResponseOutparam::set(out, Ok(res));
    if let Ok(stream) = sink.write() {
        write(&stream, body);
    }
    let _ = OutgoingBody::finish(sink, None);
}

/// WASI takes at most 4096 bytes at once.
pub fn write(stream: &OutputStream, all: &[u8]) {
    for part in all.chunks(4096) {
        if stream.blocking_write_and_flush(part).is_err() {
            return;
        }
    }
}

/// Prints a line: it shows up in the function's logs.
pub fn print(line: &str) {
    let stdout = wasip2::cli::stdout::get_stdout();
    write(&stdout, line.as_bytes());
    write(&stdout, b"\n");
}

#[cfg(feature = "probe")]
pub fn print_error(line: &str) {
    let stderr = wasip2::cli::stderr::get_stderr();
    write(&stderr, line.as_bytes());
    write(&stderr, b"\n");
}

/// A variable of the function.
pub fn var(name: &str) -> Option<String> {
    wasip2::cli::environment::get_environment().into_iter().find(|(k, _)| k == name).map(|(_, v)| v)
}

/// `text` as a JSON string.
pub fn json(text: &str) -> String {
    let mut out = String::from("\"");
    for c in text.chars() {
        match c {
            '"' => out.push_str("\\\""),
            '\\' => out.push_str("\\\\"),
            '\n' => out.push_str("\\n"),
            c if c < ' ' => {
                out.push_str("\\u00");
                out.push(if c as u8 >= 16 { '1' } else { '0' });
                out.push(char::from(b"0123456789abcdef"[c as usize % 16]));
            }
            c => out.push(c),
        }
    }
    out.push('"');
    out
}
