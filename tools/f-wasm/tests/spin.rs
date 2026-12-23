//! Spin's own interfaces: variables, key-value stores and Postgres, against a
//! small data API that keeps keys and answers statements like core/kvs and
//! core/dataapi/sql do.

mod common;

use base64::Engine as _;
use base64::engine::general_purpose::STANDARD;
use common::*;
use f_wasm::config::Token;
use f_wasm::unix_ms;
use http_body_util::{BodyExt, Full};
use hyper::body::{Bytes, Incoming};
use hyper::{Request, Response};
use serde_json::{Value, json};
use std::collections::BTreeMap;
use std::sync::{Arc, Mutex};
use wasmtime_wasi_http::io::TokioIo;

#[derive(Default)]
struct Fake {
    keys: Mutex<BTreeMap<String, String>>,
    /// Requests, as "METHOD path body".
    seen: Mutex<Vec<String>>,
}

impl Fake {
    async fn start() -> (Arc<Fake>, u16) {
        let fake = Arc::new(Fake::default());
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let port = listener.local_addr().unwrap().port();
        let serving = fake.clone();
        tokio::spawn(async move {
            while let Ok((stream, _)) = listener.accept().await {
                let fake = serving.clone();
                let answer = hyper::service::service_fn(move |req| {
                    let fake = fake.clone();
                    async move { Ok::<_, std::convert::Infallible>(fake.answer(req).await) }
                });
                tokio::spawn(hyper::server::conn::http1::Builder::new().serve_connection(TokioIo::new(stream), answer));
            }
        });
        (fake, port)
    }

    async fn answer(&self, req: Request<Incoming>) -> Response<Full<Bytes>> {
        let (parts, body) = req.into_parts();
        let body = String::from_utf8(body.collect().await.unwrap().to_bytes().to_vec()).unwrap();
        let path = parts.uri.path_and_query().unwrap().as_str().to_string();
        self.seen.lock().unwrap().push(format!("{} {path} {body}", parts.method));
        let header = |name: &str| parts.headers.get(name).map_or("", |v| v.to_str().unwrap()).to_string();
        let (status, answer) = if header("authorization") != "Bearer kdt_mine" || header("x-kild-door") != "open-sesame"
        {
            (401, json!({"title": "No token", "detail": "The request has none."}))
        } else {
            let asked: Value = serde_json::from_str(&body).unwrap_or_default();
            self.data(&path, &asked)
        };
        Response::builder().status(status).body(Full::new(answer.to_string().into())).unwrap()
    }

    fn data(&self, path: &str, asked: &Value) -> (u16, Value) {
        let mut keys = self.keys.lock().unwrap();
        match path {
            "/v1/data/kv/res_1/bulk/get" => {
                let key = asked["keys"][0].as_str().unwrap();
                let entry = match keys.get(key) {
                    Some(data) => json!({"key": key, "found": true, "data": data}),
                    None => json!({"key": key, "found": false}),
                };
                (200, json!({"entries": [entry]}))
            }
            "/v1/data/kv/res_1/bulk" => {
                let op = &asked["ops"][0];
                let key = op["key"].as_str().unwrap().to_string();
                match op["op"].as_str().unwrap() {
                    "put" => _ = keys.insert(key, op["data"].as_str().unwrap().into()),
                    _ => _ = keys.remove(&key),
                }
                (200, json!({"results": [{}]}))
            }
            "/v1/data/kv/res_1/keys" => (200, json!({"keys": [{"key": "first"}], "cursor": "a b/+"})),
            "/v1/data/kv/res_1/keys?cursor=a%20b%2F%2B" => {
                (200, json!({"keys": keys.keys().map(|k| json!({"key": k})).collect::<Vec<_>>(), "cursor": ""}))
            }
            "/v1/data/kv/res_large/bulk/get" => {
                (200, json!({"entries": [{"found": true, "data": "A".repeat(80 << 20)}]}))
            }
            "/v1/data/kv/res_big/bulk/get" => {
                (200, json!({"entries": [{"found": true, "data": "A".repeat(20 << 20)}]}))
            }
            "/v1/data/kv/res_pages/bulk/get" => (200, json!({"entries": [{"found": false}]})),
            "/v1/data/kv/res_pages/bulk" => (200, json!({"results": [{}]})),
            // A list without end.
            list if list.starts_with("/v1/data/kv/res_pages/keys") => {
                let page = list.split_once('=').map_or(0, |(_, n)| n.parse::<u32>().unwrap()) + 1;
                (200, json!({"keys": [{"key": "k".repeat(4 << 20)}], "cursor": page.to_string()}))
            }
            "/v1/data/kv/res_2/bulk/get" => {
                (403, json!({"title": "Not connected", "detail": "This function is not connected to private."}))
            }
            "/v1/data/sql/main-db" => match asked["query"].as_str().unwrap() {
                "wrong" => (400, json!({"title": "The statement failed", "detail": "syntax error at \"wrong\""})),
                "refused" => (
                    403,
                    json!({"code": "sql_not_allowed", "title": "SQL over HTTP does not run REFUSED", "detail": ""}),
                ),
                "off" => (
                    403,
                    json!({"code": "sql_off", "title": "SQL over HTTP is off", "detail": "Turn on dataapi.sql.enabled."}),
                ),
                "insert" => (200, json!({"columns": [], "rows": [], "rowCount": 3, "command": "INSERT"})),
                _ => (
                    200,
                    json!({"columns": [{"name": "n", "type": "int8"}, {"name": "t", "type": "text"}, {"name": "j", "type": "jsonb"}],
                        "rows": [["9007199254740993", "a", {"k": 1}], [null, "b", null]], "rowCount": 2, "command": "SELECT"}),
                ),
            },
            _ => (404, json!({"title": "No such path", "detail": path})),
        }
    }
}

