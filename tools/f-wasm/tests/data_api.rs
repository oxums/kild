//! A function's way to Kild's data API: what it opens, what stays closed, and
//! who gets which token.

mod common;

use common::*;
use f_wasm::config::Token;
use f_wasm::unix_ms;
use serde_json::{Value, json};
use std::time::Duration;

/// What the command {"op":"api"} does.
fn give(s: &Server, port: u16, functions: Value) {
    let functions = serde_json::from_value(functions).unwrap();
    s.runner.client.data_api.set(([127, 0, 0, 1], port).into(), key(), functions).unwrap();
}

fn key() -> Token {
    Token("open-sesame".into())
}

fn access(token: &str, origin: &str) -> Value {
    json!({"token": token, "ends": unix_ms() + 900_000, "origin": origin})
}

async fn pause(ms: u64) {
    tokio::time::sleep(Duration::from_millis(ms)).await;
}

#[test]
fn it_passes_every_policy_and_nothing_else_does() {
    let port = target();
    run(async {
        let s = Server::start(json!({})).await;
        for (id, egress) in [
            ("list", json!({"allowlist": true})),
            ("own", json!({"net": ["api.example.com"]})),
            ("gateway", json!({"allowlist": true, "device": "kild-none0"})),
        ] {
            give(&s, port, json!({id: access("kdt_mine", "https://kild.example.com")}));
            let f = asker(&s, id, egress).await;
            for at in [
                "http://kild.internal",
                "https://kild.internal",
                "http://KILD.internal.:5432",
                "https://kild.example.com",
                "https://Kild.example.com.:443",
            ] {
                let (got, lines) = f.ask(&format!("{at}/v1/data/kv/cache/keys/a?x=1")).await;
                assert_eq!((&got["status"], lines.len()), (&json!(200), 0), "{id} {at}: {got} {lines:?}");
                let seen = text(&got["body"]);
                assert!(seen.starts_with("GET /v1/data/kv/cache/keys/a?x=1 HTTP/1.1\r\n"), "{seen}");
                let host = at.split_once("://").unwrap().1;
                assert!(seen.contains(&format!("host: {host}\r\n")), "{seen}");
                assert!(
                    seen.contains("x-kild-door: open-sesame\r\n")
                        && seen.contains(&format!("x-kild-function: {id}\r\n")),
                    "{seen}"
                );
                // The function's rights are its own to send.
                assert!(!seen.to_lowercase().contains("authorization") && !seen.contains("kdt_"), "{seen}");
            }
            // How a path is written is the listener's business: it goes there as it is.
            for at in ["http://kild.internal", "https://kild.example.com"] {
                for path in ["../projects", "%2e%2e/projects", "%2E%2E%2Fprojects", "/kv", "./kv"] {
                    let got = f.ask(&format!("{at}/v1/data/{path}")).await.0;
                    assert!(text(&got["body"]).starts_with(&format!("GET /v1/data/{path} HTTP/1.1\r\n")), "{got}");
                }
            }
            assert!(text(&f.send("http://kild.internal/v1/data/kv", "a body").await.0["body"]).contains("a body"));

            for url in [
                "https://kild.example.com/v1/projects",
                "https://kild.example.com/",
                "https://kild.example.com/v1/data",
                "https://kild.example.com/V1/data/kv",
                "https://kild.example.com/v1/%64ata/kv",
                "https://kild.example.com//v1/data/kv",
                "https://kild.example.com/v1/../v1/data/kv",
                "https://kild.example.com/?/v1/data/kv",
                "http://kild.example.com/v1/data/kv",
                "https://kild.example.com:8443/v1/data/kv",
                "https://a.kild.example.com/v1/data/kv",
                "http://a.kild.internal/v1/data/kv",
                "http://notkild.internal/v1/data/kv",
                "http://kild.internal.example.com/v1/data/kv",
                &format!("http://localhost:{port}/v1/data/kv"),
            ] {
                f.refused(url, "HttpRequestDenied", "").await;
            }
            for at in [&format!("127.0.0.1:{port}"), &format!("[::1]:{port}"), "169.254.169.254", "10.0.0.5"] {
                f.refused(&format!("http://{at}/v1/data/kv"), "DestinationIpProhibited", "allowCidrs").await;
            }
            assert!(f.ask("http://a@kild.internal/v1/data/kv").await.0.get("status").is_none());
        }
    });
}

