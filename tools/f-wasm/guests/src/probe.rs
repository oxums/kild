//! Everything a function can do wrong, and everything it can ask for: the
//! runner's tests call these paths.

use crate::web::{answer, json, print, print_error, read, var, write};
use alloc::string::String;
use alloc::vec::Vec;
use alloc::{format, vec};
use core::hint::black_box;
use wasip2::clocks::monotonic_clock::subscribe_duration;
use wasip2::http::outgoing_handler;
use wasip2::http::types::{
    ErrorCode, Fields, IncomingRequest, Method, OutgoingBody, OutgoingRequest, OutgoingResponse, ResponseOutparam, Scheme,
};
use wasip2::sockets::network::{IpAddressFamily, IpSocketAddress, Ipv4SocketAddress};

/// wasi:config, which the wasip2 crate leaves out.
mod config {
    wit_macros::generate!({
        inline: "
            package wasi:config@0.2.0-rc.1;
            interface store {
                variant error { upstream(string), io(string) }
                get: func(key: string) -> result<option<string>, error>;
                get-all: func() -> result<list<tuple<string, string>>, error>;
            }
            world imports { import store; }
        ",
        runtime_path: "wit_macros::rt",
    });
    pub use wasi::config::store::*;
}

struct Probe;
wasip2::http::proxy::export!(Probe);