const ORIGIN: &str = "https://kild.example.com";

async fn app(s: &Server, id: &str, port: u16) -> Caller {
    let token = json!({id: {"token": "kdt_mine", "ends": unix_ms() + 900_000, "origin": ORIGIN}});
    let functions = serde_json::from_value(token).unwrap();
    s.runner.client.data_api.set(([127, 0, 0, 1], port).into(), Token("open-sesame".into()), functions).unwrap();
    let env = json!({
        "SPIN_VARIABLE_API_KEY": "hunter2",
        "SPIN_KV_DEFAULT": format!("{ORIGIN}/v1/data/kv/res_1"),
        "SPIN_KV_MY_CACHE": format!("{ORIGIN}/v1/data/kv/res_1"),
        "SPIN_KV_PRIVATE": format!("{ORIGIN}/v1/data/kv/res_2"),
        "SPIN_KV_LARGE": format!("{ORIGIN}/v1/data/kv/res_large"),
        "SPIN_KV_BIG": format!("{ORIGIN}/v1/data/kv/res_big"),
        "SPIN_KV_PAGES": format!("{ORIGIN}/v1/data/kv/res_pages"),
        "SPIN_KV_REDIS": "redis://cache.internal:6379",
        "OTHER": "not Spin's",
    });
    // It may call nobody: its stores and databases need no rule.
    s.with(id, "spin", json!({"env": env, "egress": {"net": ["nothing.invalid"]}})).await
}

