//! What a function may ask, and what the other side sees of it.

mod common;

use common::*;
use serde_json::{Value, json};
use std::io::{Read, Write};
use std::net::TcpListener;
use std::time::Duration;

/// A web server for the function to ask. It answers with the request it got;
/// "/to?<url>" redirects there and "/slow" takes its time.
fn target() -> u16 {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let port = listener.local_addr().unwrap().port();
    std::thread::spawn(move || {
        for stream in listener.incoming() {
            std::thread::spawn(move || {
                let mut stream = stream.unwrap();
                let (mut seen, mut part) = (Vec::new(), [0u8; 4096]);
                let whole = |seen: &[u8]| {
                    let text = String::from_utf8_lossy(seen).to_ascii_lowercase();
                    let Some((head, body)) = text.split_once("\r\n\r\n") else { return false };
                    if head.contains("transfer-encoding: chunked") { body.ends_with("0\r\n\r\n") } else { true }
                };
                while !whole(&seen) {
                    let n = stream.read(&mut part).unwrap_or(0);
                    if n == 0 {
                        return;
                    }
                    seen.extend_from_slice(&part[..n]);
                }
                let text = String::from_utf8_lossy(&seen).into_owned();
                let path = text.split(' ').nth(1).unwrap();
                if path == "/slow" {
                    std::thread::sleep(Duration::from_millis(600));
                }
                let (status, location) = match path.strip_prefix("/to?") {
                    Some(to) => ("302 Found", format!("location: {to}\r\n")),
                    None => ("200 OK", String::new()),
                };
                let _ = write!(
                    stream,
                    "HTTP/1.1 {status}\r\n{location}content-length: {}\r\nconnection: close\r\n\r\n{text}",
                    text.len()
                );
            });
        }
    });
    port
}

struct Asker<'a>(&'a Server, Caller);

impl Asker<'_> {
    /// What the function got for a URL, and what the call printed.
    async fn ask(&self, url: &str) -> (Value, Vec<String>) {
        self.send(url, "").await
    }

    async fn send(&self, url: &str, body: &str) -> (Value, Vec<String>) {
        let r = self.1.post(&format!("/fetch?{url}"), body.to_string()).await;
        assert_eq!(r.status, 200, "{r:?}");
        (serde_json::from_str(&r.body).unwrap(), self.0.lines(&r.invocation).await)
    }

    async fn refused(&self, url: &str, code: &str, says: &str) {
        let (got, lines) = self.ask(url).await;
        assert_eq!(got, json!({"error": code}), "{url}");
        assert!(
            lines.len() == 1 && lines[0].starts_with("warn: Kild refused") && lines[0].contains(says),
            "{url}: {lines:?}"
        );
    }
}

async fn asker<'a>(s: &'a Server, id: &str, egress: Value) -> Asker<'a> {
    Asker(s, s.with(id, "probe", json!({"egress": egress})).await)
}

#[test]
fn nothing_inside_is_reachable_however_it_is_written() {
    let port = target();
    run(async {
        let s = Server::start(json!({})).await;
        let f = asker(&s, "inside", json!({})).await;
        for host in [
            "127.0.0.1",
            "localhost",
            "LOCALHOST.",
            "127.1",
            "2130706433",
            "0x7f.1",
            "0177.0.0.1",
            "0",
            "0.0.0.0",
            "[::1]",
            "[::]",
            "[::ffff:127.0.0.1]",
            "[::127.0.0.1]",
            "[64:ff9b::7f00:1]",
            "[2002:7f00:1::]",
            "169.254.169.254",
            "[fd00:ec2::254]",
            "10.1.2.3",
        ] {
            let (got, lines) = f.ask(&format!("http://{host}:{port}/")).await;
            println!("{host}: {got} {lines:?}");
            assert!(got.get("status").is_none(), "{host} was reached: {got}");
            // Some systems do not know the old spellings of an address at all.
            let unknown = (got["error"] == "DnsError" || got["error"] == "DnsTimeout")
                && !host.contains("::")
                && host.parse::<std::net::IpAddr>().is_err();
            assert!(
                unknown || (got["error"] == "DestinationIpProhibited" && lines[0].contains("allowCidrs")),
                "{host}: {got} {lines:?}"
            );
        }
        // A port the admin opened on the server does not open its loopback.
        f.refused("http://127.0.0.1:443/", "DestinationIpProhibited", "allowCidrs").await;
        for bad in ["http://user@127.0.0.1/", "http://127.0.0.1:99999/"] {
            assert!(f.ask(bad).await.0.get("status").is_none(), "{bad}");
        }
    });
}

