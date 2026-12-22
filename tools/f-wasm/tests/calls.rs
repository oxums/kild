//! What a call sees, what comes back, and what no call can do to another.

mod common;

use bytes::Bytes;
use common::*;
use f_wasm::unix_ms;
use http_body_util::{BodyExt, Full};
use serde_json::{Value, json};
use std::time::{Duration, Instant};
use tokio::sync::OnceCell;

static SHARED: OnceCell<Server> = OnceCell::const_new();
/// The runner the tests share when they do not change its settings.
async fn shared() -> &'static Server {
    SHARED.get_or_init(|| Server::start(json!({}))).await
}

const MIB: u64 = 1 << 20;

fn bytes(n: u64) -> Bytes {
    vec![b'x'; n as usize].into()
}

#[test]
fn a_call_goes_in_and_comes_back() {
    run(async {
        let f = shared().await.with("echo", "probe", json!({})).await;
        let r = f.post("/echo", "hi there").await;
        r.works("hi there");
        assert_eq!(r.header("content-type"), "text/plain");
        assert_eq!(r.result.status, 200);
        assert!(r.result.peak >= 64 << 10, "{:?}", r.result);
        assert!(r.trailers.contains_key("x-kild-fn-result") && !r.headers.contains_key("x-kild-fn-result"));
        let big = "0123456789abcdef".repeat(200_000);
        assert!(f.post("/echo", big.clone()).await.body == big, "3 MB both ways");
        assert!(f.get("/sleep?120").await.result.duration_ms >= 120);
        assert_eq!(f.get("/nothing").await.status, 404);
    });
}

#[test]
fn answers_without_a_body_carry_the_result_as_a_header() {
    run(async {
        let f = shared().await.with("nobody", "probe", json!({})).await;
        for (method, path, status) in [
            ("HEAD", "/print?2", 200),
            ("GET", "/status?204", 204),
            ("GET", "/status?304", 304),
            ("HEAD", "/status?500", 500),
        ] {
            let r = f.send(request(method, path), "").await;
            assert_eq!((r.status, r.body.as_str()), (status, ""), "{method} {path}");
            assert!(r.headers.contains_key("x-kild-fn-result") && r.trailers.is_empty(), "{method} {path}: {r:?}");
            assert_eq!((r.result.status, r.result.error.as_str()), (u64::from(status), ""));
        }
        assert_eq!(f.send(request("HEAD", "/print?2"), "").await.result.lines, 4);
        // What nobody reads still ends at the timeout.
        let r = Reply::read(f.open(request("HEAD", "/endless"), "", &invocation(), 300).await, Instant::now()).await;
        assert_eq!((r.status, r.header("x-kild-fn-error")), (504, "timeout"));
    });
}

#[test]
fn a_function_sees_its_client_and_nothing_of_kild() {
    run(async {
        let f = shared().await.with("headers", "probe", json!({})).await;
        let req = request("GET", "/headers?a=1").header("x-forwarded-proto", "https").header("x-own", "1");
        let r = f.send(req.header("cookie", "a=1").header("cookie", "b=2").header("x-kild-fn-other", "x"), "").await;
        let seen: Vec<&str> = r.body.lines().collect();
        assert_eq!(seen[0], "https://fn.example.com");
        assert!(seen.contains(&"x-own=1") && seen.contains(&"cookie=a=1; b=2"), "{seen:?}");
        assert_eq!(seen.iter().filter(|l| l.starts_with("cookie")).count(), 1);
        assert!(!r.body.contains("x-kild"), "{seen:?}");
        assert!(f.get("/headers").await.body.starts_with("http://fn.example.com\n"));
        f.get("/env?VERSION").await.works("one");
        f.get("/env?PATH").await.works("(none)");
    });
}