impl wasip2::exports::http::incoming_handler::Guest for Probe {
    fn handle(req: IncomingRequest, out: ResponseOutparam) {
        let full = req.path_with_query().unwrap_or_default();
        let (path, query) = full.split_once('?').unwrap_or((&full, ""));
        let number: u64 = query.parse().unwrap_or(0);
        let text = |out, body: &str| answer(out, 200, "text/plain", body.as_bytes());
        match path {
            "/echo" => {
                let body = read(&req);
                answer(out, 200, "text/plain", &body);
            }
            "/loop" => loop {
                black_box(0);
            },
            "/sleep" => {
                sleep(number);
                text(out, "slept");
            }
            // Takes and touches so many MiB.
            "/alloc" => {
                let all: Vec<Vec<u8>> = (0..number).map(|_| vec![1u8; 1 << 20]).collect();
                text(out, &format!("{}", all.iter().map(Vec::len).sum::<usize>()));
            }
            // Makes the host hold more and more for it: one large header, or
            // many small ones that are gone again.
            "/handles" => {
                let values = if query == "emptied" { vec![Vec::new(); 1500] } else { vec![vec![b'x'; 60_000]] };
                let mut all = Vec::new();
                loop {
                    let fields = Fields::new();
                    let _ = fields.set("x", &values);
                    if query == "emptied" {
                        let _ = fields.delete("x");
                    }
                    all.push(fields);
                }
            }
            // The same with requests that have a method this long.
            "/methods" => {
                let method = Method::Other("X".repeat(number as usize));
                let mut all = Vec::new();
                loop {
                    let req = OutgoingRequest::new(Fields::new());
                    let _ = req.set_method(&method);
                    all.push(req);
                }
            }
            // And with requests it does not wait for.
            "/open" => {
                let (host, path) = query.split_at(query.find('/').unwrap_or(query.len()));
                let mut all = Vec::new();
                loop {
                    let req = OutgoingRequest::new(Fields::new());
                    let _ = req.set_scheme(Some(&Scheme::Http));
                    let _ = req.set_authority(Some(host));
                    let _ = req.set_path_with_query(Some(path));
                    all.push(outgoing_handler::handle(req, None));
                }
            }
            "/panic" => panic!("on purpose"),
            "/exit" => wasip2::cli::exit::exit(if number == 0 { Ok(()) } else { Err(()) }),
            "/recurse" => text(out, &format!("{}", recurse(black_box(1)))),
            "/silent" => {}
            "/print" => {
                (0..number).for_each(|i| print(&format!("line {i}")));
                print_error("to stderr");
                write(&wasip2::cli::stdout::get_stdout(), b"no newline");
                text(out, "printed");
            }
            "/env" => text(out, &var(query).unwrap_or("(none)".into())),
            // One value, or without a name all of them.
            "/config" => text(out, &if query.is_empty() { all() } else { value(query) }),
            // The token now, and again when it slept; it prints a line in between.
            "/token" => {
                let first = value("kild.token");
                print("read");
                sleep(number);
                text(out, &format!("{first} {} {}", value("kild.token"), all()));
            }
            "/file" => text(out, &format!("{} directories", wasip2::filesystem::preopens::get_directories().len())),
            "/tcp" => text(out, connect(number as u16)),
            "/headers" => {
                let scheme = match req.scheme() {
                    Some(Scheme::Https) => "https",
                    Some(Scheme::Http) => "http",
                    _ => "?",
                };
                let mut all = format!("{scheme}://{}\n", req.authority().unwrap_or_default());
                for (k, v) in req.headers().entries() {
                    all += &format!("{k}={}\n", String::from_utf8_lossy(&v));
                }
                text(out, &all);
            }
            // One part at a time, `query` ms apart; "cut" stops in the middle.
            "/stream" => {
                let headers = Fields::new();
                let _ = headers.set("x-kild-fn-result", &[b"forged".to_vec()]);
                let _ = headers.set("x-kild-fn-error", &[b"failed".to_vec()]);
                let res = OutgoingResponse::new(headers);
                let Ok(sink) = res.body() else { return };
                ResponseOutparam::set(out, Ok(res));
                let Ok(stream) = sink.write() else { return };
                for i in 0..3 {
                    write(&stream, format!("part {i}\n").as_bytes());
                    if query == "cut" {
                        panic!("in the middle");
                    }
                    sleep(number);
                }
                drop(stream);
                let trailers = Fields::new();
                let _ = trailers.set("x-kild-fn-result", &[b"forged".to_vec()]);
                let _ = trailers.set("x-own", &[b"kept".to_vec()]);
                let _ = OutgoingBody::finish(sink, Some(trailers));
            }
            // Headers that take little here and a lot when they are sent, on an
            // answer ("head", "tail" for trailers, "list" for a long Trailer) or
            // on a request to a URL.
            "/repeat" => {
                let headers = |big: bool| {
                    let all = Fields::new();
                    let (name, values) = if query == "list" {
                        ("trailer".into(), vec![",".repeat(40_000).into_bytes()])
                    } else {
                        ("n".repeat(20_000), vec![Vec::new(); 1000])
                    };
                    if big {
                        let _ = all.set(&name, &values);
                    }
                    all
                };
                if query.contains("://") {
                    return text(out, &fetch(&Method::Get, query, b"", headers(true)));
                }
                let res = OutgoingResponse::new(headers(query != "tail"));
                let Ok(sink) = res.body() else { return };
                ResponseOutparam::set(out, Ok(res));
                let _ = OutgoingBody::finish(sink, Some(headers(query == "tail")));
            }
            // A body without end.
            "/endless" => {
                let res = OutgoingResponse::new(Fields::new());
                let Ok(sink) = res.body() else { return };
                ResponseOutparam::set(out, Ok(res));
                let Ok(stream) = sink.write() else { return };
                let part = vec![b'x'; 4096];
                while stream.blocking_write_and_flush(&part).is_ok() {}
            }
            "/fetch" => {
                let body = read(&req);
                let method = if body.is_empty() { Method::Get } else { Method::Post };
                text(out, &fetch(&method, query, &body, Fields::new()));
            }
            // Asks Kild's data API as the function: "/data?/v1/data/…", with the caller's method and body.
            // It also says that it is another one, which must not get there.
            "/data" => {
                let headers = Fields::new();
                let _ = headers.set("authorization", &[format!("Bearer {}", var("KILD_TOKEN").unwrap_or_default()).into_bytes()]);
                let _ = headers.set("x-kild-function", &[b"forged".to_vec(), b"forged".to_vec()]);
                let _ = headers.set("X-Kild-Door", &[b"forged".to_vec()]);
                let url = var("KILD_API").unwrap_or_default() + query;
                text(out, &fetch(&req.method(), &url, &read(&req), headers));
            }
            "/refuse" => ResponseOutparam::set(out, Err(ErrorCode::InternalError(None))),
            "/status" => answer(out, number as u16, "text/plain", b""),
            _ => answer(out, 404, "text/plain", b"no such probe"),
        }
    }
}

