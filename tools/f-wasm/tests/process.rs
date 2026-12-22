//! The program itself: settings and commands on stdin, events on stdout.

mod common;

use common::*;
use serde_json::{Value, json};
use std::io::{BufRead, BufReader, Write};
use std::process::{Child, ChildStdin, Command, Stdio};
use std::sync::mpsc::{Receiver, channel};
use std::time::{Duration, Instant};

struct Program {
    child: Child,
    stdin: Option<ChildStdin>,
    events: Receiver<Value>,
}

impl Program {
    fn start(first: &str) -> Program {
        let mut child =
            Command::new(env!("CARGO_BIN_EXE_f-wasm")).stdin(Stdio::piped()).stdout(Stdio::piped()).spawn().unwrap();
        let out = BufReader::new(child.stdout.take().unwrap());
        let (tx, events) = channel();
        std::thread::spawn(move || {
            for line in out.lines() {
                let line = line.unwrap();
                let event = serde_json::from_str(&line).unwrap_or_else(|e| panic!("{e}: {line}"));
                if tx.send(event).is_err() {
                    break;
                }
            }
        });
        let mut p = Program { stdin: child.stdin.take(), child, events };
        p.say(first);
        p
    }

    fn say(&mut self, line: &str) {
        writeln!(self.stdin.as_mut().unwrap(), "{line}").unwrap();
    }

    fn next(&self) -> Value {
        self.events.recv_timeout(Duration::from_secs(60)).expect("an event")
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
        panic!("the program did not exit");
    }
}

impl Drop for Program {
    fn drop(&mut self) {
        let _ = self.child.kill();
        let _ = self.child.wait();
    }
}

#[test]
fn it_deploys_serves_and_drains() {
    let mut p = Program::start(&settings().to_string());
    let ready = p.next();
    assert_eq!((&ready["event"], &ready["network"]), (&json!("ready"), &json!("tcp")), "{ready}");
    assert_eq!(ready["version"], f_wasm::VERSION);
    assert!(text(&ready["version"]).contains("(Wasmtime 48.0."));
    println!("{ready}");

    p.say(&json!({"id": 1, "op": "deploy", "function": function("res_1", "probe")}).to_string());
    assert_eq!(p.next(), json!({"event": "reply", "id": 1, "exports": ["http"]}));
    p.say(
        &json!({"id": 2, "op": "deploy", "function": with(function("res_2", "probe"), json!({"digest": "sha256:00"}))})
            .to_string(),
    );
    let reply = p.next();
    assert_eq!((&reply["event"], &reply["id"]), (&json!("reply"), &json!(2)));
    assert!(text(&reply["error"]).contains("changed"), "{reply}");
    p.say(&json!({"id": 3, "op": "node", "node": node(&["10.0.0.0/8"])}).to_string());
    assert_eq!(p.next(), json!({"event": "reply", "id": 3}));

    let access = json!({"res_1": {"token": "kdt_one", "ends": 1766000000000u64, "origin": "https://kild.example.com"}});
    p.say(&json!({"id": 5, "op": "api", "address": "127.0.0.1:40123", "key": "k", "functions": access}).to_string());
    assert_eq!(p.next(), json!({"event": "reply", "id": 5}));
    p.say(r#"{"id":6,"op":"api","address":"10.0.0.1:80","key":"k","functions":{}}"#);
    assert!(text(&p.next()["error"]).contains("loopback"));

    let address = text(&ready["address"]);
    run(async {
        let conn = connect(tokio::net::TcpStream::connect(&address).await.unwrap()).await;
        let f = Caller { id: "res_1".into(), conn };
        f.get("/env?KILD_TOKEN").await.works("kdt_one");
        f.post("/echo", "hello").await.works("hello");
        let r = f.get("/print?1").await;
        let lines: Vec<Value> = (0..3).map(|_| p.next()).collect();
        assert!(lines.iter().all(|l| l["event"] == "log" && l["invocation"] == r.invocation.as_str()), "{lines:?}");

        // A drain lets the answer under way finish, takes nothing new and exits.
        let mut res = f.open(request("GET", "/stream?500"), "", &invocation(), 0).await;
        http_body_util::BodyExt::frame(res.body_mut()).await.unwrap().unwrap();
        p.say(r#"{"id":4,"op":"drain"}"#);
        tokio::time::sleep(Duration::from_millis(200)).await;
        assert!(tokio::net::TcpStream::connect(&address).await.is_err(), "it still listens");
        let r = Reply::read(res, Instant::now()).await;
        assert_eq!((r.body.as_str(), r.result.error.as_str()), ("part 1\npart 2\n", ""));
    });
    p.exits(0);
}

#[test]
fn a_drain_gives_up_at_its_limit() {
    let mut p = Program::start(&with(settings(), json!({"drainMs": 300})).to_string());
    let address = text(&p.next()["address"]);
    p.say(&json!({"id": 1, "op": "deploy", "function": function("res_1", "probe")}).to_string());
    p.next();
    run(async {
        let conn = connect(tokio::net::TcpStream::connect(&address).await.unwrap()).await;
        let f = Caller { id: "res_1".into(), conn };
        let _open = f.open(request("GET", "/stream?60000"), "", &invocation(), 0).await;
        let started = Instant::now();
        p.say(r#"{"id":2,"op":"drain"}"#);
        p.exits(0);
        assert!(started.elapsed() < Duration::from_secs(3));
    });
}

#[test]
fn the_end_of_stdin_ends_it_even_while_a_guest_loops() {
    let mut p = Program::start(&settings().to_string());
    let address = text(&p.next()["address"]);
    p.say(&json!({"id": 1, "op": "deploy", "function": function("res_1", "probe")}).to_string());
    p.next();
    run(async {
        let conn = connect(tokio::net::TcpStream::connect(&address).await.unwrap()).await;
        let f = Caller { id: "res_1".into(), conn };
        tokio::spawn(async move { f.open(request("GET", "/loop"), "", &invocation(), 0).await });
        tokio::time::sleep(Duration::from_millis(200)).await;
    });
    p.stdin = None;
    p.exits(0);
}

#[test]
fn bad_settings_and_commands_are_fatal_and_say_why() {
    let mut unknown = settings();
    unknown["newSetting"] = json!(1);
    let mut missing = settings();
    missing.as_object_mut().unwrap().remove("poolSlots");
    let mut open = settings();
    open["listen"]["address"] = json!("0.0.0.0:0");
    let mut key = settings();
    key["key"] = json!("abcd");
    for (first, says) in [
        ("nonsense".to_string(), "do not match this f-wasm"),
        (unknown.to_string(), "newSetting"),
        (missing.to_string(), "poolSlots"),
        (open.to_string(), "loopback"),
        (key.to_string(), "64 hex"),
    ] {
        let mut p = Program::start(&first);
        let fatal = p.next();
        assert_eq!(fatal["event"], "fatal", "{fatal}");
        assert!(text(&fatal["error"]).contains(says), "{fatal}");
        p.exits(1);
    }
    let mut p = Program::start(&settings().to_string());
    p.next();
    p.say(r#"{"id":1,"op":"dance"}"#);
    let fatal = p.next();
    assert!(fatal["event"] == "fatal" && text(&fatal["error"]).contains("dance"), "{fatal}");
    p.exits(1);
}