#[test]
fn an_admins_exception_opens_a_server_and_only_that() {
    let port = target();
    run(async {
        let s = Server::start(json!({"node": node(&["127.0.0.1/32"])})).await;
        let f = asker(&s, "allowed", json!({})).await;
        let (got, lines) = f.ask(&format!("http://127.0.0.1:{port}/a/b?c=1")).await;
        assert_eq!((&got["status"], lines.len()), (&json!(200), 0), "{got}");
        let seen = text(&got["body"]).to_lowercase();
        assert!(
            seen.starts_with("get /a/b?c=1 http/1.1\r\n") && seen.contains(&format!("host: 127.0.0.1:{port}\r\n")),
            "{seen}"
        );
        assert!(!seen.contains("transfer-encoding") && !seen.contains("content-length"), "a GET has no body: {seen}");

        let r = f.1.post(&format!("/fetch?http://127.0.0.1:{port}/up"), "hello").await;
        assert!(r.body.contains("hello"), "{}", r.body);
        assert_eq!((r.result.requests, r.result.tx), (1, 5));
        assert!(r.result.rx > 5, "{:?}", r.result);

        // Redirects are the function's business, and checked like any request.
        let (got, _) = f.ask(&format!("http://127.0.0.1:{port}/to?http://169.254.169.254/")).await;
        assert_eq!((&got["status"], &got["location"]), (&json!(302), &json!("http://169.254.169.254/")));
        f.refused(&text(&got["location"]), "DestinationIpProhibited", "169.254.0.0/16").await;
        f.refused(&format!("http://127.0.0.2:{port}/"), "DestinationIpProhibited", "127.0.0.0/8").await;

        // The server's rules are replaced while functions run.
        *s.runner.client.node.write().unwrap() = std::sync::Arc::new(serde_json::from_value(node(&[])).unwrap());
        f.refused(&format!("http://127.0.0.1:{port}/"), "DestinationIpProhibited", "allowCidrs").await;
    });
}

#[test]
fn an_allow_list_names_the_policy_when_it_refuses() {
    let port = target();
    run(async {
        let s = Server::start(json!({"node": node(&["127.0.0.0/8", "::1/128"])})).await;
        let f = asker(&s, "list", json!({"allowlist": true, "domains": ["localhost", "*.example.com"]})).await;
        assert_eq!(f.ask(&format!("http://localhost:{port}/")).await.0["status"], 200);
        for host in ["example.com", "api.stripe.com", "localhost.evil.test"] {
            f.refused(
                &format!("http://{host}:{port}/"),
                "HttpRequestDenied",
                "the project's egress policy is an allow-list",
            )
            .await;
        }
        f.refused(&format!("http://127.0.0.1:{port}/"), "DestinationIpProhibited", "the project's egress policy").await;

        let f = asker(&s, "ranges", json!({"allowlist": true, "cidrs": ["127.0.0.1/32"]})).await;
        assert_eq!(f.ask(&format!("http://127.0.0.1:{port}/")).await.0["status"], 200);
        f.refused("http://127.0.0.2/", "DestinationIpProhibited", "the project's egress policy").await;
        // The function's own list narrows the project's and never widens it.
        let own =
            json!({"allowlist": true, "cidrs": ["127.0.0.1/32"], "net": [format!("127.0.0.1:{port}"), "127.0.0.2"]});
        let f = asker(&s, "own", own).await;
        assert_eq!(f.ask(&format!("http://127.0.0.1:{port}/")).await.0["status"], 200);
        f.refused("http://127.0.0.1:1/", "DestinationIpProhibited", "Permissions, net").await;
        f.refused("http://127.0.0.2/", "DestinationIpProhibited", "the project's egress policy").await;
        let f = asker(&s, "none", json!({"net": []})).await;
        f.refused("http://localhost/", "HttpRequestDenied", "Permissions, net").await;
    });
}

