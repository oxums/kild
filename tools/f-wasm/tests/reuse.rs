//! Warm instances: what a later call may find, and above all what it may not.
#![allow(non_snake_case)]

mod common;

use common::*;
use serde_json::json;
use std::time::Duration;

const MIB: u64 = 1 << 20;

async fn pause(ms: u64) {
    tokio::time::sleep(Duration::from_millis(ms)).await;
}

#[test]
fn TestReuseDropsTrapped() {
    run(async {
        let s = Server::start(json!({})).await;
        let f = s.with("warm", "events", json!({"reuse": true})).await;
        let two = async || {
            f.get("/count").await.works("1");
            f.get("/count").await.works("2");
        };
        two().await;
        f.get("/panic").await.fails(502, "failed", "crashed");
        two().await;
        let r = Reply::read(f.open(request("GET", "/loop"), "", &invocation(), 100).await, std::time::Instant::now());
        r.await.fails(504, "timeout", "limits.timeoutMs");
        two().await;
        // The client goes away in the middle.
        let gone = tokio::time::timeout(Duration::from_millis(100), f.get("/sleep?300")).await;
        assert!(gone.is_err());
        pause(600).await;
        assert_eq!(s.runner.idle.count(), 0, "it went on without its client and was kept");
        two().await;
        // It returned without an answer, or with an error of its own.
        f.get("/nothing").await.fails(502, "failed", "without answering");
        two().await;
        let r = f.trigger("schedule", &json!({"cron": "fail", "scheduledTime": 1})).await;
        r.fails(502, "failed", "not today");
        two().await;
        // Typed calls and HTTP share it.
        assert_eq!(f.trigger("schedule", &json!({"cron": "x", "scheduledTime": 1})).await.status, 204);
        f.get("/count").await.works("4");

        // Whoever did not ask starts fresh every time.
        let cold = s.with("cold", "events", json!({})).await;
        cold.get("/count").await.works("1");
        cold.get("/count").await.works("1");
    });
}

#[test]
fn TestReusePerVersion() {
    run(async {
        let s = Server::start(json!({})).await;
        let new = |id: &str, project: &str, version: &str| {
            with(function(id, "events"), json!({"reuse": true, "project": project, "version": version}))
        };
        s.deploy(new("fn", "p", "v1")).await.unwrap();
        let f = s.caller("fn").await;
        f.get("/count").await.works("1");
        f.get("/count").await.works("2");
        // The same file under another name, and in another project.
        for (id, project) in [("fn-preview", "p"), ("other", "q")] {
            s.deploy(new(id, project, "v1")).await.unwrap();
            s.caller(id).await.get("/count").await.works("1");
        }
        let slow = {
            let f = f.clone();
            tokio::spawn(async move { f.get("/sleep?500").await })
        };
        pause(100).await;
        s.deploy(new("fn", "p", "v2")).await.unwrap();
        f.get("/count").await.works("1");
        assert_eq!(s.runner.idle.count(), 3, "v2's and the two others'");
        slow.await.unwrap().works("3");
        assert_eq!(s.runner.idle.count(), 3, "v1's was not kept when its last call ended");
        f.get("/count").await.works("2");
        // The same version again, for example with another variable.
        s.deploy(with(new("fn", "p", "v2"), json!({"env": {"A": "b"}}))).await.unwrap();
        f.get("/count").await.works("1");
        s.runner.remove("fn");
        assert_eq!(s.runner.idle.count(), 2);
    });
}

#[test]
fn TestReuseMemoryCap() {
    run(async {
        let s = Server::start(json!({})).await;
        let f = s.with("leaks", "events", json!({"reuse": true, "memoryBytes": 64 * MIB})).await;
        let mut answers = String::new();
        for _ in 0..12 {
            let r = f.get("/leak?10").await;
            assert_eq!((r.status, r.result.error.as_str()), (200, ""), "it never runs out");
            assert!(r.result.peak < 64 * MIB);
            answers += &r.body;
        }
        // 75% of 64 MiB: the fifth call goes over it, and the next starts anew.
        assert_eq!(answers, "123451234512");
        // Memory of a warm instance is counted once, for as long as it lives.
        let used = || s.runner.memory.used.load(std::sync::atomic::Ordering::Relaxed);
        assert!(used() > 20 * MIB && used() < 30 * MIB, "{}", used());
        s.runner.remove("leaks");
        assert_eq!(used(), 0);

        let s = Server::start(json!({"reuseMaxRequests": 3, "reuseIdleMs": 300})).await;
        let f = s.with("counts", "events", json!({"reuse": true})).await;
        for n in ["1", "2", "3", "1"] {
            f.get("/count").await.works(n);
        }
        pause(150).await;
        f.get("/count").await.works("2"); // used again, so it stays longer
        pause(200).await;
        assert_eq!(s.runner.idle.count(), 1);
        pause(300).await;
        assert_eq!((s.runner.idle.count(), s.runner.memory.used.load(std::sync::atomic::Ordering::Relaxed)), (0, 0));
        f.get("/count").await.works("1");
    });
}

