//! Fuel: a second engine that counts what a call computes.
#![allow(non_snake_case)]

mod common;

use common::*;
use serde_json::json;
use std::time::Duration;

#[test]
fn TestFuelExhausted() {
    run(async {
        let s = Server::start(json!({"poolSlots": 8})).await;
        let f = s.with("fuel", "events", json!({"fuel": 20_000_000, "reuse": true})).await;
        let r = f.get("/spin?1000").await;
        r.works("1");
        assert!(r.result.fuel > 1000 && r.result.fuel < 20_000_000, "{:?}", r.result);
        // Each call has all of it, also in a warm instance.
        for n in 2..5 {
            f.get("/spin?1000000").await.works(&n.to_string());
        }
        let r = f.get("/loop").await;
        println!("{}", r.result.error);
        r.fails(502, "failed", "used up its fuel: one call may compute 20000000 units");
        assert!(r.result.error.contains("limits.fuel") && !r.result.error.contains("limits.timeoutMs"));
        assert_eq!(r.result.fuel, 20_000_000);
        assert!(r.took < Duration::from_secs(5), "{:?}", r.took);
        f.get("/count").await.works("1");

        // Time still counts, and says so; and nobody else pays for the counting.
        let f = s.with("time", "events", json!({"fuel": u64::MAX, "timeoutMs": 300})).await;
        let r = f.get("/loop").await;
        r.fails(504, "timeout", "limits.timeoutMs");
        assert!(r.result.fuel > 0);
        let f = s.with("free", "events", json!({"timeoutMs": 300})).await;
        f.get("/loop").await.fails(504, "timeout", "limits.timeoutMs");
        assert_eq!(f.get("/count").await.result.fuel, 0);
        // Turned off again on a running function, with the same file.
        f.get("/count").await.works("1");
        s.deploy(with(function("fuel", "events"), json!({"timeoutMs": 300}))).await.unwrap();
        s.caller("fuel").await.get("/loop").await.fails(504, "timeout", "limits.timeoutMs");
    });
}
