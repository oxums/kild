//! `f-wasm component`: one Kild component as WebAssembly, driven like Kild does.

mod common;

use common::*;
use serde_json::{Value, json};
use std::io::{BufRead, BufReader, Read, Write};
use std::path::PathBuf;
use std::process::{Child, ChildStdin, Command, Stdio};
use std::sync::mpsc::{Receiver, channel};
use std::time::{Duration, Instant};

const MIB: u64 = 1 << 20;

struct Component {
    child: Child,
    stdin: Option<ChildStdin>,
    /// id, code, body
    answers: Receiver<(u64, u32, String)>,
    log: Receiver<Value>,
    calls: u64,
}

fn settings(file: PathBuf) -> Value {
    json!({
        "file": file,
        "instance": "cmp_1",
        "logLevel": "info",
        "memoryBytes": 32 * MIB,
        "runnerMemoryBytes": 1024 * MIB,
        "compileThreads": 2,
        "startTimeoutMs": 60_000,
        "callTimeoutMs": 1000,
        "maxMessageBytes": MIB,
        "logLines": 50,
        "logLineBytes": 1000,
        "tableElements": 10_000,
        "instances": 50,
        "handles": 1000,
        "requests": 4,
        "connectTimeoutMs": 2000,
        "internet": null,
        "node": node(&[]),
        "sandbox": "best-effort",
    })
}

impl Component {
    fn start(settings: Value) -> Component {
        let mut child = Command::new(env!("CARGO_BIN_EXE_f-wasm"))
            .arg("component")
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped())
            .spawn()
            .unwrap();
        let (mut out, err) = (child.stdout.take().unwrap(), BufReader::new(child.stderr.take().unwrap()));
        let (tx, answers) = channel();
        std::thread::spawn(move || {
            let mut length = [0; 4];
            while out.read_exact(&mut length).is_ok() {
                let mut frame = vec![0; u32::from_be_bytes(length) as usize];
                out.read_exact(&mut frame).unwrap();
                let id = u64::from_be_bytes(frame[..8].try_into().unwrap());
                let code = u32::from_be_bytes(frame[8..12].try_into().unwrap());
                _ = tx.send((id, code, String::from_utf8(frame[12..].into()).unwrap()));
            }
        });
        let (tx, log) = channel();
        std::thread::spawn(move || {
            for line in err.lines() {
                let line = line.unwrap();
                _ = tx.send(serde_json::from_str(&line).unwrap_or_else(|e| panic!("{e}: {line}")));
            }
        });
        let mut c = Component { stdin: child.stdin.take(), child, answers, log, calls: 0 };
        c.say(settings.to_string().as_bytes());
        c
    }

    /// One that runs.
    fn ready(changes: Value) -> Component {
        Component::ready_as("component", changes)
    }

    fn ready_as(name: &str, changes: Value) -> Component {
        let c = Component::start(with(settings(guest(name)), changes));
        assert_eq!(c.next(), (0, 0, String::new()));
        c
    }

    /// What it says instead of starting.
    fn refused(settings: Value) -> String {
        let mut c = Component::start(settings);
        let (id, code, why) = c.next();
        assert!(id == 0 && code != 0, "{id} {code} {why}");
        c.exits(1);
        why
    }

    fn say(&mut self, frame: &[u8]) {
        let stdin = self.stdin.as_mut().unwrap();
        stdin.write_all(&(frame.len() as u32).to_be_bytes()).and_then(|()| stdin.write_all(frame)).unwrap();
        stdin.flush().unwrap();
    }

    fn next(&self) -> (u64, u32, String) {
        self.answers.recv_timeout(Duration::from_secs(90)).expect("an answer")
    }

    fn call(&mut self, method: &str, body: &str) -> (u32, String) {
        self.calls += 1;
        let method = format!("/test/{method}");
        let mut frame = self.calls.to_be_bytes().to_vec();
        frame.extend((method.len() as u16).to_be_bytes());
        frame.extend(method.as_bytes());
        frame.extend(body.as_bytes());
        self.say(&frame);
        let (id, code, body) = self.next();
        assert_eq!(id, self.calls);
        (code, body)
    }

    /// The call's error is also why the process ends.
    fn dies(mut self, method: &str, body: &str, code: u32, says: &str) {
        let (got, why) = self.call(method, body);
        assert!(got == code && why.contains(says), "{method}: {got} {why}");
        assert_eq!(self.next(), (0, code, why));
        self.exits(1);
    }

    fn exits(&mut self, code: i32) {
        let until = Instant::now() + Duration::from_secs(20);
        while Instant::now() < until {
            if let Some(status) = self.child.try_wait().unwrap() {
                assert_eq!(status.code(), Some(code));
                return;
            }
            std::thread::sleep(Duration::from_millis(20));
        }
        panic!("the process did not exit");
    }
}