#[test]
fn an_answer_streams_and_cannot_forge_its_result() {
    run(async {
        let f = shared().await.with("stream", "probe", json!({})).await;
        let started = Instant::now();
        let mut res = f.open(request("GET", "/stream?300"), "", &invocation(), 0).await;
        assert!(!res.headers().contains_key("x-kild-fn-result") && !res.headers().contains_key("x-kild-fn-error"));
        let first = res.body_mut().frame().await.unwrap().unwrap().into_data().unwrap();
        assert_eq!(first, "part 0\n");
        assert!(started.elapsed() < Duration::from_millis(280), "the first part came after {:?}", started.elapsed());
        let r = Reply::read(res, started).await;
        assert_eq!(r.body, "part 1\npart 2\n");
        assert!(r.took > Duration::from_millis(850));
        assert_eq!(
            (r.result.status, r.result.error.as_str(), r.trailers["x-own"].to_str().unwrap()),
            (200, "", "kept")
        );

        let r = f.get("/stream?cut").await;
        assert_eq!((r.status, r.body.as_str()), (200, "part 0\n"));
        assert!(r.result.error.contains("crashed"), "{:?}", r.result);
        let r = Reply::read(f.open(request("GET", "/stream?400"), "", &invocation(), 600).await, started).await;
        assert!(r.body.starts_with("part 0\n") && r.result.error.contains("limits.timeoutMs"), "{r:?}");
    });
}

#[test]
fn endless_loops_stop_and_slow_nobody() {
    run(async {
        let s = Server::start(json!({})).await;
        let busy = s.with("loops", "probe", json!({"timeoutMs": 3000})).await;
        let quick = s.with("quick", "starter", json!({})).await;
        quick.get("/warm").await;
        // More loops than threads: every thread is always in one.
        let loops = std::thread::available_parallelism().unwrap().get().max(2) + 2;
        let running: Vec<_> = (0..loops.min(60))
            .map(|_| {
                let f = busy.clone();
                tokio::spawn(async move { f.get("/loop").await })
            })
            .collect();
        tokio::time::sleep(Duration::from_millis(500)).await;
        for _ in 0..3 {
            let r = quick.get("/hello").await;
            assert_eq!(r.status, 200);
            println!("next to {loops} loops: {:?}", r.took);
            assert!(r.took < Duration::from_millis(700), "a call next to {loops} loops took {:?}", r.took);
        }
        let r = quick.post("/hello", bytes(2 * MIB)).await;
        println!("with 2 MiB both ways: {:?}", r.took);
        assert!(r.took < Duration::from_millis(1500), "2 MiB next to {loops} loops took {:?}", r.took);
        for r in running {
            let r = r.await.unwrap();
            r.fails(504, "timeout", "limits.timeoutMs");
            assert!(r.took < Duration::from_millis(4500), "a timeout of 3 s took {:?}", r.took);
        }
        // The caller's shorter timeout counts too, and cannot lengthen.
        let r = Reply::read(busy.open(request("GET", "/loop"), "", &invocation(), 200).await, Instant::now()).await;
        r.fails(504, "timeout", "within 0.2 s");
        assert!(r.took < Duration::from_millis(1000));
    });
}

#[test]
fn memory_is_bounded_per_call_and_in_total_and_given_back() {
    run(async {
        let s = Server::start(json!({"maxMemoryTotal": 48 * MIB})).await;
        let small = s.with("small", "probe", json!({"memoryBytes": 16 * MIB})).await;
        let large = s.with("large", "probe", json!({})).await;
        let other = s.with("other", "starter", json!({})).await;
        let r = small.get("/alloc?20").await;
        r.fails(502, "failed", "limits.memoryMb");
        assert!(r.result.peak > 8 * MIB && r.result.peak <= 16 * MIB, "{:?}", r.result);
        large.get("/alloc?20").await.works(&(20 * MIB).to_string());
        large.get("/alloc?50").await.fails(502, "failed", "maxMemoryTotal");
        assert_eq!(other.get("/").await.status, 200);
        assert_eq!(s.runner.memory.used.load(std::sync::atomic::Ordering::Relaxed), 0);
        // What the runner itself holds for a guest counts as well, and is bounded.
        for path in ["/handles", "/handles?emptied", "/methods?100000"] {
            large.get(path).await.fails(502, "failed", "maxMemoryTotal");
        }
        large.get("/methods?200000").await.fails(502, "failed", "in one call to the runner");
        assert_eq!(s.runner.memory.used.load(std::sync::atomic::Ordering::Relaxed), 0);
        shared().await.with("handles", "probe", json!({})).await.get("/handles").await.fails(
            502,
            "failed",
            "too many handles",
        );
    });
}

