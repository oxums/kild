//! Kild's own world, and components that were compiled before they came.
#![allow(non_snake_case)]

mod common;

use common::*;
use f_wasm::engine::compile_ahead;
use serde_json::{Value, json};

/// A component that answers HTTP (it crashes when asked) and exports more.
fn component(more: &str) -> Vec<u8> {
    wat::parse_str(format!(
        r#"(component
            (import "wasi:http/types@0.2.0" (instance $types
                (export "incoming-request" (type (sub resource))) (export "response-outparam" (type (sub resource)))))
            (alias export $types "incoming-request" (type $req)) (alias export $types "response-outparam" (type $out))
            (core module $h
                (func (export "handle") (param i32 i32) unreachable)
                (func (export "number") (param i32) (result i32) local.get 0))
            (core instance $h (instantiate $h))
            (func $handle (param "request" (own $req)) (param "response-out" (own $out)) (canon lift (core func $h "handle")))
            (func $number (param "batch" u32) (result u32) (canon lift (core func $h "number")))
            (instance $i (export "handle" (func $handle))) (export "wasi:http/incoming-handler@0.2.0" (instance $i))
            {more})"#
    ))
    .unwrap()
}

#[test]
fn TestWorldVersion() {
    run(async {
        let s = Server::start(json!({})).await;
        for (name, theirs) in [
            ("kild:function/queue@0.2.0", "0.2.0"),
            ("kild:function/schedule@0.1.7", "0.1.7"),
            ("kild:function/queue@1.0.0", "1.0.0"),
        ] {
            let bytes =
                component(&format!(r#"(instance $q (export "queue" (func $number))) (export "{name}" (instance $q))"#));
            let error = s.deploy(file("world", &written("world", &bytes))).await.unwrap_err();
            println!("{error}");
            assert!(error.contains(theirs) && error.contains("this runner has 0.1.0"), "{error}");
        }
        let bytes = component(r#"(instance $q) (export "kild:function/email@0.1.0" (instance $q))"#);
        let error = s.deploy(file("world", &written("world", &bytes))).await.unwrap_err();
        assert!(error.contains("email") && error.contains("it has schedule and queue"), "{error}");
    });
}

#[test]
fn TestWorldSignature() {
    run(async {
        let s = Server::start(json!({})).await;
        let bytes = component(
            r#"(instance $q (export "queue" (func $number))) (export "kild:function/queue@0.1.0" (instance $q))"#,
        );
        let error = s.deploy(file("wrong", &written("wrong", &bytes))).await.unwrap_err();
        println!("{error}");
        assert!(error.contains("the component has `func(batch: u32) -> u32`"), "{error}");
        assert!(error.contains("func(batch: record { queue: string, messages: list<record {"), "{error}");
        assert!(error.contains("-> result<list<string>, string>`"), "{error}");
        // A small file can describe a type that would fill the memory as text.
        let bytes = component(&format!(
            r#"(func $long (param "{}" u32) (result u32) (canon lift (core func $h "number")))
            (instance $q (export "queue" (func $long))) (export "kild:function/queue@0.1.0" (instance $q))"#,
            "a".repeat(50_000)
        ));
        let error = s.deploy(file("wrong", &written("wrong", &bytes))).await.unwrap_err();
        assert!(error.contains("the component has `a much longer type`"), "{error}");
        let bytes = component(r#"(instance $q) (export "kild:function/schedule@0.1.0" (instance $q))"#);
        let error = s.deploy(file("wrong", &written("wrong", &bytes))).await.unwrap_err();
        assert!(error.contains("scheduled()") && error.contains("the component has `nothing`"), "{error}");
    });
}

#[test]
fn schedules_and_batches_arrive_as_typed_calls() {
    run(async {
        let s = Server::start(json!({})).await;
        assert_eq!(s.deploy(function("typed", "events")).await.unwrap(), ["http", "schedule", "queue"]);
        assert_eq!(s.deploy(function("plain", "starter")).await.unwrap(), ["http"]);
        let f = s.caller("typed").await;

        let at = 1_766_000_000_000u64;
        let r = f.trigger("schedule", &json!({"cron": "*/5 * * * *", "scheduledTime": at})).await;
        assert_eq!((r.status, r.body.as_str(), r.result.error.as_str()), (204, "", ""));
        assert_eq!(s.lines(&r.invocation).await, [format!("info: scheduled */5 * * * * {at} call 1")]);
        let r = f.trigger("schedule", &json!({"cron": "fail", "scheduledTime": at})).await;
        r.fails(502, "failed", "scheduled() answered with an error: not today");
        f.trigger("schedule", &json!({"cron": "panic", "scheduledTime": at})).await.fails(502, "failed", "crashed");

        let message = |id: &str, body: Value| json!({"id": id, "body": body, "attempts": 2, "timestamp": at});
        let batch = |messages: &[Value]| json!({"queue": "mail", "messages": messages});
        let all =
            [message("a", json!({"to": "é \"x\"", "n": 1.0})), message("b", json!("again")), message("c", json!(null))];
        let r = f.trigger("queue", &batch(&all)).await;
        r.works(r#"{"retry":["b"]}"#);
        assert_eq!(r.header("content-type"), "application/json");
        assert_eq!(
            s.lines(&r.invocation).await,
            [
                "info: batch of 3 from mail call 1".to_string(),
                format!(r#"info: a 2 {at} {{"n":1.0,"to":"é \"x\""}}"#),
                format!(r#"info: b 2 {at} "again""#),
                format!("info: c 2 {at} null"),
            ]
        );
        let r = f.trigger("queue", &batch(&[message("a", json!("fail"))])).await;
        r.fails(502, "failed", "queue() answered with an error: the database is away");
        // More than one call to the host may carry for a guest's own requests.
        let many: Vec<_> = (0..200).map(|n| message(&format!("m{n}"), json!(["again", "x".repeat(5000)]))).collect();
        let r = f.trigger("queue", &batch(&many)).await;
        assert_eq!((r.status, r.body.matches("\"m").count(), r.result.error.as_str()), (200, 200, ""));
        assert!(r.result.peak > 1_000_000);

        // What Kild did not sign for a trigger is HTTP, and so is everything
        // for a function without these exports.
        assert_eq!(f.post("/count", batch(&all).to_string()).await.body, "1");
        let r = s.caller("plain").await.trigger("schedule", &json!({"cron": "x", "scheduledTime": at})).await;
        assert!(r.body.contains(r#""method":"POST","path":"/""#), "{}", r.body);
        let r = f.trigger("queue", &json!({"queue": "mail"})).await;
        r.fails(502, "failed", "must be of one release");
    });
}

#[test]
fn a_batch_counts_as_memory() {
    run(async {
        let s = Server::start(json!({})).await;
        let f = s.with("small", "events", json!({"memoryBytes": 2 << 20})).await;
        let batch = |size: usize| json!({"queue": "q", "messages": [{"id": "a", "body": "x".repeat(size), "attempts": 1, "timestamp": 1}]});
        f.trigger("queue", &batch(100_000)).await.works(r#"{"retry":[]}"#);
        f.trigger("queue", &batch(1_900_000)).await.fails(502, "failed", "limits.memoryMb");
        f.trigger("queue", &batch(3_000_000)).await.fails(502, "failed", "take fewer messages at once");
        let project = s.runner.memory.used.load(std::sync::atomic::Ordering::Relaxed);
        assert_eq!(project, 0, "all of it is given back");
    });
}

fn starter() -> Vec<u8> {
    std::fs::read(guest("starter")).unwrap()
}

#[test]
fn TestPrecompiledRefused() {
    run(async {
        let s = Server::start(json!({})).await;
        let native = written("app.cwasm", &compile_ahead(&starter(), false, false).unwrap());
        let trusted = json!({"precompiled": true});
        let error = s.deploy(file("native", &native)).await.unwrap_err();
        println!("{error}");
        assert!(error.contains("outside the sandbox"), "{error}");
        assert!(error.contains("functions.wasm.allow_precompiled"), "{error}");
        s.deploy(with(file("native", &native), trusted.clone())).await.unwrap();
        let f = s.caller("native").await;
        assert!(f.get("/x").await.body.contains(r#""version":"one""#));
        // The same file, no longer trusted: what runs already is no excuse.
        assert!(s.deploy(file("native", &native)).await.unwrap_err().contains("outside the sandbox"));
        // Trust in a digest is not trust in any program.
        for (name, bytes) in [("elf", &b"\x7fELF\x02\x01\x01\0\0\0\0\0"[..]), ("mz", b"MZ\x90\0\x03\0\0\0")] {
            let error = s.deploy(with(file("other", &written(name, bytes)), trusted.clone())).await.unwrap_err();
            assert!(error.contains("not a component that Wasmtime precompiled"), "{error}");
        }
        s.deploy(with(function("wasm", "starter"), trusted)).await.unwrap();
        assert!(compile_ahead(&std::fs::read(native).unwrap(), false, false).unwrap_err().contains("already"));
    });
}

#[test]
fn TestPrecompiledMismatch() {
    run(async {
        let s = Server::start(json!({})).await;
        let native = compile_ahead(&starter(), false, false).unwrap();
        // The file names its version and processor in Wasmtime's own section.
        let patched = |from: &str, to: &str| {
            assert_eq!(from.len(), to.len());
            let at: Vec<_> =
                (0..native.len() - from.len()).filter(|i| native[*i..].starts_with(from.as_bytes())).collect();
            assert!(!at.is_empty(), "the file does not name {from}");
            let mut bytes = native.clone();
            at.into_iter().for_each(|i| bytes[i..i + to.len()].copy_from_slice(to.as_bytes()));
            bytes
        };
        let arch = std::env::consts::ARCH;
        let other = if arch == "x86_64" { "mips64" } else { "riscv64" };
        for (name, bytes, says) in [
            ("version", patched(f_wasm::WASMTIME, "48.0.11"), "incompatible version '48.0.11'"),
            ("arch", patched(arch, other), "architecture"),
            ("settings", compile_ahead(&starter(), false, true).unwrap(), "fuel"),
        ] {
            let native = with(file("misfit", &written(name, &bytes)), json!({"precompiled": true}));
            let error = s.deploy(native).await.unwrap_err();
            println!("{name}: {error}");
            assert!(error.contains("does not fit this runner (Wasmtime 48.0.12"), "{error}");
            assert!(error.contains(says) && error.contains("f-wasm compile app.wasm"), "{error}");
        }
    });
}