impl Drop for Component {
    fn drop(&mut self) {
        _ = self.child.kill();
        _ = self.child.wait();
    }
}

fn ok(text: &str) -> (u32, String) {
    (0, text.into())
}

#[test]
fn a_component_answers_calls_until_stdin_ends() {
    let mut c = Component::ready(json!({}));
    assert_eq!(c.call("Echo", "hello"), ok("hello"));
    assert_eq!(c.call("Fail", "no such project"), (5, "no such project".into()));
    let (code, why) = c.call("Forget", "");
    assert!(code == 13 && why.contains("without answering"), "{why}");
    assert_eq!(c.call("Files", ""), ok("0 directories, 2 variables, 0 arguments"));
    assert_eq!(c.call("Socket", "80"), ok("refused"));
    let (code, why) = c.call("Large", "2000000");
    assert!(code == 8 && why.contains("component.wasm.max_message"), "{why}");
    // Many calls are no more than one: memory and time are each call's own.
    (0..20).for_each(|_| assert_eq!(c.call("Sleep", "100"), ok("slept")));
    drop(c.stdin.take());
    c.exits(0);
    let log: Vec<Value> = c.log.iter().collect();
    let ready = log.iter().find(|l| l["msg"] == "ready").expect("its first line");
    assert_eq!((&ready["level"], &ready["instance"]), (&json!("info"), &json!("cmp_1")));
    assert!(log.iter().any(|l| l["msg"] == "stopping"), "it stops by itself: {log:?}");
    assert!(!log.iter().any(|l| l["msg"] == "only at debug"));
}

#[test]
fn stdin_ends_during_a_call() {
    let mut c = Component::ready(json!({"callTimeoutMs": 60_000}));
    let mut frame = 1u64.to_be_bytes().to_vec();
    frame.extend([0, 10]);
    frame.extend(b"/test/Loop");
    c.say(&frame);
    drop(c.stdin.take());
    c.exits(0);
}

#[test]
fn a_limit_ends_the_component_and_says_which() {
    let start = || Component::ready(json!({}));
    start().dies("Loop", "", 4, "component.wasm.call_timeout");
    start().dies("Sleep", "5000", 4, "component.wasm.call_timeout");
    start().dies("Memory", "100", 8, "component.wasm.memory");
    start().dies("Recurse", "", 13, "endless recursion");
    start().dies("Panic", "", 13, "The last error in its log: panic: on purpose");
    start().dies("Return", "", 13, "ended by itself");
    let mut c = start();
    assert_eq!(c.call("Twice", ""), ok("one"));
    let (id, _, why) = c.next();
    assert!(id == 0 && why.contains("which is not the one it has"), "{why}");
}

#[test]
fn a_call_writes_so_many_lines() {
    let mut c = Component::ready(json!({}));
    assert_eq!(c.call("Log", "3000"), ok(""));
    drop(c.stdin.take());
    c.exits(0);
    let log: Vec<Value> = c.log.iter().collect();
    assert!(log.iter().filter(|l| l["msg"].as_str().unwrap().starts_with("line")).count() == 50);
    assert!(log.iter().any(|l| l["msg"].as_str().unwrap().contains("component.wasm.log_lines")), "{log:?}");
}