#[test]
fn an_answer_too_large_to_send_ends_only_its_own_call() {
    run(async {
        let f = shared().await.with("repeat", "probe", json!({})).await;
        f.get("/repeat?head").await.fails(502, "failed", "headers of the function's response take");
        let r = f.get("/repeat?tail").await;
        assert!(r.status == 200 && r.result.error.contains("trailers of the function's response take"), "{r:?}");
        // Go counts every name in a Trailer header.
        let r = f.get("/repeat?list").await;
        assert!(r.status == 200 && !r.headers.contains_key("trailer"), "{r:?}");
    });
}

#[test]
fn one_project_leaves_room_for_the_others() {
    run(async {
        let s = Server::start(
            json!({"poolSlots": 4, "maxMemoryTotal": 80 * MIB, "memoryBytes": 32 * MIB, "projectShare": 50}),
        )
        .await;
        let limits = |project: &str| json!({"project": project, "memoryBytes": 32 * MIB});
        let (a, b) = (s.with("a", "probe", limits("one")).await, s.with("b", "probe", limits("one")).await);
        let other = s.with("other", "probe", limits("two")).await;
        let running: Vec<_> = [&a, &b]
            .into_iter()
            .map(|f| {
                let f = f.clone();
                tokio::spawn(async move { f.get("/sleep?700").await })
            })
            .collect();
        tokio::time::sleep(Duration::from_millis(200)).await;
        a.get("/env?VERSION").await.fails(503, "busy", "projectShare");
        other.get("/env?VERSION").await.works("one");
        for r in running {
            r.await.unwrap().works("slept");
        }
        a.get("/env?VERSION").await.works("one");
        a.get("/alloc?20").await.works(&(20 * MIB).to_string());
    });
}

#[test]
fn every_way_to_die_has_its_message_and_the_next_call_works() {
    run(async {
        let s = shared().await;
        let f = s.with("dies", "probe", json!({})).await;
        for (path, status, says) in [
            ("/panic", 502, "crashed (a panic or an abort)"),
            ("/exit?1", 502, "exit code 1"),
            ("/exit?0", 502, "without answering"),
            ("/recurse", 502, "endless recursion"),
            ("/silent", 502, "without answering"),
            ("/refuse", 502, "answered with an error"),
            ("/status?101", 502, "status 101"),
        ] {
            let r = f.get(path).await;
            r.fails(status, "failed", says);
            println!("{path}: {}", r.result.error);
            f.post("/echo", "still here").await.works("still here");
        }
        let r = f.get("/panic").await;
        assert_eq!(s.lines(&r.invocation).await, ["error: on purpose"]);
    });
}

#[test]
fn only_kild_may_call_and_only_once() {
    run(async {
        let s = Server::start(json!({"maxAgeMs": 2000})).await;
        let f = s.with("signed", "probe", json!({})).await;
        let req = || request("GET", "/print?1").body(Full::default()).unwrap();
        let refused = async |req, why: &str| {
            let r = Reply::read(f.raw(req).await, Instant::now()).await;
            r.fails(401, "unauthorized", why);
        };
        let now = unix_ms();
        refused(req(), "x-kild-fn-id is missing").await;
        let wrong = KEY.replace("00", "ff");
        refused(signed(req(), &wrong, "signed", "wrong-key", now, 0), "does not match").await;
        refused(signed(req(), KEY, "signed", "stale", now - 2500, 0), "limit is 2000 ms").await;
        refused(signed(req(), KEY, "signed", "early", now + 4000, 0), "limit is 2000 ms").await;
        let mut moved = signed(req(), KEY, "signed", "moved", now, 0);
        *moved.uri_mut() = "http://fn.example.com/print?2".parse().unwrap();
        refused(moved, "does not match").await;
        let once = || signed(req(), KEY, "signed", "once", now, 0);
        assert_eq!(f.raw(once()).await.status(), 200);
        refused(once(), "already ran").await;
        for id in ["wrong-key", "stale", "early", "moved"] {
            assert!(s.lines(id).await.is_empty(), "{id} ran");
        }
        assert_eq!(s.lines("once").await.len(), 3);
        s.caller("nobody").await.get("/").await.fails(404, "not_found", "nobody");
        s.runner.remove("signed");
        f.get("/").await.fails(404, "not_found", "deploy it again");
    });
}

