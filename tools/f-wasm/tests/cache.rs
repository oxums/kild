//! Compiled code from another runner: it is used when Kild's server signed it
//! for this component and this target, and otherwise as if it were not there.

mod common;

use common::*;
use f_wasm::sign::{hex, unhex};
use ring::signature::{Ed25519KeyPair, KeyPair};
use serde_json::{Value, json};
use std::io::Write;
use std::path::Path;
use std::process::{Command, Output, Stdio};

/// Runs `f-wasm precompile`, on Linux behind every wall.
fn precompile(target: &str, component: &[u8], changes: Value) -> Output {
    let order = with(
        json!({"target": target, "maxBytes": 64 << 20, "memoryBytes": 2u64 << 30, "threads": 2,
            "sandbox": if cfg!(target_os = "linux") { "strict" } else { "best-effort" }}),
        changes,
    );
    let mut child = Command::new(env!("CARGO_BIN_EXE_f-wasm"))
        .arg("precompile")
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .unwrap();
    let mut stdin = child.stdin.take().unwrap();
    let component = component.to_vec();
    let writer = std::thread::spawn(move || {
        // It may end before it read everything.
        _ = writeln!(stdin, "{order}").and_then(|()| stdin.write_all(&component));
    });
    let out = child.wait_with_output().unwrap();
    writer.join().unwrap();
    out
}

fn compiled(target: &str, name: &str) -> Vec<u8> {
    let out = precompile(target, &std::fs::read(guest(name)).unwrap(), json!({}));
    assert!(out.status.success(), "{}", String::from_utf8_lossy(&out.stderr));
    if cfg!(target_os = "linux") {
        assert!(out.stderr.is_empty(), "a wall is missing: {}", String::from_utf8_lossy(&out.stderr));
    }
    out.stdout
}

fn key(seed: u8) -> Ed25519KeyPair {
    Ed25519KeyPair::from_seed_unchecked(&[seed; 32]).unwrap()
}

/// What Kild's server says about `code`: made from `component` for `target`.
fn signed(key: &Ed25519KeyPair, component: &str, target: &str, path: &Path, code: &[u8]) -> Value {
    let text = format!("kild-wasm-compiled-v1\n{component}\n{target}\n{}\n{}", digest(code), code.len());
    json!({"path": path, "target": target, "key": hex(key.public_key().as_ref()), "signature": hex(key.sign(text.as_bytes()).as_ref())})
}

#[test]
fn compiled_code_is_used_when_the_server_signed_it() {
    run(async {
        let s = Server::start(json!({})).await;
        let [target, fuel] = s.runner.targets.clone();
        assert!(!target.is_empty() && fuel.starts_with("fuel."), "{target} {fuel}");
        // Signed as the starter's, though it is the probe's: what answers shows
        // which of the two was loaded. Only the key can make this happen.
        for (target, id, limit) in [(&target, "plain", 0), (&fuel, "fuel", 1u64 << 40)] {
            let code = compiled(target, "probe");
            let starter = function(id, "starter");
            let c = signed(&key(1), &text(&starter["digest"]), target, &written(&format!("shared-{id}"), &code), &code);
            let loaded = s.load(with(starter, json!({"compiled": c, "fuel": limit}))).await.unwrap();
            assert_eq!(loaded.unused, "");
            s.caller(id).await.post("/echo", "from the shared code").await.works("from the shared code");
        }
    });
}

#[test]
fn compiled_code_that_is_not_right_is_never_run() {
    run(async {
        let s = Server::start(json!({})).await;
        let target = &s.runner.targets[0];
        let probe = function("res", "probe");
        let component = text(&probe["digest"]);
        // The starter's code: were it loaded, /echo would not answer.
        let code = compiled(target, "starter");
        let path = written("shared-wrong", &code);
        let right = signed(&key(1), &component, target, &path, &code);
        let mut changed = code.clone();
        *changed.last_mut().unwrap() ^= 1;
        let changed = written("shared-changed", &changed);
        let short = written("shared-short", &code[..code.len() - 1]);
        let text_file = written("shared-text", b"not code");
        let no_match = "does not match";
        for (name, compiled, says) in [
            ("one bit changed", with(right.clone(), json!({"path": changed})), no_match),
            ("cut off", with(right.clone(), json!({"path": short})), no_match),
            (
                "another key's signature",
                with(right.clone(), json!({"key": hex(key(2).public_key().as_ref())})),
                no_match,
            ),
            ("another component's", signed(&key(1), &digest(b"other"), target, &path, &code), no_match),
            ("another target's", signed(&key(1), &component, "fuel.00", &path, &code), "another processor"),
            (
                "another target's, said to be this one's",
                with(signed(&key(1), &component, "fuel.00", &path, &code), json!({"target": target})),
                no_match,
            ),
            ("no signature", with(right.clone(), json!({"signature": ""})), no_match),
            ("nonsense for one", with(right.clone(), json!({"signature": "xyz"})), "not one"),
            (
                "signed, but no code",
                signed(&key(1), &component, target, &text_file, b"not code"),
                "not a compiled component",
            ),
            ("gone", with(right, json!({"path": dir().join("nowhere")})), ""),
        ] {
            s.runner.remove("res");
            let loaded = s.load(with(probe.clone(), json!({"compiled": compiled}))).await.unwrap();
            assert!(
                loaded.unused.contains(says) && loaded.unused.is_empty() == says.is_empty(),
                "{name}: {:?}",
                loaded.unused
            );
            s.caller("res").await.post("/echo", name).await.works(name);
        }
    });
}

#[test]
fn only_this_machines_targets_are_compiled_for() {
    let target = run(async { Server::start(json!({})).await.runner.targets[0].clone() });
    let component = std::fs::read(guest("starter")).unwrap();
    let other = format!("{}{}", &target[..target.len() - 2], if target.ends_with("00") { "11" } else { "00" });
    let native = compiled(&target, "starter");
    assert!(unhex(target.rsplit('.').next().unwrap()).is_some());
    let cases: [(&str, &str, &[u8], Value, &str); 6] = [
        ("another machine", &other, &component, json!({}), "another target"),
        ("unknown settings", "gc.00", &component, json!({}), "does not know"),
        ("native code", &target, &native, json!({}), "compiled already"),
        ("no component", &target, b"\0asm\x01\0\0\0", json!({}), "not a component"),
        ("too big", &target, &component, json!({"maxBytes": 100}), "over 100 bytes"),
        ("another version's order", &target, &component, json!({"newField": 1}), "newField"),
    ];
    for (name, target, bytes, changes, says) in cases {
        let out = precompile(target, bytes, changes);
        let error = String::from_utf8_lossy(&out.stderr);
        assert!(out.status.code() == Some(1) && out.stdout.is_empty() && error.contains(says), "{name}: {error}");
    }
}