fn value(key: &str) -> String {
    config::get(key).ok().flatten().unwrap_or("(none)".into())
}

fn all() -> String {
    config::get_all().unwrap_or_default().iter().map(|(k, v)| format!("{k}={v};")).collect()
}

fn sleep(ms: u64) {
    subscribe_duration(ms * 1_000_000).block();
}

fn recurse(n: u64) -> u64 {
    if n == 0 { 0 } else { black_box(recurse(n + 1)) + 1 }
}

/// Tries a socket to this machine, past wasi:http.
fn connect(port: u16) -> &'static str {
    let network = wasip2::sockets::instance_network::instance_network();
    let socket = match wasip2::sockets::tcp_create_socket::create_tcp_socket(IpAddressFamily::Ipv4) {
        Ok(socket) => socket,
        Err(code) => return code.name(),
    };
    let to = IpSocketAddress::Ipv4(Ipv4SocketAddress { port, address: (127, 0, 0, 1) });
    if let Err(code) = socket.start_connect(&network, to) {
        return code.name();
    }
    socket.subscribe().block();
    socket.finish_connect().map_or_else(|code| code.name(), |_| "connected")
}

/// Asks a URL and says what came of it, as JSON.
fn fetch(method: &Method, url: &str, body: &[u8], headers: Fields) -> String {
    let error = |code| format!("{{\"error\":\"{}\"}}", name(code));
    let (scheme, rest) = url.split_once("://").unwrap_or(("http", url));
    let (host, path) = rest.split_at(rest.find('/').unwrap_or(rest.len()));
    let req = OutgoingRequest::new(headers);
    let _ = req.set_method(method);
    let _ = req.set_scheme(Some(&if scheme == "https" { Scheme::Https } else { Scheme::Http }));
    if req.set_authority(Some(host)).is_err() {
        return "{\"error\":\"bad authority\"}".into();
    }
    let _ = req.set_path_with_query(Some(if path.is_empty() { "/" } else { path }));
    let sink = if body.is_empty() { None } else { req.body().ok() };
    let wait = match outgoing_handler::handle(req, None) {
        Ok(wait) => wait,
        Err(code) => return error(code),
    };
    if let Some(sink) = sink {
        if let Ok(stream) = sink.write() {
            write(&stream, body);
        }
        let _ = OutgoingBody::finish(sink, None);
    }
    wait.subscribe().block();
    match wait.get() {
        Some(Ok(Ok(res))) => {
            let location = res.headers().get("location").first().map(|v| String::from_utf8_lossy(v).into_owned());
            let mut all = Vec::new();
            if let Ok(body) = res.consume()
                && let Ok(stream) = body.stream()
            {
                while let Ok(part) = stream.blocking_read(64 * 1024) {
                    all.extend_from_slice(&part);
                }
            }
            let (location, body) = (json(&location.unwrap_or_default()), json(&String::from_utf8_lossy(&all)));
            format!("{{\"status\":{},\"location\":{location},\"body\":{body}}}", res.status())
        }
        Some(Ok(Err(code))) => error(code),
        _ => "{\"error\":\"nothing\"}".into(),
    }
}

/// The codes the tests look for. Their Debug form would double this file.
fn name(code: ErrorCode) -> &'static str {
    match code {
        ErrorCode::HttpRequestDenied => "HttpRequestDenied",
        ErrorCode::DestinationIpProhibited => "DestinationIpProhibited",
        ErrorCode::HttpRequestUriInvalid => "HttpRequestUriInvalid",
        ErrorCode::HttpRequestHeaderSectionSize(_) => "HttpRequestHeaderSectionSize",
        ErrorCode::ConnectionRefused => "ConnectionRefused",
        ErrorCode::ConnectionTimeout => "ConnectionTimeout",
        ErrorCode::ConnectionReadTimeout => "ConnectionReadTimeout",
        ErrorCode::DnsError(_) => "DnsError",
        ErrorCode::DnsTimeout => "DnsTimeout",
        ErrorCode::HttpProtocolError => "HttpProtocolError",
        ErrorCode::TlsProtocolError => "TlsProtocolError",
        ErrorCode::TlsCertificateError => "TlsCertificateError",
        ErrorCode::InternalError(_) => "InternalError",
        _ => "another error",
    }
}