#[test]
fn a_full_function_and_a_full_pool_say_so() {
    run(async {
        let s = Server::start(json!({"poolSlots": 3})).await;
        let one = s.with("one", "probe", json!({"concurrency": 1})).await;
        let many = s.with("many", "probe", json!({})).await;
        let sleep = |f: &Caller| {
            let f = f.clone();
            tokio::spawn(async move { f.get("/sleep?600").await })
        };
        let first = sleep(&one);
        tokio::time::sleep(Duration::from_millis(150)).await;
        // What was refused as busy may come again under its id; what ran may not.
        let (now, again) = (unix_ms(), || request("GET", "/print?1").body(Full::default()).unwrap());
        let again =
            async || Reply::read(one.raw(signed(again(), KEY, "one", "again", now, 0)).await, Instant::now()).await;
        again().await.fails(429, "busy", "limits.concurrency");
        let rest = [sleep(&many), sleep(&many)];
        tokio::time::sleep(Duration::from_millis(150)).await;
        many.get("/").await.fails(503, "busy", "poolSlots");
        first.await.unwrap().works("slept");
        for r in rest {
            r.await.unwrap().works("slept");
        }
        assert_eq!(again().await.status, 200);
        again().await.fails(401, "unauthorized", "already ran");
        one.post("/echo", "free").await.works("free");
        many.post("/echo", "free").await.works("free");
    });
}

#[test]
fn a_client_that_goes_away_frees_its_slot() {
    run(async {
        let s = shared().await;
        let f = s.with("left", "probe", json!({"concurrency": 1, "timeoutMs": 60_000})).await;
        for path in ["/sleep?60000", "/loop", "/stream?60000", "/endless"] {
            let gone = tokio::time::timeout(Duration::from_millis(250), f.get(path)).await;
            assert!(gone.is_err(), "{path} ended by itself");
            tokio::time::sleep(Duration::from_millis(250)).await;
            f.post("/echo", "free").await.works("free");
        }
        // Many at once must not end the connection for the others.
        let f = s.with("left-many", "probe", json!({})).await;
        for _ in 0..3 {
            let calls: Vec<_> = (0..60)
                .map(|_| {
                    let f = f.clone();
                    tokio::spawn(async move { f.get("/sleep?60000").await })
                })
                .collect();
            tokio::time::sleep(Duration::from_millis(5)).await;
            calls.iter().for_each(|c| c.abort());
        }
        tokio::time::sleep(Duration::from_millis(300)).await;
        f.post("/echo", "same connection").await.works("same connection");
    });
}

#[test]
fn an_unread_upload_blocks_no_other() {
    run(async {
        let s = shared().await;
        let deaf = s.with("deaf", "probe", json!({})).await;
        s.deploy(function("hears", "probe")).await.unwrap();
        let hears = Caller { id: "hears".into(), conn: deaf.conn.clone() };
        let slow = {
            let deaf = deaf.clone();
            tokio::spawn(async move { deaf.post("/sleep?4000", bytes(32 * MIB)).await })
        };
        tokio::time::sleep(Duration::from_millis(200)).await;
        let r = hears.post("/echo", bytes(2 * MIB)).await;
        assert_eq!(r.body.len() as u64, 2 * MIB);
        assert!(!slow.is_finished(), "the echo waited for the deaf one: {:?}", r.took);
        slow.await.unwrap().works("slept");
    });
}