#[test]
fn variables_are_the_functions_own() {
    run(async {
        let (_, port) = Fake::start().await;
        let s = Server::start(json!({})).await;
        let f = app(&s, "spin-vars", port).await;
        f.get("/variable/api_key").await.works("hunter2");
        for (name, says) in [("missing", "Undefined"), ("API_KEY", "InvalidName"), ("a-b", "InvalidName")] {
            let got = f.get(&format!("/variable/{name}")).await;
            assert_eq!(got.status, 500);
            assert!(got.body.contains(says), "{name}: {}", got.body);
        }
        assert!(f.get("/variable/missing").await.body.contains("SPIN_VARIABLE_MISSING"));
        // The older wasi:config of the Spin SDK has the same ones and no other.
        f.get("/config").await.works(r#"[("api_key", "hunter2")]"#);
    });
}

#[test]
fn key_value_stores_are_kilds() {
    run(async {
        let (fake, port) = Fake::start().await;
        let s = Server::start(json!({})).await;
        let f = app(&s, "spin-kv", port).await;
        for label in ["default", "my-cache"] {
            f.post(&format!("/kv/{label}"), "one")
                .await
                .works(r#"None Some([111, 110, 101]) ["first", "visits/../of all?"] true true"#);
        }
        assert!(fake.keys.lock().unwrap().is_empty());
        let value = STANDARD.encode("one");
        let put = format!(
            r#"POST /v1/data/kv/res_1/bulk {{"ops":[{{"data":"{value}","key":"visits/../of all?","op":"put"}}]}}"#
        );
        assert!(fake.seen.lock().unwrap().contains(&put), "{:?}", fake.seen.lock().unwrap());

        // A label without a store says which variable is missing, and one that names anything else is no store.
        for (label, variable) in [("other", "SPIN_KV_OTHER"), ("redis", "SPIN_KV_REDIS")] {
            let got = f.get(&format!("/kv/{label}")).await;
            assert!(got.body.contains("NoSuchStore"), "{}", got.body);
            let lines = s.lines(&got.invocation).await;
            assert!(
                lines.iter().any(|l| l.starts_with("warn: ") && l.contains(variable) && l.contains("KV_URL")),
                "{lines:?}"
            );
        }
        assert!(f.get("/kv/private").await.body.contains("AccessDenied"));
        // More than the function's memory: refused before the guest is asked for room.
        let got = f.get("/kv/large").await;
        assert!(got.body.contains("memory limit"), "{:.300}", got.body);
    });
}

/// The answers wait outside the guest's memory, and are no way around what all functions may use together.
#[test]
fn what_the_data_api_answers_counts_as_memory() {
    run(async {
        let (_, port) = Fake::start().await;
        let s = Server::start(json!({"maxMemoryTotal": 50 << 20})).await;
        let f = app(&s, "spin-memory", port).await;
        for label in ["big", "pages"] {
            let got = f.get(&format!("/kv/{label}")).await;
            assert!(
                got.body.contains("every function on this server together may use 50 MiB"),
                "{label}: {:.300}",
                got.body
            );
        }
        f.post("/kv/default", "one")
            .await
            .works(r#"None Some([111, 110, 101]) ["first", "visits/../of all?"] true true"#);
        assert_eq!(s.runner.memory.used.load(std::sync::atomic::Ordering::Relaxed), 0);
    });
}

#[test]
fn postgres_goes_through_the_data_api() {
    run(async {
        let (fake, port) = Fake::start().await;
        let s = Server::start(json!({})).await;
        let f = app(&s, "spin-sql", port).await;
        let db = "postgresql://user:p%40ss@main-db.internal:5432/app?sslmode=disable";
        f.post("/sql/query", format!("{db}\nselect")).await.works(
            r#"[Column { name: "n", data-type: DbDataType::Int64 }, Column { name: "t", data-type: DbDataType::Str }, Column { name: "j", data-type: DbDataType::Other }] [[DbValue::Int64(9007199254740993), DbValue::Str("a"), DbValue::Str("{\"k\":1}")], [DbValue::DbNull, DbValue::Str("b"), DbValue::DbNull]]"#,
        );
        let sent = fake.seen.lock().unwrap().last().unwrap().clone();
        assert_eq!(
            sent,
            r#"POST /v1/data/sql/main-db {"params":[9223372036854775807,"it's",{"base64":"AP8="},null],"query":"select"}"#
        );
        f.post("/sql/execute", format!("{db}\ninsert")).await.works("3");
        for (address, statement, says) in [
            (db, "wrong", "QueryFailed(\"The statement failed: syntax error"),
            (db, "refused", "QueryFailed(\"SQL over HTTP does not run REFUSED"),
            (db, "off", "ConnectionFailed(\"SQL over HTTP is off: Turn on dataapi.sql.enabled"),
            ("postgres://db.example.com/app", "select", "of its own environment"),
            ("postgres://main-db.internal.example.com/app", "select", "of its own environment"),
            ("postgres://../kv/res_1.internal/app", "select", "of its own environment"),
            ("host=main-db.internal user=me", "select", "of its own environment"),
            ("", "select", "of its own environment"),
            ("$api_key", "select", "of its own environment"),
        ] {
            let got = f.post("/sql/query", format!("{address}\n{statement}")).await;
            assert!(got.status == 500 && got.body.contains(says), "{address} {statement}: {}", got.body);
        }
    });
}

#[test]
fn without_a_token_nothing_is_sent() {
    run(async {
        let (fake, port) = Fake::start().await;
        let s = Server::start(json!({})).await;
        app(&s, "spin-with", port).await;
        let env = json!({"SPIN_KV_DEFAULT": format!("http://127.0.0.1:{port}/v1/data/kv/res_1")});
        let f = s.with("spin-without", "spin", json!({"env": env})).await;
        let got = f.get("/kv/default").await;
        assert!(got.body.contains("no token for Kild's data API"), "{}", got.body);
        assert!(fake.seen.lock().unwrap().is_empty());
    });
}
