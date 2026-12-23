//! A Kild component that does what its call says, down to everything one can do
//! wrong: the tests of `f-wasm component` and of core/component/wasmhost call it.

use alloc::string::String;
use alloc::vec::Vec;
use alloc::{format, vec};
use core::hint::black_box;
use kild::component::host::{self, Call, Failure, Level};

wit_macros::generate!({ path: "../../../wit/kild-component", world: "component", runtime_path: "wit_macros::rt" });

struct Component;
wasip2::cli::command::export!(Component);

impl wasip2::exports::cli::run::Guest for Component {
    fn run() -> Result<(), ()> {
        let var =
            |name| wasip2::cli::environment::get_environment().into_iter().find(|(k, _)| k == name).map(|(_, v)| v);
        host::log(
            Level::Info,
            "ready",
            &format!("{{\"instance\":\"{}\"}}", var("KILD_COMPONENT_INSTANCE").unwrap_or_default()),
        );
        host::log(Level::Debug, "only at debug", "");
        while let Some(Call { id, method, body }) = host::next() {
            let text = String::from_utf8_lossy(&body).into_owned();
            let number: usize = text.parse().unwrap_or(0);
            match method.as_str() {
                "/test/Echo" => host::reply(id, Ok(&body)),
                "/test/Fail" => fail(id, 5, &text),
                "/test/Loop" => loop {
                    black_box(0);
                },
                "/test/Sleep" => {
                    wasip2::clocks::monotonic_clock::subscribe_duration(number as u64 * 1_000_000).block();
                    host::reply(id, Ok(b"slept"));
                }
                // Takes and touches so many MiB, in pieces.
                "/test/Memory" => {
                    let all: Vec<Vec<u8>> = (0..number).map(|_| vec![1u8; 1 << 20]).collect();
                    host::reply(id, Ok(format!("{}", all.len()).as_bytes()));
                }
                "/test/Large" => host::reply(id, Ok(&vec![b'x'; number])),
                "/test/Panic" => {
                    host::log(Level::Error, "panic", "{\"err\":\"on purpose\"}");
                    panic!()
                }
                "/test/Recurse" => host::reply(id, Ok(&[recurse(black_box(1)) as u8])),
                "/test/Forget" => {}
                "/test/Twice" => {
                    host::reply(id, Ok(b"one"));
                    host::reply(id, Ok(b"two"));
                }
                "/test/Return" => return Ok(()),
                "/test/Log" => {
                    (0..number).for_each(|i| host::log(Level::Info, &format!("line {i}"), ""));
                    host::reply(id, Ok(b""));
                }
                "/test/Files" => {
                    let n = wasip2::filesystem::preopens::get_directories().len();
                    let vars = wasip2::cli::environment::get_environment().len();
                    let args = wasip2::cli::environment::get_arguments().len();
                    host::reply(id, Ok(format!("{n} directories, {vars} variables, {args} arguments").as_bytes()));
                }
                "/test/Socket" => {
                    use wasip2::sockets::{instance_network, network, tcp_create_socket};
                    let socket = tcp_create_socket::create_tcp_socket(network::IpAddressFamily::Ipv4);
                    let done = socket.and_then(|s| {
                        let to = network::Ipv4SocketAddress { port: number as u16, address: (127, 0, 0, 1) };
                        s.start_connect(&instance_network::instance_network(), network::IpSocketAddress::Ipv4(to))
                    });
                    host::reply(id, Ok(if done.is_ok() { b"connecting" } else { b"refused" }));
                }
                #[cfg(feature = "component-http")]
                "/test/Fetch" => match fetch(&text) {
                    Ok(status) => host::reply(id, Ok(format!("{status}").as_bytes())),
                    Err(why) => fail(id, 14, why),
                },
                _ => fail(id, 12, "the test component has no such method"),
            }
        }
        host::log(Level::Info, "stopping", "");
        Ok(())
    }
}

fn fail(id: u64, code: u32, message: &str) {
    host::reply(id, Err(&Failure { code, message: message.into() }));
}

#[allow(unconditional_recursion)]
fn recurse(n: u64) -> u64 {
    black_box(recurse(black_box(n + 1))) + 1
}

/// The status of a GET.
#[cfg(feature = "component-http")]
fn fetch(url: &str) -> Result<u16, &'static str> {
    use wasip2::http::types::{ErrorCode, Fields, OutgoingRequest, Scheme};
    let (scheme, rest) = url.split_once("://").unwrap_or(("http", url));
    let (host, path) = rest.split_at(rest.find('/').unwrap_or(rest.len()));
    let name = |code| match code {
        ErrorCode::HttpRequestDenied => "HttpRequestDenied",
        ErrorCode::DestinationIpProhibited => "DestinationIpProhibited",
        _ => "another error",
    };
    let req = OutgoingRequest::new(Fields::new());
    let _ = req.set_scheme(Some(&if scheme == "https" { Scheme::Https } else { Scheme::Http }));
    let _ = req.set_authority(Some(host));
    let _ = req.set_path_with_query(Some(path));
    let wait = wasip2::http::outgoing_handler::handle(req, None).map_err(name)?;
    wait.subscribe().block();
    match wait.get() {
        Some(Ok(Ok(res))) => Ok(res.status()),
        Some(Ok(Err(code))) => Err(name(code)),
        _ => Err("nothing"),
    }
}
