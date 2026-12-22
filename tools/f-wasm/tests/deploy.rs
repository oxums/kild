//! What may be deployed, and what a deploy changes.

mod common;

use common::*;
use serde_json::json;
use std::path::PathBuf;
use std::time::{Duration, Instant};

fn written(name: &str, bytes: &[u8]) -> PathBuf {
    let path = dir().join(format!("{}-{name}", std::process::id()));
    std::fs::write(&path, bytes).unwrap();
    path
}

const HANDLER: &str = "wasi:http/incoming-handler@0.2.0";

#[test]
fn what_cannot_run_is_refused_and_the_version_before_serves_on() {
    run(async {
        let s = Server::start(json!({"poolSlots": 2})).await;
        let f = s.with("kept", "starter", json!({})).await;
        let importing = format!(
            r#"(component (import "acme:db/query@1.0.0" (instance (export "run" (func))))
                (core module $m (func (export "f"))) (core instance $c (instantiate $m))
                (func $f (canon lift (core func $c "f"))) (instance $i (export "handle" (func $f)))
                (export "{HANDLER}" (instance $i)))"#
        );
        // Nine tables: more than two slots' worth, whatever it does with them.
        let tables = format!(
            r#"(component
                (import "wasi:http/types@0.2.0" (instance $types
                    (export "incoming-request" (type (sub resource))) (export "response-outparam" (type (sub resource)))))
                (alias export $types "incoming-request" (type $req)) (alias export $types "response-outparam" (type $out))
                (core module $h (func (export "handle") (param i32 i32) unreachable)) (core instance $h (instantiate $h))
                (func $handle (param "request" (own $req)) (param "response-out" (own $out)) (canon lift (core func $h "handle")))
                (core module $m (table 1 funcref)) {}
                (instance $i (export "handle" (func $handle))) (export "{HANDLER}" (instance $i)))"#,
            "(core instance (instantiate $m))".repeat(9)
        );
        let cases: [(&str, Vec<u8>, &str); 9] = [
            ("core", b"\0asm\x01\0\0\0".to_vec(), "core WebAssembly module, not a component"),
            ("elf", b"\x7fELF\x02\x01\x01\0\0\0\0\0".to_vec(), "native code"),
            ("mz", b"MZ\x90\0\x03\0\0\0\x04\0\0\0".to_vec(), "native code"),
            ("text", b"export default { fetch() {} }".to_vec(), "not WebAssembly"),
            ("empty", Vec::new(), "not WebAssembly"),
            ("cut", std::fs::read(guest("starter")).unwrap()[..9000].to_vec(), "does not compile"),
            (
                "no-handler",
                wat::parse_str("(component)").unwrap(),
                "it exports nothing, and a function must export wasi:http/incoming-handler",
            ),
            (
                "unknown-import",
                wat::parse_str(importing).unwrap(),
                "imports acme:db/query@1.0.0, which this runner does not provide",
            ),
            (
                "tables",
                wat::parse_str(tables).unwrap(),
                "9 tables, which takes 3 of the 2 slots its project may use on this runner: raise poolSlots",
            ),
        ];
        for (name, bytes, says) in cases {
            let error = s.deploy(file("kept", &written(name, &bytes))).await.unwrap_err();
            println!("{name}: {error}");
            assert!(error.contains(says), "{name}: {error}");
            assert!(!error.contains('\n'), "{name}: more than one line");
        }
        let wrong = with(function("kept", "probe"), json!({"digest": digest(b"something else")}));
        assert!(s.deploy(wrong).await.unwrap_err().contains("artifact on disk changed"));
        let missing = with(function("kept", "probe"), json!({"path": dir().join("nothing.wasm")}));
        assert!(s.deploy(missing).await.unwrap_err().contains("Deploy the function again"));
        let small = with(function("kept", "probe"), json!({"memoryBytes": 65536}));
        let error = s.deploy(small).await.unwrap_err();
        assert!(error.contains("limits.memoryMb"), "{error}");
        assert!(f.get("/x").await.body.contains(r#""version":"one""#), "the version before serves");
    });
}

#[test]
fn the_same_file_with_other_settings_applies_at_once() {
    run(async {
        let s = Server::start(json!({})).await;
        let f = s.with("again", "probe", json!({"concurrency": 1})).await;
        let old = {
            let f = f.clone();
            tokio::spawn(async move { f.get("/sleep?400").await })
        };
        tokio::time::sleep(Duration::from_millis(100)).await;
        let started = Instant::now();
        let new = json!({"env": {"VERSION": "two"}, "concurrency": 2, "egress": {"net": []}});
        s.deploy(with(function("again", "probe"), new)).await.unwrap();
        assert!(started.elapsed() < Duration::from_millis(200), "it compiled again: {:?}", started.elapsed());
        f.get("/env?VERSION").await.works("two");
        assert_eq!(f.get("/fetch?http://localhost/").await.body, r#"{"error":"HttpRequestDenied"}"#);
        old.await.unwrap().works("slept");
    });
}

#[test]
fn the_newest_change_wins_whatever_compiles_first() {
    run(async {
        let s = Server::start(json!({})).await;
        let f = s.caller("race").await;
        let version = |v: &str| {
            let spec = with(function("race", "probe"), json!({"env": {"VERSION": v}}));
            s.runner.deploy(serde_json::from_value(spec).unwrap())
        };
        // The order that counts is that of the commands, not of the answers.
        let (older, newer) = (version("old"), version("new"));
        let late = async {
            tokio::time::sleep(Duration::from_millis(300)).await;
            older.await
        };
        let (late, newer) = tokio::join!(late, newer);
        newer.unwrap();
        assert!(late.unwrap_err().contains("deployed again or removed"));
        f.get("/env?VERSION").await.works("new");

        let gone = version("gone");
        s.runner.remove("race");
        assert!(gone.await.is_err());
        f.get("/").await.fails(404, "not_found", "race");
        version("back").await.unwrap();
        f.get("/env?VERSION").await.works("back");
    });
}

#[test]
fn wasi_03_is_refused_when_off_and_streams_when_on() {
    run(async {
        let off = Server::start(json!({})).await;
        let error = off.deploy(function("new", "wasi03")).await.unwrap_err();
        assert!(error.contains("WASI 0.3") && error.contains("turn on wasi03"), "{error}");

        let on = Server::alone(json!({"wasi03": true})).await;
        let f = on.with("new", "wasi03", json!({})).await;
        let started = Instant::now();
        let mut res = f.open(request("GET", "/hi"), "", "inv_wasi03", 0).await;
        let first = http_body_util::BodyExt::frame(res.body_mut()).await.unwrap().unwrap().into_data().unwrap();
        assert_eq!(first, "hello ");
        assert!(started.elapsed() < Duration::from_millis(300), "{:?}", started.elapsed());
        let r = Reply::read(res, started).await;
        assert_eq!((r.body.as_str(), r.result.error.as_str()), ("from wasi 0.3", ""));
        assert!(r.took > Duration::from_millis(290));
        assert_eq!(on.lines("inv_wasi03").await, ["info: wasi 0.3: /hi"]);
        let r = f.get("/panic").await;
        assert!(r.body == "hello " && r.result.error.contains("crashed"), "{r:?}");
        // The same runner still runs 0.2.
        on.with("old", "probe", json!({})).await.post("/echo", "0.2").await.works("0.2");
        on.caller("old").await.get("/loop").await.fails(504, "timeout", "limits.timeoutMs");
    });
}