#[test]
fn only_a_component_that_declares_what_it_imports_starts() {
    let refused = |name: &str, bytes: &[u8]| Component::refused(settings(written(name, bytes)));
    for (name, bytes, says) in [
        ("module.wasm", &wat::parse_str("(module)").unwrap()[..], "core WebAssembly module"),
        ("elf.wasm", b"\x7fELF\x02\x01\x01\0\0\0", "native code"),
        ("pe.wasm", b"MZ\x90\0\x03\0\0\0", "native code"),
        ("macho.wasm", b"\xcf\xfa\xed\xfe\x07\0\0\x01", "native code"),
        ("text.wasm", b"export default {}", "not WebAssembly"),
        ("empty.wasm", &wat::parse_str("(component)").unwrap(), "no Kild component"),
        (
            "nn.wasm",
            &wat::parse_str(r#"(component (import "wasi:nn/graph@0.2.0" (instance)))"#).unwrap(),
            "wasi:nn/graph@0.2.0",
        ),
        (
            "newer.wasm",
            &wat::parse_str(r#"(component (import "kild:component/host@0.2.0" (instance)))"#).unwrap(),
            "update Kild",
        ),
    ] {
        let why = refused(name, bytes);
        assert!(why.contains(says), "{name}: {why}");
    }
    let why = Component::refused(settings(guest("component-http")));
    assert!(why.contains("wasi:http/") && why.contains("{name: internet"), "{why}");
    let why = Component::refused(settings(PathBuf::from("no-such.wasm")));
    assert!(why.contains("Install its package again"), "{why}");
    let why = Component::refused(with(settings(guest("component")), json!({"startTimeoutMs": 1})));
    assert!(why.contains("component.wasm.start_timeout"), "{why}");
    let why = Component::refused(with(settings(guest("component")), json!({"memoryBytes": 1000})));
    assert!(why.contains("component.wasm.memory"), "{why}");
    let why = Component::refused(with(settings(guest("component")), json!({"surprise": 1})));
    assert!(why.contains("do not match this f-wasm"), "{why}");
}

/// Its own web server is on this machine, which is why the first two are
/// refused and the third needs the admin's exception.
#[test]
fn requests_reach_the_declared_hosts_only() {
    let web = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let port = web.local_addr().unwrap().port();
    std::thread::spawn(move || {
        for stream in web.incoming() {
            let mut stream = stream.unwrap();
            _ = stream.read(&mut [0; 4096]);
            _ = stream.write_all(b"HTTP/1.1 204 No Content\r\n\r\n");
        }
    });
    let url = |host: &str| format!("http://{host}:{port}/");
    let mut c = Component::ready_as("component-http", json!({"internet": ["localhost"]}));
    assert_eq!(c.call("Fetch", &url("example.com")), (14, "HttpRequestDenied".into()));
    assert_eq!(c.call("Fetch", &url("localhost")), (14, "DestinationIpProhibited".into()));
    drop(c.stdin.take());
    c.exits(0);
    let log: Vec<String> = c.log.iter().map(|l| l["msg"].as_str().unwrap().to_string()).collect();
    for says in ["manifest.yaml", "component.wasm.allow_cidrs"] {
        assert!(log.iter().any(|l| l.contains("this component's request") && l.contains(says)), "{says}: {log:?}");
    }
    // Windows takes two seconds to find out that nothing listens on ::1.
    let patient = json!({"internet": ["localhost"], "node": node(&["127.0.0.0/8", "::1/128"]), "callTimeoutMs": 20_000, "connectTimeoutMs": 10_000});
    let mut c = Component::ready_as("component-http", patient);
    assert_eq!(c.call("Fetch", &url("localhost")), ok("204"));
    let few = Component::ready_as("component-http", json!({"internet": ["localhost"], "handles": 1}));
    few.dies("Fetch", &url("localhost"), 8, "component.wasm.handles");
}

/// Kernels without Landlock cannot pass, and there is no other way to say so:
/// CI has one (tests/sandbox.rs asks the same).
#[test]
#[cfg(target_os = "linux")]
fn it_runs_behind_every_wall() {
    let strict = |changes: Value| with(json!({"sandbox": "strict"}), changes);
    let mut c = Component::ready(strict(json!({})));
    assert_eq!(c.call("Echo", "hello"), ok("hello"));
    let status = std::fs::read_to_string(format!("/proc/{}/status", c.child.id())).unwrap();
    for line in ["NoNewPrivs:\t1", "Seccomp:\t2", "CapEff:\t0000000000000000"] {
        assert!(status.contains(line), "{line}: {status}");
    }
    let mut c = Component::ready_as("component-http", strict(json!({"internet": []})));
    assert_eq!(c.call("Fetch", "http://10.0.0.1/"), (14, "DestinationIpProhibited".into()));
    // A compiler that takes too much memory takes it from nobody else.
    let mut c = Component::start(with(
        settings(guest("component")),
        strict(json!({"runnerMemoryBytes": MIB, "memoryBytes": MIB})),
    ));
    let until = Instant::now() + Duration::from_secs(60);
    while c.child.try_wait().unwrap().is_none_or(|s| s.success()) {
        assert!(Instant::now() < until, "it runs with 2 MiB");
        std::thread::sleep(Duration::from_millis(20));
    }
}

/// The SDK is published as a crate, so it has a copy.
#[test]
fn the_sdk_has_the_same_wit() {
    assert_eq!(
        include_str!("../../../wit/kild-component/kild-component.wit"),
        include_str!("../../../sdk/rust/wit/kild-component.wit")
    );
}
