//! A full pool. Alone in its file: it measures how long calls wait.

mod common;

use common::*;
use f_wasm::unix_ms;
use serde_json::json;
use std::time::Duration;

#[test]
fn calls_wait_for_a_place_and_are_then_told() {
    run(async {
        let s = Server::start(json!({"poolSlots": 2, "projectShare": 50, "poolWaitMs": 1200})).await;
        let a = s.with("a", "probe", json!({"project": "p", "concurrency": 3})).await;
        let b = s.with("b", "probe", json!({"project": "q"})).await;
        a.get("/env?VERSION").await.works("one");
        b.get("/env?VERSION").await.works("one");
        let go = |f: &Caller, path: &'static str| {
            let f = f.clone();
            tokio::spawn(async move { f.get(path).await })
        };
        let pause = |ms| tokio::time::sleep(Duration::from_millis(ms));

        // One place for the project: the next call waits for it.
        let first = go(&a, "/sleep?500");
        pause(100).await;
        let second = a.get("/env?VERSION").await;
        second.works("one");
        assert!(second.took > Duration::from_millis(300), "{:?}", second.took);
        assert!(second.result.duration_ms < 300, "waiting is not running: {:?}", second.result);
        first.await.unwrap().works("slept");

        // Too long: 503, when to come back, and a line that names the settings.
        let long = go(&a, "/sleep?4000");
        pause(100).await;
        let waits = go(&a, "/env?VERSION");
        pause(100).await;
        // As many wait as run, no more; and neither keeps the other project out.
        let third = a.get("/env?VERSION").await;
        third.fails(503, "busy", "projectShare");
        assert!(third.took < Duration::from_millis(300), "{:?}", third.took);
        b.get("/env?VERSION").await.works("one");
        let waits = waits.await.unwrap();
        waits.fails(503, "busy", "poolWaitMs");
        assert!(waits.took > Duration::from_millis(1000) && waits.took < Duration::from_millis(2500));
        assert_eq!(waits.header("retry-after"), "2");
        assert_eq!(waits.result.lines, 1);
        let lines = s.lines(&waits.invocation).await;
        assert!(lines[0].starts_with("warn: ") && lines[0].contains("poolSlots") && lines[0].contains("poolWaitMs"));

        // The one that was refused did not run, so it may come again; and one
        // whose client gave up leaves the queue.
        let gone = tokio::time::timeout(Duration::from_millis(100), a.get("/env?VERSION")).await;
        assert!(gone.is_err());
        pause(200).await; // the server sees the closed connection a moment later
        let req =
            || signed(request("GET", "/env?VERSION").body("".into()).unwrap(), KEY, "a", "comes-again", unix_ms(), 0);
        let started = std::time::Instant::now();
        let r = Reply::read(a.raw(req()).await, started).await;
        r.fails(503, "busy", "poolWaitMs");
        assert!(r.took > Duration::from_millis(1000), "it found its place in the queue: {:?}", r.took);
        long.await.unwrap().works("slept");
        Reply::read(a.raw(req()).await, started).await.works("one");
    });
}

#[test]
fn the_whole_pool_can_be_full_too() {
    run(async {
        let s = Server::start(json!({"poolSlots": 1, "poolWaitMs": 200})).await;
        let f = s.with("f", "probe", json!({"concurrency": 2})).await;
        f.get("/env?VERSION").await.works("one");
        let long = {
            let f = f.clone();
            tokio::spawn(async move { f.get("/sleep?1500").await })
        };
        tokio::time::sleep(Duration::from_millis(100)).await;
        let r = f.get("/env?VERSION").await;
        r.fails(503, "busy", "poolSlots");
        assert_eq!(r.header("retry-after"), "1");
        let running = {
            let f = f.clone();
            tokio::spawn(async move { f.get("/env?VERSION").await })
        };
        tokio::time::sleep(Duration::from_millis(50)).await;
        let r = f.get("/env?VERSION").await;
        r.fails(429, "busy", "limits.concurrency");
        assert_eq!(r.header("retry-after"), "1");
        running.await.unwrap().fails(503, "busy", "poolSlots");
        long.await.unwrap().works("slept");
    });
}

#[test]
fn what_changes_while_a_call_waits_counts_for_it() {
    run(async {
        let s = Server::start(json!({"poolSlots": 1, "poolWaitMs": 3000})).await;
        let f = s.with("f", "probe", json!({})).await;
        let go = |path: &'static str| {
            let f = f.clone();
            tokio::spawn(async move { f.get(path).await })
        };
        for removed in [false, true] {
            let long = go("/sleep?600");
            tokio::time::sleep(Duration::from_millis(100)).await;
            let waits = go("/env?VERSION");
            tokio::time::sleep(Duration::from_millis(100)).await;
            if removed {
                s.runner.remove("f");
            } else {
                s.deploy(with(function("f", "probe"), json!({"env": {"VERSION": "two"}}))).await.unwrap();
            }
            long.await.unwrap().works("slept");
            let waits = waits.await.unwrap();
            if removed { waits.fails(404, "not_found", "deploy it again") } else { waits.works("two") }
        }
    });
}