/// The address in the function's variables is this server's own, where all of
/// Kild answers.
#[test]
fn at_the_servers_own_address_only_the_data_api_opens() {
    let port = target();
    run(async {
        let s = Server::start(json!({})).await;
        give(&s, port, json!({"open": access("kdt_mine", &format!("http://localhost:{port}"))}));
        let f = asker(&s, "open", json!({})).await;
        assert_eq!(f.ask(&format!("http://localhost:{port}/v1/data/kv")).await.0["status"], 200);
        for url in [
            format!("http://localhost:{port}/v1/projects"),
            format!("http://localhost:{port}/"),
            format!("https://localhost:{port}/v1/data/kv"),
            format!("http://localhost:{}/v1/data/kv", port - 1),
            format!("http://127.0.0.1:{port}/v1/data/kv"),
        ] {
            f.refused(&url, "DestinationIpProhibited", "allowCidrs").await;
        }
        // An answer that sends it elsewhere opens nothing there.
        let (got, _) = f.ask(&format!("http://kild.internal/to?http://127.0.0.1:{port}/v1/data/kv")).await;
        assert_eq!(got["status"], 302);
        f.refused(&text(&got["location"]), "DestinationIpProhibited", "allowCidrs").await;
    });
}

#[test]
fn without_a_token_it_is_refused_and_says_what_to_do() {
    let port = target();
    run(async {
        let s = Server::start(json!({})).await;
        let f = asker(&s, "none", json!({})).await;
        let closed = async || {
            for url in ["http://kild.internal/v1/data/kv", "https://KILD.internal.:1/"] {
                f.refused(url, "HttpRequestDenied", "Deploy the function again").await;
            }
        };
        closed().await;
        // The address is known now, and somebody else may use it.
        give(&s, port, json!({"other": access("kdt_other", "")}));
        closed().await;
        give(&s, port, json!({"none": access("kdt_mine", "")}));
        assert_eq!(f.ask("http://kild.internal/").await.0["status"], 200);
        give(&s, port, json!({"none": {"token": "", "ends": 0, "origin": ""}}));
        closed().await;
        give(&s, port, json!({"none": access("kdt_mine", "")}));
        s.runner.remove("none");
        assert!(s.runner.client.data_api.of("none").is_none() && s.runner.client.data_api.of("other").is_some());
        let elsewhere = s.runner.client.data_api.set(([10, 0, 0, 1], 80).into(), key(), Default::default());
        assert!(elsewhere.unwrap_err().contains("loopback"));
    });
}

#[test]
fn token_is_renewed_during_a_call() {
    run(async {
        let s = Server::start(json!({})).await;
        // The token may come before the function.
        give(&s, 1, json!({"fn": access("kdt_one", "")}));
        let f = s.with("fn", "probe", json!({})).await;
        for (path, says) in [
            ("/env?KILD_TOKEN", "kdt_one"),
            ("/env?KILD_API", "http://kild.internal"),
            ("/config?kild.token", "kdt_one"),
            ("/config?kild.api", "http://kild.internal"),
            ("/config?VERSION", "one"),
            ("/config?KILD_TOKEN", "(none)"),
        ] {
            f.get(path).await.works(says);
        }
        let during = async |next: Value| {
            let (id, f) = (invocation(), f.clone());
            let call = {
                let id = id.clone();
                tokio::spawn(async move {
                    let res = f.open(request("GET", "/token?700"), "", &id, 0).await;
                    Reply::read(res, std::time::Instant::now()).await.body
                })
            };
            while s.lines(&id).await.is_empty() {
                pause(5).await; // until it has read the first
            }
            give(&s, 1, json!({"fn": next}));
            call.await.unwrap()
        };
        let got = during(access("kdt_two", "")).await;
        assert!(got.starts_with("kdt_one kdt_two ") && got.contains("kild.token=kdt_two;"), "{got}");
        assert!(got.contains("VERSION=one;") && !got.contains("=kdt_one"), "{got}");
        f.get("/env?KILD_TOKEN").await.works("kdt_two");
        let got = during(json!({"token": "", "ends": 0, "origin": ""})).await;
        assert!(got.starts_with("kdt_two (none) ") && !got.contains("kild.") && got.contains("VERSION=one;"), "{got}");
        for path in ["/env?KILD_TOKEN", "/env?KILD_API", "/config?kild.token", "/config?kild.api"] {
            f.get(path).await.works("(none)");
        }
    });
}