/// An egress gateway that is not there must not become the open internet.
#[test]
fn a_missing_gateway_fails_closed() {
    let port = target();
    run(async {
        let s = Server::start(json!({"node": node(&["127.0.0.1/32"])})).await;
        let f = asker(&s, "gateway", json!({"device": "kild-none0"})).await;
        let (got, lines) = f.ask(&format!("http://127.0.0.1:{port}/")).await;
        assert!(got.get("status").is_none(), "{got}");
        assert!(
            lines.len() == 1 && lines[0].contains("kild-none0") && lines[0].contains("egress gateway"),
            "{lines:?}"
        );
    });
}

#[test]
fn requests_at_once_are_bounded_and_end_with_the_call() {
    let port = target();
    run(async {
        let s = Server::start(json!({"node": node(&["127.0.0.1/32"]), "outboundConcurrency": 1})).await;
        let f = s.with("bounded", "probe", json!({})).await;
        let slow = format!("/fetch?http://127.0.0.1:{port}/slow");
        let (a, b) = tokio::join!(f.get(&slow), f.get(&slow));
        let (first, last) = (a.took.min(b.took), a.took.max(b.took));
        assert!(
            first < Duration::from_millis(1100) && last >= Duration::from_millis(1200),
            "one after the other: {first:?} {last:?}"
        );
        // A call that ends in the middle of its request gives the turn back.
        let r =
            Reply::read(f.open(request("GET", &slow), "", &invocation(), 200).await, std::time::Instant::now()).await;
        r.fails(504, "timeout", "limits.timeoutMs");
        assert!(f.get(&format!("/fetch?http://127.0.0.1:{port}/")).await.took < Duration::from_millis(400));
    });
}

#[test]
fn headers_that_grow_when_they_are_sent_are_refused() {
    let port = target();
    run(async {
        let s = Server::start(json!({"node": node(&["127.0.0.1/32"])})).await;
        let r = s.with("grow", "probe", json!({})).await.get(&format!("/repeat?http://127.0.0.1:{port}/")).await;
        assert!(r.status == 200 && r.body.contains("HttpRequestHeaderSectionSize"), "{r:?}");
    });
}

#[test]
fn requests_under_way_take_memory_from_all() {
    let port = target();
    run(async {
        let s = Server::start(json!({"node": node(&["127.0.0.1/32"]), "maxMemoryTotal": 48 << 20})).await;
        let f = s.with("many", "probe", json!({"memoryBytes": 16 << 20})).await;
        f.get(&format!("/open?127.0.0.1:{port}/slow")).await.fails(502, "failed", "maxMemoryTotal");
        assert_eq!(s.runner.memory.used.load(std::sync::atomic::Ordering::Relaxed), 0);
        assert_eq!(f.get(&format!("/fetch?http://127.0.0.1:{port}/")).await.status, 200);
    });
}

#[test]
fn a_guest_has_no_files_and_no_sockets() {
    let port = target();
    run(async {
        let s = Server::start(json!({"node": node(&["127.0.0.1/32"])})).await;
        let f = s.with("bare", "probe", json!({})).await;
        f.get("/file").await.works("0 directories");
        f.get(&format!("/tcp?{port}")).await.works("access-denied");
    });
}