#[test]
fn a_batch_is_not_held_against_the_instance_that_had_it() {
    run(async {
        let s = Server::start(json!({})).await;
        let f = s.with("batches", "events", json!({"reuse": true, "memoryBytes": 64 * MIB})).await;
        let message = json!({"id": "a", "body": "x".repeat(4 << 20), "attempts": 1, "timestamp": 1});
        f.trigger("queue", &json!({"queue": "q", "messages": [message]})).await.works(r#"{"retry":[]}"#);
        assert_eq!(s.runner.idle.count(), 1);
        // What the guest itself has now; the runner held three times the batch.
        let used = s.runner.memory.used.load(std::sync::atomic::Ordering::Relaxed);
        assert!(used < 11 * MIB, "{used}");
        f.get("/count").await.works("2");
    });
}

#[test]
fn an_answer_that_is_left_open_ends_and_costs_the_instance() {
    run(async {
        let s = Server::start(json!({})).await;
        let f = s.with("open", "events", json!({"reuse": true})).await;
        let mut told = 0;
        for path in ["/open", "/open", "/forget", "/count"] {
            let r = f.get(path).await;
            // Without the end of its body it may count as broken; it must not hang.
            assert_eq!((r.status, r.body.as_str()), (200, "1"), "{path}");
            assert!(r.took < Duration::from_secs(2), "{path} took {:?}", r.took);
            told += s.lines(&r.invocation).await.iter().filter(|l| l.contains("cannot reuse")).count();
        }
        assert_eq!(told, 1, "it is said once");
        f.get("/count").await.works("2");
    });
}

#[test]
fn what_a_call_prints_and_uses_is_its_own() {
    run(async {
        let s = Server::start(json!({})).await;
        let f = s.with("prints", "events", json!({"reuse": true})).await;
        for n in [1, 3, 5] {
            let r = f.get("/half").await;
            assert_eq!(s.lines(&r.invocation).await, [format!("info: half of {n}")]);
            assert_eq!(r.result.lines, 1);
            let r = f.post("/count", format!("body of {n}")).await;
            assert_eq!(s.lines(&r.invocation).await, [format!("info: body of {n}")]);
            r.works(&format!("{}", n + 1));
        }
    });
}

#[test]
fn idle_instances_make_room() {
    run(async {
        let s = Server::start(json!({"poolSlots": 3, "projectShare": 67, "maxMemoryTotal": 150 * MIB})).await;
        let in_ = |project: &str| json!({"project": project, "reuse": true, "memoryBytes": 100 * MIB});
        let a = s.with("a", "events", in_("p")).await;
        let b = s.with("b", "events", in_("p")).await;
        let c = s.with("c", "events", in_("q")).await;
        let two = async |f: &Caller, path: &str| {
            let (x, y) = tokio::join!(f.get(path), f.get(path));
            assert_eq!((x.status, y.status), (200, 200), "{x:?} {y:?}");
        };
        // Both of the project's places, and then another function needs one.
        two(&a, "/sleep?100").await;
        assert_eq!(s.runner.idle.count(), 2);
        b.get("/count").await.works("1");
        assert_eq!(s.runner.idle.count(), 2, "one of a's made room");
        // Another project takes two of the three places.
        two(&c, "/sleep?100").await;
        assert_eq!(s.runner.idle.count(), 3);
        // Memory works the same way: 60 of 150 MiB wait, and somebody needs 90.
        assert_eq!(c.get("/leak?30").await.status, 200);
        assert_eq!(a.get("/leak?30").await.status, 200);
        assert_eq!(b.get("/leak?90").await.status, 200);
    });
}

#[test]
fn many_calls_at_once_never_share_one() {
    run(async {
        let s = Server::start(json!({"poolSlots": 16})).await;
        let f = s.with("many", "events", json!({"reuse": true, "concurrency": 12})).await;
        let mut sum = 0u64;
        for _ in 0..10 {
            let calls: Vec<_> = (0..12)
                .map(|n| {
                    let f = f.clone();
                    tokio::spawn(async move { f.post("/count", format!("call {n}")).await })
                })
                .collect();
            for (n, r) in calls.into_iter().enumerate() {
                let r = r.await.unwrap();
                assert_eq!((r.status, r.result.error.as_str()), (200, ""));
                assert_eq!(s.lines(&r.invocation).await, [format!("info: call {n}")]);
                sum += r.body.parse::<u64>().unwrap();
            }
        }
        assert!(sum > 120, "none was warm");
        assert!(s.runner.idle.count() <= 12);
    });
}