#[test]
fn a_function_sees_its_own_token_only() {
    let port = target();
    run(async {
        let s = Server::start(json!({})).await;
        let egress = json!({"egress": {"allowlist": true}});
        let (a, b) = (s.with("a", "probe", egress.clone()).await, s.with("b", "probe", egress).await);
        let c = s.with("c", "probe", json!({"env": {"KILD_TOKEN": "of its own"}})).await;
        let [of_a, of_b] = ["a", "b"].map(|id| access(&format!("kdt_{id}"), &format!("http://{id}.example.com")));
        give(&s, port, json!({"a": of_a, "b": of_b, "c": access("kdt_c", "")}));
        for (f, mine) in [(&a, "kdt_a"), (&b, "kdt_b")] {
            f.get("/env?KILD_TOKEN").await.works(mine);
            f.get("/config?kild.token").await.works(mine);
        }
        // A variable somebody set stays; the token is next to it.
        c.get("/env?KILD_TOKEN").await.works("of its own");
        c.get("/config?kild.token").await.works("kdt_c");
        assert!(a.get("/fetch?http://a.example.com/v1/data/kv").await.body.contains("\"status\":200"));
        // It says that it is another one, and arrives as itself: a token that leaked is of no use to it.
        let seen = a.get("/data?/v1/data/kv").await.body.to_lowercase();
        assert!(
            seen.contains("x-kild-function: a\\u000d") && seen.contains("x-kild-door: open-sesame\\u000d"),
            "{seen}"
        );
        assert!(seen.contains("bearer kdt_a") && !seen.contains("forged"), "{seen}");
        // The key goes to the data API and nowhere else.
        assert!(!a.get(&format!("/fetch?http://localhost:{port}/x")).await.body.contains("open-sesame"));
        let r = a.get("/fetch?http://b.example.com/v1/data/kv").await;
        assert_eq!(r.body, r#"{"error":"HttpRequestDenied"}"#);
    });
}

#[test]
fn a_warm_instance_goes_before_its_token_ends() {
    run(async {
        let s = Server::start(json!({})).await;
        let f = s.with("warm", "events", json!({"reuse": true, "timeoutMs": 2000})).await;
        let lasts = |ms: u64| json!({"warm": {"token": "kdt_x", "ends": unix_ms() + 2000 + ms, "origin": ""}});
        let two = async || {
            f.get("/count").await.works("1");
            f.get("/count").await.works("2");
        };
        two().await;
        // It started without one, and its environment cannot change.
        give(&s, 1, lasts(3000));
        two().await;
        pause(3100).await;
        for told in [1, 0] {
            let r = f.get("/count").await;
            r.works("1");
            let lines = s.lines(&r.invocation).await;
            assert_eq!(lines.iter().filter(|l| l.contains("functions.token.ttl")).count(), told, "{lines:?}");
        }
        give(&s, 1, lasts(900_000));
        two().await;
        give(&s, 1, lasts(900_000));
        f.get("/count").await.works("3"); // a newer one, and the old one still lasts
        give(&s, 1, json!({"warm": {"token": "", "ends": 0, "origin": ""}}));
        two().await;
    });
}
