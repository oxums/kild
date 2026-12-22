//! Alone in its file, so nothing else runs: it measures how long calls wait
//! next to endless loops, and the loops of other tests would count too.

mod common;

use common::*;
use serde_json::json;
use std::time::{Duration, Instant};

const MIB: usize = 1 << 20;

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
        let r = quick.post("/hello", vec![b'x'; 2 * MIB]).await;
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