#[test]
fn trigger_headers_need_the_token() {
    run(async {
        let s = shared().await;
        let f = s.with("trigger", "starter", json!({})).await;
        let send = |kind: &str, token: &str, body: &str| {
            let req = request("POST", "/hello?x=1").header("x-kild-trigger", kind).header("ce-subject", "nightly");
            let (req, f, body) = (req.header("x-kild-trigger-token", token), f.clone(), body.to_string());
            async move { f.send(req, body).await }
        };
        let r = send("schedule", TOKEN, "{}").await;
        assert_eq!((r.status, r.body.as_str()), (204, ""));
        assert_eq!(s.lines(&r.invocation).await, ["info: schedule: nightly"]);
        let batch = r#"{"queue":"q","messages":[{"id":"a","body":{"retry":true}},{"id":"b","body":{}},{"id":"c","body":{"n":1, "retry": true}}]}"#;
        assert_eq!(send("queue", TOKEN, batch).await.body, r#"{"retry":["a","c"]}"#);
        assert_eq!(send("queue", TOKEN, r#"{"messages":[{"id":"b","body":{}}]}"#).await.body, r#"{"retry":[]}"#);
        for (kind, token) in [("schedule", "forged"), ("queue", "")] {
            let r = send(kind, token, "a \"b\"\n\t").await;
            let got: Value = serde_json::from_str(&r.body).unwrap();
            assert_eq!(got["message"], "Hello from WebAssembly on Kild");
            assert_eq!((&got["version"], &got["method"]), (&json!("one"), &json!("POST")));
            assert_eq!((&got["path"], &got["body"]), (&json!("/hello"), &json!("a \"b\"\n\t")));
            assert_eq!(s.lines(&r.invocation).await, ["info: POST /hello"]);
        }
        // Without a token of its own a function believes nobody.
        let f = s.with("no-token", "probe", json!({"triggerToken": ""})).await;
        let r = f
            .send(request("GET", "/headers").header("x-kild-trigger", "queue").header("x-kild-trigger-token", ""), "")
            .await;
        assert!(!r.body.contains("x-kild-trigger"), "{}", r.body);
    });
}

#[test]
fn what_a_function_prints_becomes_log_lines() {
    run(async {
        let s = Server::start(json!({"logLinesPerCall": 20, "logLineBytes": 12})).await;
        let f = s.with("prints", "probe", json!({})).await;
        let trace = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01";
        let r = f.send(request("GET", "/print?2").header("traceparent", trace), "").await;
        r.works("printed");
        assert_eq!(
            s.lines(&r.invocation).await,
            ["info: line 0", "info: line 1", "error: to stderr", "info: no newline"]
        );
        assert_eq!(r.result.lines, 4);
        for l in s.events(&r.invocation).await {
            assert_eq!(
                (&l["trace"], &l["span"]),
                (&json!("0af7651916cd43dd8448eb211c80319c"), &json!("b7ad6b7169203331"))
            );
            assert_eq!((&l["event"], &l["function"]), (&json!("log"), &json!("prints")));
        }
        let r = f.get("/print?500").await;
        let lines = s.lines(&r.invocation).await;
        assert_eq!((lines.len(), r.result.lines), (21, 21));
        assert!(lines[20].starts_with("warn: ") && lines[20].contains("logLinesPerCall"));
        assert!(s.events(&r.invocation).await[0].get("trace").is_none());
        let r = f.get("/env?VERSION").await;
        assert!(s.lines(&r.invocation).await.is_empty());

        let quick = s.with("quiet", "starter", json!({})).await;
        quick.get("/warm").await;
        let noisy: Vec<_> = (0..4)
            .map(|_| {
                let f = f.clone();
                tokio::spawn(async move {
                    Reply::read(
                        f.open(request("GET", "/print?999999999"), "", &invocation(), 1500).await,
                        Instant::now(),
                    )
                    .await
                })
            })
            .collect();
        tokio::time::sleep(Duration::from_millis(300)).await;
        let r = quick.get("/hello").await;
        assert!(r.took < Duration::from_millis(500), "next to four that print: {:?}", r.took);
        assert_eq!(s.lines(&r.invocation).await, ["info: GET /hello"]);
        for r in noisy {
            r.await.unwrap().fails(504, "timeout", "limits.timeoutMs");
        }
    });
}
