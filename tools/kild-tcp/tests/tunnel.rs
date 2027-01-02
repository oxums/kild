//! The whole way: a program, a tunnel, and a small server that plays Kild.
//! Nothing leaves 127.0.0.1.

use futures_util::{SinkExt, StreamExt};
use kild_tcp::address::Address;
use kild_tcp::net::{Net, Stream, reach};
use kild_tcp::store::{Session, Settings, Store, Token, localhost};
use kild_tcp::tunnel::{Options, State, Status, TokenSource, Tunnel};
use kild_tcp::{Kind, Secret, Service, proxy, signin};
use std::future::Future;
use std::net::SocketAddr;
use std::path::PathBuf;
use std::pin::Pin;
use std::process::Command;
use std::sync::atomic::{AtomicUsize, Ordering::SeqCst};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};
use tokio::io::{AsyncBufReadExt, AsyncReadExt, AsyncWriteExt};
use tokio::net::{TcpListener, TcpStream, UdpSocket};
use tokio::sync::{Barrier, Notify, mpsc};
use tokio_rustls::rustls;
use tokio_tungstenite::WebSocketStream;
use tokio_tungstenite::tungstenite::Bytes;
use tokio_tungstenite::tungstenite::handshake::derive_accept_key;
use tokio_tungstenite::tungstenite::protocol::frame::Frame;
use tokio_tungstenite::tungstenite::protocol::frame::coding::{Data, OpCode};
use tokio_tungstenite::tungstenite::protocol::{CloseFrame, Message, Role};

// ---- a server that plays Kild ----

struct Req {
    head: String,
    body: String,
    s: Stream,
}

type Ws = WebSocketStream<Stream>;
type Played = Pin<Box<dyn Future<Output = ()> + Send>>;

impl Req {
    async fn read(mut s: Stream) -> Option<Req> {
        let mut buf = Vec::new();
        let at = loop {
            if let Some(i) = buf.windows(4).position(|w| w == b"\r\n\r\n") {
                break i + 4;
            }
            if s.read_buf(&mut buf).await.ok()? == 0 {
                return None;
            }
        };
        let head = String::from_utf8(buf[..at].to_vec()).unwrap();
        let length = header(&head, "content-length").map_or(0, |l| l.parse().unwrap());
        while buf.len() < at + length {
            s.read_buf(&mut buf).await.ok()?;
        }
        Some(Req { head, body: String::from_utf8(buf[at..].to_vec()).unwrap(), s })
    }

    fn header(&self, name: &str) -> Option<&str> {
        header(&self.head, name)
    }

    fn is(&self, start: &str) -> bool {
        self.head.starts_with(start)
    }

    async fn answer(mut self, status: u16, body: &str) {
        let _ = self.s.write_all(format!("HTTP/1.1 {status} X\r\nContent-Length: {}\r\n\r\n{body}", body.len()).as_bytes()).await;
        let _ = self.s.shutdown().await;
    }

    async fn upgrade(mut self) -> Ws {
        let accept = derive_accept_key(self.header("sec-websocket-key").unwrap().as_bytes());
        let protocol = self.header("sec-websocket-protocol").unwrap();
        let head = format!(
            "HTTP/1.1 101 X\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: {accept}\r\nSec-WebSocket-Protocol: {protocol}\r\n\r\n"
        );
        self.s.write_all(head.as_bytes()).await.unwrap();
        WebSocketStream::from_raw_socket(self.s, Role::Server, None).await
    }
}

fn header<'a>(head: &'a str, name: &str) -> Option<&'a str> {
    head.lines().filter_map(|l| l.split_once(':')).find(|(n, _)| n.eq_ignore_ascii_case(name)).map(|(_, v)| v.trim())
}

/// Serves until the test ends.
async fn server(play: impl Fn(Req) -> Played + Send + Sync + 'static) -> SocketAddr {
    let l = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let at = l.local_addr().unwrap();
    let play = Arc::new(play);
    tokio::spawn(async move {
        while let Ok((c, _)) = l.accept().await {
            let play = play.clone();
            tokio::spawn(async move {
                if let Some(r) = Req::read(Box::new(c)).await {
                    play(r).await;
                }
            });
        }
    });
    at
}

const PUBLIC: &str = r#"{"protocol":"kild-tcp.v1","id":"pg-1","name":"postgres","port":5432,"signIn":false}"#;
const PROTECTED: &str = r#"{"protocol":"kild-tcp.v1","id":"pg-1","name":"postgres","port":5432,"signIn":true,"device":"/tcp/pg-1/.kild/access/tcp/device","token":"/tcp/pg-1/.kild/access/tcp/token"}"#;

/// A public address: `ws` plays every upgrade.
async fn public<F: Future<Output = ()> + Send + 'static>(ws: impl Fn(Req) -> F + Send + Sync + 'static) -> SocketAddr {
    server(move |r| if r.header("upgrade").is_some() { Box::pin(ws(r)) } else { Box::pin(r.answer(200, PUBLIC)) }).await
}

fn data(b: &[u8]) -> Message {
    Message::binary([&[0], b].concat())
}

fn end() -> Message {
    Message::binary(vec![1])
}

fn close(code: u16, reason: &str) -> Message {
    Message::Close(Some(CloseFrame { code: code.into(), reason: reason.to_owned().into() }))
}

/// The next message that is no ping or pong.
async fn next(ws: &mut Ws) -> Option<Message> {
    loop {
        match ws.next().await?.ok()? {
            Message::Ping(_) | Message::Pong(_) => {}
            m => return Some(m),
        }
    }
}

/// Sends back what comes, and ends when the client does.
async fn echo(mut ws: Ws) {
    while let Some(m) = next(&mut ws).await {
        let last = m == end();
        ws.send(m).await.unwrap();
        if last {
            let _ = ws.send(close(1000, "")).await;
            while next(&mut ws).await.is_some() {}
            return;
        }
    }
}

// ---- the client side ----

fn address(at: SocketAddr) -> Address {
    Address::parse(&format!("http://{at}/tcp/pg-1")).unwrap()
}

fn token(t: Option<&str>) -> TokenSource {
    let t = t.map(|t| Token { secret: Secret::new(t), machine: false, expired: false });
    Arc::new(move || Ok(t.clone()))
}

fn quick() -> Settings {
    Settings { retry_for: 1, connect_timeout: 5, request_timeout: 5, ..Settings::default() }
}

fn start(a: Address, port: u16, settings: Settings, token: TokenSource) -> Tunnel {
    Tunnel::start(&tokio::runtime::Handle::current(), Options { address: a, port, udp: false, bind: localhost(), ca: None, settings, token })
}

async fn until(t: &Tunnel, what: impl FnMut(&Status) -> bool) -> Status {
    let mut s = t.subscribe();
    tokio::time::timeout(Duration::from_secs(20), s.wait_for(what)).await.expect("the status never came").unwrap().clone()
}

/// A tunnel that listens, and where.
async fn open(at: SocketAddr) -> (Tunnel, SocketAddr) {
    let t = start(address(at), 0, quick(), token(None));
    let local = until(&t, |s| s.state == State::Listening).await.local.unwrap();
    (t, local)
}

/// Reads until the connection ends; Err: it was reset.
async fn rest(c: &mut TcpStream) -> std::io::Result<Vec<u8>> {
    let mut out = Vec::new();
    tokio::time::timeout(Duration::from_secs(20), c.read_to_end(&mut out)).await.expect("the connection hangs")?;
    Ok(out)
}

// ---- bytes ----

#[tokio::test]
async fn bytes_both_ways() {
    let (heads, mut seen) = mpsc::unbounded_channel();
    let at = public(move |r| {
        heads.send(r.head.clone()).unwrap();
        async { echo(r.upgrade().await).await }
    })
    .await;
    let t = start(address(at), 0, quick(), token(Some("secret-session")));
    let local = until(&t, |s| s.state == State::Listening).await;
    assert_eq!(local.service.as_deref(), Some("postgres"));

    let mut c = TcpStream::connect(local.local.unwrap()).await.unwrap();
    let sent: Vec<u8> = (0..1_048_576u32 + 7).map(|i| (i.wrapping_mul(2_654_435_761) >> 24) as u8).collect();
    let (mut from, mut to) = c.split();
    let mut got = Vec::new();
    let (w, r) = tokio::join!(
        async {
            to.write_all(&sent).await?;
            to.shutdown().await
        },
        from.read_to_end(&mut got)
    );
    w.unwrap();
    r.unwrap();
    assert!(got == sent, "{} of {} bytes", got.len(), sent.len());
    assert_eq!(t.traffic(), (sent.len() as u64, sent.len() as u64));

    let head = seen.recv().await.unwrap();
    assert!(head.starts_with("GET /tcp/pg-1 HTTP/1.1\r\n"), "{head}");
    assert_eq!(header(&head, "host"), Some(at.to_string().as_str()));
    assert_eq!(header(&head, "authorization"), Some("Bearer secret-session"));
    assert_eq!(header(&head, "sec-websocket-protocol"), Some("kild-tcp.v1"));
    assert!(header(&head, "user-agent").unwrap().starts_with("kild-tcp/"));
    assert_eq!((header(&head, "origin"), header(&head, "sec-websocket-extensions")), (None, None));
    until(&t, |s| s.open == 0).await;
}

#[tokio::test]
async fn half_close_by_the_program() {
    let at = public(|r| async {
        let mut ws = r.upgrade().await;
        assert_eq!(next(&mut ws).await, Some(data(b"question")));
        assert_eq!(next(&mut ws).await, Some(end()));
        ws.send(data(b"a late answer")).await.unwrap();
        ws.send(end()).await.unwrap();
        ws.send(close(1000, "")).await.unwrap();
        while next(&mut ws).await.is_some() {}
    })
    .await;
    let (_t, local) = open(at).await;
    let mut c = TcpStream::connect(local).await.unwrap();
    c.write_all(b"question").await.unwrap();
    c.shutdown().await.unwrap();
    assert_eq!(rest(&mut c).await.unwrap(), b"a late answer");
}

#[tokio::test]
async fn half_close_by_the_service() {
    let (tell, mut told) = mpsc::unbounded_channel();
    let at = public(move |r| {
        let tell = tell.clone();
        async move {
            let mut ws = r.upgrade().await;
            ws.send(data(b"bye")).await.unwrap();
            ws.send(end()).await.unwrap();
            tell.send(next(&mut ws).await).unwrap();
            tell.send(next(&mut ws).await).unwrap();
            let _ = ws.send(close(1000, "")).await;
            while next(&mut ws).await.is_some() {}
        }
    })
    .await;
    let (_t, local) = open(at).await;
    let mut c = TcpStream::connect(local).await.unwrap();
    assert_eq!(rest(&mut c).await.unwrap(), b"bye");
    c.write_all(b"still here").await.unwrap();
    c.shutdown().await.unwrap();
    assert_eq!(told.recv().await.unwrap(), Some(data(b"still here")));
    assert_eq!(told.recv().await.unwrap(), Some(end()));
}

#[tokio::test]
async fn fragments_and_pings() {
    let (tell, mut told) = mpsc::unbounded_channel();
    let at = public(move |r| {
        let tell = tell.clone();
        async move {
            let mut ws = r.upgrade().await;
            let part = |b: &'static [u8], code, last| Message::Frame(Frame::message(Bytes::from_static(b), OpCode::Data(code), last));
            ws.send(part(b"\x00one ", Data::Binary, false)).await.unwrap();
            ws.send(Message::Ping("are you there".into())).await.unwrap();
            ws.send(part(b"two ", Data::Continue, false)).await.unwrap();
            ws.send(part(b"three", Data::Continue, true)).await.unwrap();
            ws.send(data(b"")).await.unwrap(); // an empty one is allowed
            tell.send(ws.next().await.unwrap().unwrap()).unwrap();
            ws.send(end()).await.unwrap();
            while next(&mut ws).await.is_some() {}
        }
    })
    .await;
    let (_t, local) = open(at).await;
    let mut c = TcpStream::connect(local).await.unwrap();
    assert_eq!(rest(&mut c).await.unwrap(), b"one two three");
    assert_eq!(told.recv().await.unwrap(), Message::Pong("are you there".into()));
}

#[tokio::test]
async fn a_message_that_breaks_the_protocol() {
    let (tell, mut told) = mpsc::unbounded_channel();
    let n = AtomicUsize::new(0);
    let at = public(move |r| {
        let (tell, n) = (tell.clone(), n.fetch_add(1, SeqCst));
        async move {
            let mut ws = r.upgrade().await;
            let m = match n {
                0 => Message::binary(vec![2, 0]),
                1 => Message::text("hello"),
                _ => Message::binary(vec![0; (1 << 20) + 2]),
            };
            let _ = ws.send(m).await;
            let _ = tell.send(next(&mut ws).await);
        }
    })
    .await;
    let (t, local) = open(at).await;
    for n in 0..3 {
        let mut c = TcpStream::connect(local).await.unwrap();
        assert!(rest(&mut c).await.is_err(), "it ended as if all was well");
        match told.recv().await.unwrap() {
            Some(Message::Close(Some(f))) if n < 2 => assert_eq!(u16::from(f.code), 1002),
            m => assert!(n == 2 && m.is_none(), "{n}: {m:?}"),
        }
    }
    until(&t, |s| s.open == 0).await;
}

#[tokio::test]
async fn twenty_at_once() {
    let all = Arc::new(Barrier::new(20));
    let at = public(move |r| {
        let all = all.clone();
        async move {
            let ws = r.upgrade().await;
            all.wait().await; // nobody is served before all 20 are there
            echo(ws).await;
        }
    })
    .await;
    let (t, local) = open(at).await;
    let programs = (0..20u8).map(|i| async move {
        let mut c = TcpStream::connect(local).await.unwrap();
        c.write_all(&[i; 100]).await.unwrap();
        c.shutdown().await.unwrap();
        assert_eq!(rest(&mut c).await.unwrap(), [i; 100]);
    });
    let mut set = tokio::task::JoinSet::new();
    programs.for_each(|p| {
        set.spawn(p);
    });
    set.join_all().await;
    until(&t, |s| s.open == 0).await;
}

#[tokio::test]
async fn one_more_than_allowed() {
    let at = public(|r| async { echo(r.upgrade().await).await }).await;
    let t = start(address(at), 0, Settings { max_connections: 1, ..quick() }, token(None));
    let local = until(&t, |s| s.local.is_some()).await.local.unwrap();
    let mut first = TcpStream::connect(local).await.unwrap();
    first.write_all(b"x").await.unwrap();
    first.read_u8().await.unwrap();
    let mut second = TcpStream::connect(local).await.unwrap();
    assert!(rest(&mut second).await.is_err());
    let s = until(&t, |s| s.note.is_some()).await;
    assert!(s.note.unwrap().fix.contains("max_connections") && s.state == State::Listening);
    first.write_all(b"y").await.unwrap();
    assert_eq!(first.read_u8().await.unwrap(), b'y');
}

// ---- refusals and closes ----

#[tokio::test]
async fn refusals() {
    let problem = |code: &str| format!(r#"{{"title":"Title","detail":"Detail","code":"{code}"}}"#);
    for (status, body, kind, says) in [
        (401, problem("sign_in_required"), Kind::SignIn, "Sign in first"),
        (410, problem("address_disabled"), Kind::Gone, "Title"),
        (426, problem("upgrade_required"), Kind::Stop, "WebSockets do not get through"),
        (200, "<html>".into(), Kind::Stop, "WebSockets do not get through"),
        (503, problem("target_down"), Kind::Target, "Title"),
        (403, problem("access_denied"), Kind::Stop, "Title"),
    ] {
        let at = public(move |r| {
            let body = body.clone();
            async move { r.answer(status, &body).await }
        })
        .await;
        let (t, local) = open(at).await;
        let mut c = TcpStream::connect(local).await.unwrap();
        assert!(rest(&mut c).await.is_err(), "{status}: it ended as if all was well");
        let s = until(&t, |s| matches!(s.state, State::Down(_) | State::SignInNeeded(_))).await;
        match s.state {
            State::SignInNeeded(f) => assert!(status == 401 && f.what == says && f.fix.contains("kild-tcp login http://"), "{f}"),
            State::Down(f) => assert!(f.kind == kind && f.what == says, "{status}: {f}"),
            s => panic!("{s:?}"),
        }
    }
}

#[tokio::test]
async fn a_refused_machine_token_is_no_sign_in() {
    let at = public(|r| r.answer(401, r#"{"title":"The machine token was not accepted","detail":"D","code":"sign_in_required"}"#)).await;
    let machine: TokenSource = Arc::new(|| Ok(Some(Token { secret: Secret::new("kat_x"), machine: true, expired: false })));
    let t = start(address(at), 0, quick(), machine);
    let local = until(&t, |s| s.state == State::Listening).await.local.unwrap();
    assert!(rest(&mut TcpStream::connect(local).await.unwrap()).await.is_err());
    let s = until(&t, |s| matches!(s.state, State::Down(_))).await;
    assert!(matches!(s.state, State::Down(f) if f.fix.contains("KILD_TCP_TOKEN")));
}

#[tokio::test]
async fn closes() {
    for (code, reason) in [(4001, "The policy changed."), (4002, "Nothing listens."), (4003, "Revoked."), (4004, "Idle.")] {
        let n = AtomicUsize::new(0);
        let at = public(move |r| {
            let n = n.fetch_add(1, SeqCst);
            async move {
                let mut ws = r.upgrade().await;
                if n > 0 {
                    return echo(ws).await;
                }
                ws.send(close(code, reason)).await.unwrap();
                while next(&mut ws).await.is_some() {}
            }
        })
        .await;
        let (t, local) = open(at).await;
        assert!(rest(&mut TcpStream::connect(local).await.unwrap()).await.is_err(), "{code}");
        let s = until(&t, |s| s.state != State::Listening || s.note.is_some()).await;
        let f = match (code, s.state, s.note) {
            (4001, State::SignInNeeded(f), None) | (4002 | 4003, State::Down(f), None) | (4004, State::Listening, Some(f)) => f,
            other => panic!("{other:?}"),
        };
        assert_eq!(f.why, reason);
        // The next connection gets through, and the status recovers.
        let mut c = TcpStream::connect(local).await.unwrap();
        c.write_all(b"again").await.unwrap();
        c.shutdown().await.unwrap();
        assert_eq!(rest(&mut c).await.unwrap(), b"again");
        until(&t, |s| s.state == State::Listening).await;
    }
}

/// A newer Kild, which says how its service is: `state` answers the info, and
/// `ws` plays the upgrades.
async fn telling<F: Future<Output = ()> + Send + 'static>(state: Arc<Mutex<&'static str>>, ws: impl Fn(Req) -> F + Send + Sync + 'static) -> SocketAddr {
    server(move |r| {
        if r.header("upgrade").is_some() {
            return Box::pin(ws(r));
        }
        let doc = PUBLIC.replace('}', &format!(r#","state":"{}","title":"What","detail":"Why"}}"#, state.lock().unwrap()));
        Box::pin(async move { r.answer(200, &doc).await })
    })
    .await
}

fn down(s: &Status, as_: Service) -> bool {
    matches!(&s.state, State::Down(f) if f.kind == Kind::Target && f.service == Some(as_))
}

#[tokio::test]
async fn the_service_starts_crashes_and_comes_back() {
    let state = Arc::new(Mutex::new("starting"));
    let at = telling(state.clone(), |r| async {
        let mut ws = r.upgrade().await;
        ws.send(close(4002, "Nothing listens.")).await.unwrap();
        while next(&mut ws).await.is_some() {}
    })
    .await;
    // Known before anybody connects; one that tries anyway makes it no worse.
    let t = start(address(at), 0, quick(), token(None));
    let s = until(&t, |s| down(s, Service::Starting)).await;
    let local = s.local.unwrap();
    assert!(rest(&mut TcpStream::connect(local).await.unwrap()).await.is_err());
    assert!(down(&t.status(), Service::Starting), "{:?}", t.status().state);
    *state.lock().unwrap() = "running";
    until(&t, |s| s.state == State::Listening).await; // nobody connected

    // A connection finds it down first, and Kild says what it is.
    *state.lock().unwrap() = "crashed";
    assert!(rest(&mut TcpStream::connect(local).await.unwrap()).await.is_err());
    until(&t, |s| down(s, Service::Crashed)).await;
    *state.lock().unwrap() = "asleep";
    until(&t, |s| s.state == State::Listening).await; // the next connection wakes it

    // Kild knows of nothing: the failed connection counts, until Kild still says so a while later.
    *state.lock().unwrap() = "running";
    assert!(rest(&mut TcpStream::connect(local).await.unwrap()).await.is_err());
    until(&t, |s| matches!(&s.state, State::Down(f) if f.service.is_none() && f.why == "Nothing listens.")).await;
    let failed = Instant::now();
    until(&t, |s| s.state == State::Listening).await; // nobody connected
    assert!(failed.elapsed() > Duration::from_millis(500), "{:?}", failed.elapsed());
}

#[tokio::test]
async fn a_connection_that_waits_for_a_wake() {
    let state = Arc::new(Mutex::new("asleep"));
    let (waking, up) = (state.clone(), Arc::new(Notify::new()));
    let gate = up.clone();
    let at = telling(state.clone(), move |r| {
        let (waking, gate) = (waking.clone(), gate.clone());
        async move {
            let mut ws = r.upgrade().await;
            *waking.lock().unwrap() = "waking";
            gate.notified().await;
            ws.send(data(b"hello")).await.unwrap();
            echo(ws).await;
        }
    })
    .await;
    let (t, local) = open(at).await;
    let mut c = TcpStream::connect(local).await.unwrap();
    until(&t, |s| down(s, Service::Waking)).await;
    *state.lock().unwrap() = "running";
    up.notify_one();
    let mut b = [0; 5];
    c.read_exact(&mut b).await.unwrap();
    assert_eq!(&b, b"hello");
    until(&t, |s| s.state == State::Listening).await;
}

#[tokio::test]
async fn a_protected_service_tells_who_may_connect() {
    let at = server(|r| {
        let doc = match r.header("authorization") {
            Some("Bearer good") => PROTECTED.replace('}', r#","state":"not_listening","title":"T","detail":"D"}"#),
            _ => PROTECTED.to_owned(),
        };
        Box::pin(async move { r.answer(200, &doc).await })
    })
    .await;
    let t = start(address(at), 0, quick(), token(Some("good")));
    until(&t, |s| down(s, Service::Silent)).await;
    until(&start(address(at), 0, quick(), token(None)), |s| matches!(s.state, State::SignInNeeded(_))).await;
}

#[tokio::test]
async fn a_restart_passes_by_itself() {
    let (infos, back) = (Arc::new(AtomicUsize::new(0)), Arc::new(Notify::new()));
    let gate = back.clone();
    let at = server(move |r| {
        let (infos, gate) = (infos.clone(), gate.clone());
        Box::pin(async move {
            if r.header("upgrade").is_some() {
                let mut ws = r.upgrade().await;
                ws.send(close(1012, "Kild is restarting. Connect again.")).await.unwrap();
                while next(&mut ws).await.is_some() {}
                return;
            }
            if infos.fetch_add(1, SeqCst) > 0 {
                gate.notified().await;
            }
            r.answer(200, PUBLIC).await;
        })
    })
    .await;
    let (t, local) = open(at).await;
    assert!(rest(&mut TcpStream::connect(local).await.unwrap()).await.is_err());
    let s = until(&t, |s| s.state != State::Listening).await;
    assert!(matches!(s.state, State::Down(f) if f.kind == Kind::Retry && f.what == "Kild restarted"));
    back.notify_one();
    until(&t, |s| s.state == State::Listening).await;
}

#[tokio::test]
async fn a_connection_waits_out_a_short_outage() {
    let n = AtomicUsize::new(0);
    let at = public(move |r| {
        let n = n.fetch_add(1, SeqCst);
        async move { if n == 0 { r.answer(502, "").await } else { echo(r.upgrade().await).await } }
    })
    .await;
    let t = start(address(at), 0, Settings { retry_for: 20, ..quick() }, token(None));
    let local = until(&t, |s| s.local.is_some()).await.local.unwrap();
    let mut c = TcpStream::connect(local).await.unwrap();
    c.write_all(b"patience").await.unwrap();
    c.shutdown().await.unwrap();
    assert_eq!(rest(&mut c).await.unwrap(), b"patience");
}

#[tokio::test]
async fn a_dead_path_is_noticed() {
    let at = public(|r| async {
        let _ws = r.upgrade().await;
        std::future::pending::<()>().await; // like a cable pulled out: nothing is read, nothing is said
    })
    .await;
    let t = start(address(at), 0, Settings { ping_interval: 1, ..quick() }, token(None));
    let local = until(&t, |s| s.local.is_some()).await.local.unwrap();
    assert!(rest(&mut TcpStream::connect(local).await.unwrap()).await.is_err());
}

#[tokio::test]
async fn nobody_there() {
    let l = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let at = l.local_addr().unwrap();
    drop(l);
    let t = start(address(at), 0, quick(), token(None));
    let s = until(&t, |s| matches!(s.state, State::Down(_))).await;
    assert!(matches!(&s.state, State::Down(f) if f.kind == Kind::Retry), "{:?}", s.state);
    assert!(rest(&mut TcpStream::connect(s.local.unwrap()).await.unwrap()).await.is_err());
}

// ---- the port ----

#[tokio::test]
async fn stopping_frees_the_port() {
    let at = public(|r| async { echo(r.upgrade().await).await }).await;
    let (t, local) = open(at).await;
    let mut c = TcpStream::connect(local).await.unwrap();
    c.write_all(b"x").await.unwrap();
    assert_eq!(c.read_u8().await.unwrap(), b'x');
    let status = t.subscribe();
    t.stop().await;
    assert_eq!((status.borrow().state.clone(), status.borrow().open), (State::Off, 0));
    assert!(rest(&mut c).await.is_err());
    let again = start(address(at), local.port(), quick(), token(None));
    until(&again, |s| s.state == State::Listening).await;
}

/// Windows keeps an exclusive port taken while a connection of it lives on,
/// and the side that closes first is the one that waits.
#[tokio::test]
async fn a_port_opens_again_after_plain_closes() {
    let at = public(|r| async {
        let mut ws = r.upgrade().await;
        for m in [data(b"bye"), end(), close(1000, "")] {
            ws.send(m).await.unwrap();
        }
        while next(&mut ws).await.is_some() {}
    })
    .await;
    let (t, local) = open(at).await;
    let (mut gone, mut held) = (TcpStream::connect(local).await.unwrap(), TcpStream::connect(local).await.unwrap());
    assert_eq!(rest(&mut gone).await.unwrap(), b"bye");
    drop(gone);
    assert_eq!(rest(&mut held).await.unwrap(), b"bye");
    until(&t, |s| s.open == 0).await;
    t.stop().await;
    let again = start(address(at), local.port(), quick(), token(None));
    let s = until(&again, |s| !matches!(s.state, State::Opening)).await;
    assert_eq!(s.state, State::Listening);
    drop(held);
}

#[tokio::test]
async fn a_port_in_use() {
    let at = public(|r| async { echo(r.upgrade().await).await }).await;
    let (_t, local) = open(at).await;
    let second = start(address(at), local.port(), quick(), token(None));
    let s = until(&second, |s| matches!(s.state, State::Failed(_))).await;
    let State::Failed(f) = s.state else { unreachable!() };
    assert!(f.what.contains(&local.port().to_string()) && f.fix.contains("--port "), "{f}");
    assert_eq!(s.local, None);
}

// ---- UDP ----

const VOICE: &str = r#"{"protocol":"kild-udp.v1","id":"pg-1","name":"voice","port":9987,"signIn":false}"#;

/// A UDP port's address: `ws` plays every upgrade.
async fn voice<F: Future<Output = ()> + Send + 'static>(ws: impl Fn(Req) -> F + Send + Sync + 'static) -> SocketAddr {
    server(move |r| if r.header("upgrade").is_some() { Box::pin(ws(r)) } else { Box::pin(r.answer(200, VOICE)) }).await
}

/// Sends datagrams back until the client is gone, and returns its goodbye.
async fn back(ws: &mut Ws) -> Option<Message> {
    loop {
        match next(ws).await {
            Some(m @ Message::Binary(_)) => _ = ws.send(m).await,
            m => return m,
        }
    }
}

fn start_udp(at: SocketAddr, port: u16, settings: Settings) -> Tunnel {
    Tunnel::start(
        &tokio::runtime::Handle::current(),
        Options { address: address(at), port, udp: true, bind: localhost(), ca: None, settings, token: token(None) },
    )
}

async fn open_udp(at: SocketAddr, settings: Settings) -> (Tunnel, SocketAddr) {
    let t = start_udp(at, 0, settings);
    let s = until(&t, |s| s.state == State::Listening && s.service.is_some()).await;
    (t, s.local.unwrap())
}

/// A program's socket.
async fn program(local: SocketAddr) -> UdpSocket {
    let s = UdpSocket::bind("127.0.0.1:0").await.unwrap();
    let _ = socket2::SockRef::from(&s).set_recv_buffer_size(1 << 20);
    let _ = socket2::SockRef::from(&s).set_send_buffer_size(1 << 18); // macOS sends nothing longer than this
    s.connect(local).await.unwrap();
    s
}

async fn hear(p: &UdpSocket) -> Vec<u8> {
    let mut b = vec![0; 65_536];
    let n = tokio::time::timeout(Duration::from_secs(20), p.recv(&mut b)).await.expect("no answer").unwrap();
    b.truncate(n);
    b
}

async fn ask(p: &UdpSocket, m: &[u8]) -> Vec<u8> {
    p.send(m).await.unwrap();
    hear(p).await
}

#[tokio::test]
async fn each_program_gets_its_own_datagrams_whole() {
    let at = voice(|r| async { _ = back(&mut r.upgrade().await).await }).await;
    let (t, local) = open_udp(at, quick()).await;
    let programs = [(program(local).await, 1u8), (program(local).await, 2)];
    // All at once: nothing may be joined, or reach the other one.
    const SIZES: [usize; 6] = [0, 1, 1200, 0, 9300, 3];
    for n in SIZES {
        for (p, tag) in &programs {
            p.send(&vec![*tag; n]).await.unwrap();
        }
    }
    for (p, tag) in &programs {
        for n in SIZES {
            assert!(hear(p).await == vec![*tag; n], "program {tag}, {n} bytes");
        }
        let most = vec![*tag; 65_507];
        assert!(ask(p, &most).await == most, "program {tag}, the longest");
    }
    assert_eq!((t.status().open, t.dropped()), (2, 0));
}

#[tokio::test]
async fn a_program_does_not_notice_that_its_connection_ended() {
    let n = AtomicUsize::new(0);
    let at = voice(move |r| {
        let n = n.fetch_add(1, SeqCst);
        async move {
            let mut ws = r.upgrade().await;
            if n < 3 {
                let m = next(&mut ws).await.unwrap();
                ws.send(m).await.unwrap();
            }
            match n {
                0 => return, // cut off
                1 => ws.send(close(1012, "The service moved.")).await.unwrap(),
                2 => ws.send(close(4004, "Idle.")).await.unwrap(),
                _ => {}
            }
            back(&mut ws).await;
        }
    })
    .await;
    let (t, local) = open_udp(at, quick()).await;
    let p = program(local).await;
    for i in 0..4u8 {
        // One sent just before the end is lost, as UDP's may be: programs ask again.
        let heard = async { while hear(&p).await != [i] {} };
        let asking = async {
            loop {
                p.send(&[i]).await.unwrap();
                tokio::time::sleep(Duration::from_millis(100)).await;
            }
        };
        tokio::select! { () = heard => {}, () = asking => {} }
    }
    let s = t.status();
    assert!(s.state == State::Listening && s.note.is_none(), "{:?} {:?}", s.state, s.note);
}

#[tokio::test]
async fn the_one_question_waits_for_the_connection() {
    let at = voice(|r| async {
        tokio::time::sleep(Duration::from_secs(1)).await; // far longer than a datagram may wait for the line
        back(&mut r.upgrade().await).await;
    })
    .await;
    let (t, local) = open_udp(at, quick()).await;
    assert_eq!(ask(&program(local).await, b"question").await, b"question");
    assert_eq!(t.dropped(), 0);
}

/// Windows reports an answer that found nobody at the next read of the port.
#[tokio::test]
async fn a_program_that_left_stops_nothing() {
    let (tell, mut told) = mpsc::unbounded_channel();
    let at = voice(move |r| {
        let tell = tell.clone();
        async move {
            let mut ws = r.upgrade().await;
            let m = next(&mut ws).await.unwrap();
            if m == data(b"bye") {
                for _ in 0..3 {
                    tokio::time::sleep(Duration::from_millis(100)).await;
                    ws.send(m.clone()).await.unwrap();
                }
                tell.send(()).unwrap();
            } else {
                ws.send(m).await.unwrap();
            }
            back(&mut ws).await;
        }
    })
    .await;
    let (_t, local) = open_udp(at, quick()).await;
    let gone = program(local).await;
    gone.send(b"bye").await.unwrap();
    drop(gone);
    told.recv().await.unwrap();
    assert_eq!(ask(&program(local).await, b"still there?").await, b"still there?");
}

#[tokio::test]
async fn the_quietest_program_makes_room() {
    let (tell, mut told) = mpsc::unbounded_channel();
    let at = voice(move |r| {
        let tell = tell.clone();
        async move { _ = tell.send(back(&mut r.upgrade().await).await) }
    })
    .await;
    let (t, local) = open_udp(at, Settings { max_connections: 1, udp_idle: 10, ..quick() }).await;
    let (first, second) = (program(local).await, program(local).await);
    assert_eq!(ask(&first, b"a").await, b"a");
    second.send(b"too early").await.unwrap();
    let s = until(&t, |s| s.note.is_some()).await;
    assert!(s.note.unwrap().fix.contains("max_connections") && s.state == State::Listening);
    assert_eq!((ask(&first, b"b").await.as_slice(), t.dropped()), (&b"b"[..], 1), "one that is used was not touched");
    tokio::time::sleep(Duration::from_millis(1100)).await; // a tenth of udp_idle
    assert_eq!(ask(&second, b"c").await, b"c");
    assert!(matches!(told.recv().await.unwrap(), Some(Message::Close(Some(f))) if u16::from(f.code) == 1000));
}

/// The same where Kild is what is full. A rate limit refuses with 429 too, and
/// ending a connection would not help.
#[tokio::test]
async fn only_a_full_address_costs_a_quiet_connection() {
    let (tell, mut told) = mpsc::unbounded_channel();
    let refuse = Arc::new(Mutex::new(None));
    let code = refuse.clone();
    let at = voice(move |r| {
        let (tell, code) = (tell.clone(), code.clone());
        async move {
            let now: Option<&str> = *code.lock().unwrap();
            if let Some(c) = now {
                return r.answer(429, &format!(r#"{{"title":"Too many","detail":"Too many.","code":"{c}"}}"#)).await;
            }
            let end = back(&mut r.upgrade().await).await;
            *code.lock().unwrap() = None; // now there is room
            _ = tell.send(end);
        }
    })
    .await;
    let (t, local) = open_udp(at, Settings { udp_idle: 10, retry_for: 5, ..quick() }).await;
    let quiet = program(local).await;
    assert_eq!(ask(&quiet, b"a").await, b"a");
    tokio::time::sleep(Duration::from_millis(1100)).await; // a tenth of udp_idle: from here on it may be ended

    *refuse.lock().unwrap() = Some("too_many_connections");
    program(local).await.send(b"b").await.unwrap();
    until(&t, |s| s.note.is_some()).await;
    tokio::time::sleep(Duration::from_millis(500)).await;
    assert!(told.try_recv().is_err(), "a rate limit ended a quiet connection");

    *refuse.lock().unwrap() = Some("address_full");
    assert_eq!(ask(&program(local).await, b"c").await, b"c");
    assert!(matches!(told.recv().await.unwrap(), Some(Message::Close(Some(f))) if u16::from(f.code) == 1000));
}

#[tokio::test]
async fn a_udp_port_that_was_saved_as_tcp() {
    let at = voice(|r| async { _ = back(&mut r.upgrade().await).await }).await;
    let t = start(address(at), 0, quick(), token(None));
    let s = until(&t, |s| s.udp && s.state == State::Listening).await;
    assert_eq!(ask(&program(s.local.unwrap()).await, b"hello").await, b"hello");
}

#[tokio::test]
async fn an_older_kild_and_a_udp_address() {
    let (tell, mut told) = mpsc::unbounded_channel();
    let at = public(move |r| {
        tell.send(()).unwrap();
        r.answer(426, r#"{"title":"Another protocol is needed","detail":"This address speaks kild-tcp.v1. Update kild-tcp.","code":"upgrade_required"}"#)
    })
    .await;
    let t = start_udp(at, 0, quick());
    let older = |s: &Status| matches!(&s.state, State::Down(f) if f.fix.contains("update Kild"));
    let local = until(&t, older).await.local.unwrap();
    program(local).await.send(b"anybody?").await.unwrap();
    told.recv().await.unwrap();
    tokio::time::sleep(Duration::from_millis(300)).await;
    assert!(older(&t.status()), "what a refused datagram says hides it: {:?}", t.status().state);
}

#[tokio::test]
async fn datagrams_do_not_wake_the_service() {
    let state = Arc::new(Mutex::new("asleep"));
    let now = state.clone();
    let at = server(move |r| {
        let doc = VOICE.replace('}', &format!(r#","state":"{}","title":"Asleep","detail":"Open its domain."}}"#, now.lock().unwrap()));
        Box::pin(async move { r.answer(200, &doc).await })
    })
    .await;
    let t = start_udp(at, 0, quick());
    until(&t, |s| down(s, Service::Asleep)).await;
    *state.lock().unwrap() = "running";
    t.recheck();
    until(&t, |s| s.state == State::Listening).await;
}

#[tokio::test]
async fn a_stuck_line_drops_the_oldest_and_counts_them() {
    const N: u32 = 1000;
    let (tell, mut told) = mpsc::unbounded_channel();
    let moves = Arc::new(Notify::new());
    let gate = moves.clone();
    let at = voice(move |r| {
        let (tell, gate) = (tell.clone(), gate.clone());
        async move {
            let mut ws = r.upgrade().await;
            let hi = next(&mut ws).await.unwrap(); // and the first ping, so the client knows from here on what is on its way
            ws.send(hi).await.unwrap();
            gate.notified().await;
            while let Some(Message::Binary(m)) = next(&mut ws).await {
                tell.send(u32::from_be_bytes(m[1..5].try_into().unwrap())).unwrap();
            }
        }
    })
    .await;
    // Only the queue's size drops here, and the line counts as alive.
    let (t, local) = open_udp(at, Settings { udp_queue: 64 << 10, udp_max_delay_ms: 60_000, connect_timeout: 30, ..quick() }).await;
    let p = program(local).await;
    assert_eq!(ask(&p, b"hi").await, b"hi");
    for i in 0..N {
        p.send(&[&i.to_be_bytes()[..], &[0; 996]].concat()).await.unwrap();
        if i % 16 == 15 {
            tokio::time::sleep(Duration::from_millis(1)).await; // the system's buffer is not what is looked at
        }
    }
    moves.notify_one();
    let mut got = vec![];
    while got.last() != Some(&(N - 1)) {
        got.push(tokio::time::timeout(Duration::from_secs(10), told.recv()).await.expect("the newest never came").unwrap());
    }
    assert!(got.is_sorted_by(|a, b| a < b), "out of order");
    let (got, dropped) = (got.len() as u64, t.dropped());
    let all = got + dropped;
    assert!(dropped > 100 && all <= u64::from(N) && all > u64::from(N) * 9 / 10, "sent {N}, arrived {got}, counted as dropped {dropped}");
}

#[tokio::test]
async fn stopping_frees_a_udp_port() {
    let at = voice(|r| async { _ = back(&mut r.upgrade().await).await }).await;
    let (t, local) = open_udp(at, quick()).await;
    ask(&program(local).await, b"x").await;
    let taken = until(&start_udp(at, local.port(), quick()), |s| matches!(s.state, State::Failed(_))).await;
    assert!(matches!(taken.state, State::Failed(f) if f.what.contains(&local.port().to_string())));
    t.stop().await;
    until(&start_udp(at, local.port(), quick()), |s| s.state == State::Listening).await;
}

// ---- signing in ----

struct Temp(PathBuf);

impl Temp {
    fn new() -> Temp {
        static N: AtomicUsize = AtomicUsize::new(0);
        let t = Temp(std::env::temp_dir().join(format!("kild-tcp-it-{}-{}", std::process::id(), N.fetch_add(1, SeqCst))));
        std::fs::create_dir_all(&t.0).unwrap();
        t
    }
}

impl Drop for Temp {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.0);
    }
}

/// A protected address whose sign-in is answered by `token` on each poll.
async fn protected(token: impl Fn(usize) -> (u16, &'static str) + Send + Sync + 'static) -> (SocketAddr, Arc<Mutex<Vec<String>>>) {
    let (polls, seen) = (AtomicUsize::new(0), Arc::new(Mutex::new(Vec::new())));
    let log = seen.clone();
    let at = server(move |r| {
        log.lock().unwrap().push(format!("{}\n{}", r.head, r.body));
        if r.is("POST /tcp/pg-1/.kild/access/tcp/device ") {
            return Box::pin(r.answer(200, r#"{"device_code":"dev","user_code":"BCDF-GHJK","verification_uri":"http://elsewhere.example/x","verification_uri_complete":"http://elsewhere.example/tcp/pg-1/.kild/access/tcp/authorize?code=BCDF-GHJK","expires_in":600,"interval":1}"#));
        }
        if r.is("POST /tcp/pg-1/.kild/access/tcp/token ") {
            let (status, body) = token(polls.fetch_add(1, SeqCst));
            return Box::pin(r.answer(status, body));
        }
        if r.header("upgrade").is_none() {
            return Box::pin(r.answer(200, PROTECTED));
        }
        Box::pin(async move {
            if r.header("authorization") == Some("Bearer the-session") {
                echo(r.upgrade().await).await;
            } else {
                r.answer(401, r#"{"title":"Sign in first","detail":"D","code":"sign_in_required"}"#).await;
            }
        })
    })
    .await;
    (at, seen)
}

fn net(at: SocketAddr) -> Net {
    Net::with(&address(at), None, proxy::Settings::default(), &quick()).unwrap()
}

#[tokio::test]
async fn the_whole_sign_in() {
    let (at, seen) = protected(|n| match n {
        0 => (400, r#"{"error":"authorization_pending","error_description":"x"}"#),
        _ => (200, r#"{"access_token":"the-session","token_type":"Bearer","expires_in":3600,"account":"ana@example.com"}"#),
    })
    .await;
    let dir = Temp::new();
    let store = Store::at(&dir.0);
    let (s, a) = (store.clone(), address(at));
    let t = start(address(at), 0, quick(), Arc::new(move || s.saved_token(&a)));
    let local = until(&t, |s| matches!(s.state, State::SignInNeeded(_))).await.local.unwrap();

    let net = net(at);
    let info = net.info(None).await.unwrap();
    let mut shown = None;
    let session = signin::sign_in(&net, &info, |p| shown = Some(p.clone())).await.unwrap();
    let shown = shown.unwrap();
    assert_eq!(shown.url, format!("http://{at}/tcp/pg-1/.kild/access/tcp/authorize?code=BCDF-GHJK"), "the page is on the address itself");
    assert_eq!((shown.code.as_str(), session.account.as_str()), ("BCDF-GHJK", "ana@example.com"));
    store.save_session(&net.address, session).unwrap();
    t.recheck();
    until(&t, |s| s.state == State::Listening).await;
    let mut c = TcpStream::connect(local).await.unwrap();
    c.write_all(b"hello").await.unwrap();
    c.shutdown().await.unwrap();
    assert_eq!(rest(&mut c).await.unwrap(), b"hello");

    let seen = seen.lock().unwrap();
    let device = seen.iter().find(|r| r.contains("tcp/device ")).unwrap();
    assert!(device.contains("\nclient_id=kild-tcp&name=") && device.contains("&os="), "{device}");
    let poll = seen.iter().find(|r| r.contains("tcp/token ")).unwrap();
    assert!(poll.ends_with("\ngrant_type=urn%3Aietf%3Aparams%3Aoauth%3Agrant-type%3Adevice_code&device_code=dev"), "{poll}");
}

#[tokio::test]
async fn a_denied_and_a_cancelled_sign_in() {
    let (at, _) = protected(|_| (400, r#"{"error":"access_denied","error_description":"x"}"#)).await;
    let net = net(at);
    let info = net.info(None).await.unwrap();
    let f = signin::sign_in(&net, &info, |_| {}).await.unwrap_err();
    assert_eq!(f.what, "The sign-in was denied");

    // Dropping it cancels: no poll follows.
    let (at, seen) = protected(|_| panic!("polled after it was cancelled")).await;
    let net = self::net(at);
    let shown = Arc::new(Notify::new());
    let tell = shown.clone();
    tokio::select! {
        r = signin::sign_in(&net, &info, move |_| tell.notify_one()) => panic!("{r:?}"),
        () = shown.notified() => {}
    }
    assert_eq!(seen.lock().unwrap().len(), 1);
}

#[tokio::test]
async fn an_old_connection_does_not_hide_a_needed_sign_in() {
    let n = AtomicUsize::new(0);
    let at = public(move |r| {
        let n = n.fetch_add(1, SeqCst);
        async move { if n == 0 { echo(r.upgrade().await).await } else { r.answer(401, "").await } }
    })
    .await;
    let (t, local) = open(at).await;
    let mut old = TcpStream::connect(local).await.unwrap();
    let mut say = async || {
        old.write_all(b"x").await.unwrap();
        old.read_u8().await.unwrap()
    };
    say().await;
    assert!(rest(&mut TcpStream::connect(local).await.unwrap()).await.is_err());
    until(&t, |s| matches!(s.state, State::SignInNeeded(_))).await;
    say().await; // the open connection carries on
    say().await;
    assert!(matches!(t.status().state, State::SignInNeeded(_)));
}

#[tokio::test]
async fn an_ended_session_asks_again() {
    let (at, _) = protected(|_| unreachable!()).await;
    let dir = Temp::new();
    let store = Store::at(&dir.0);
    store.save_session(&address(at), Session { token: Secret::new("the-session"), account: String::new(), expires: 1 }).unwrap();
    let a = address(at);
    let t = start(address(at), 0, quick(), Arc::new(move || store.saved_token(&a)));
    until(&t, |s| matches!(s.state, State::SignInNeeded(_))).await;
}

// ---- proxies ----

/// An HTTP proxy that leads every CONNECT to `to`.
async fn connect_proxy(to: SocketAddr, answer: Option<&'static str>) -> (SocketAddr, mpsc::UnboundedReceiver<String>) {
    let (tell, told) = mpsc::unbounded_channel();
    let at = server(move |mut r| {
        tell.send(r.head.clone()).unwrap();
        Box::pin(async move {
            if let Some(a) = answer {
                let _ = r.s.write_all(a.as_bytes()).await;
                return;
            }
            let mut up = TcpStream::connect(to).await.unwrap();
            r.s.write_all(b"HTTP/1.1 200 Connection established\r\n\r\n").await.unwrap();
            let _ = tokio::io::copy_bidirectional(&mut r.s, &mut up).await;
        })
    })
    .await;
    (at, told)
}

fn behind(proxy_url: &str) -> Net {
    let s = proxy::Settings { proxy: Some(proxy::parse(proxy_url).unwrap()), direct: vec![] };
    Net::with(&Address::parse("http://pg-1.kild.test").unwrap(), None, s, &quick()).unwrap()
}

#[tokio::test]
async fn through_a_proxy() {
    let (heads, mut seen) = mpsc::unbounded_channel();
    let kild = public(move |r| {
        heads.send(r.head.clone()).unwrap();
        async { echo(r.upgrade().await).await }
    })
    .await;
    let (at, mut asked) = connect_proxy(kild, None).await;
    let net = behind(&format!("http://ana:p%40ss@{at}"));
    let session = Token { secret: Secret::new("the-session"), machine: false, expired: false };
    let mut ws = net.upgrade(Some(&session), false).await.unwrap();
    ws.send(data(b"hi")).await.unwrap();
    assert_eq!(ws.next().await.unwrap().unwrap(), data(b"hi"));

    let connect = asked.recv().await.unwrap();
    assert!(connect.starts_with("CONNECT pg-1.kild.test:80 HTTP/1.1\r\n"), "{connect}");
    assert_eq!(header(&connect, "proxy-authorization"), Some("Basic YW5hOnBAc3M="));
    assert!(!connect.contains("the-session"), "the proxy got the sign-in");
    let head = seen.recv().await.unwrap();
    assert_eq!(header(&head, "authorization"), Some("Bearer the-session"));
    assert_eq!(header(&head, "proxy-authorization"), None);
}

#[tokio::test]
async fn proxies_that_refuse() {
    let nowhere: SocketAddr = "127.0.0.1:9".parse().unwrap();
    for (answer, user, says) in [
        ("HTTP/1.1 407 X\r\nProxy-Authenticate: Basic realm=\"x\"\r\n\r\n", "", "HTTPS_PROXY=http://user:password@"),
        ("HTTP/1.1 407 X\r\nProxy-Authenticate: Basic realm=\"x\"\r\n\r\n", "ana:hunter2@", "refused the sign-in"),
        ("HTTP/1.1 407 X\r\nProxy-Authenticate: Negotiate\r\nProxy-Authenticate: NTLM\r\n\r\n", "", "Negotiate, NTLM"),
        ("HTTP/1.1 403 X\r\n\r\n", "", "does not allow"),
        ("SSH-2.0-x\r\n", "", "hung up"),
    ] {
        let (at, _asked) = connect_proxy(nowhere, Some(answer)).await;
        let f = behind(&format!("http://{user}{at}")).info(None).await.unwrap_err().to_string();
        assert!(f.contains(says) && !f.contains("hunter2"), "{answer}: {f}");
    }
}

#[tokio::test]
async fn other_redirects_are_not_followed() {
    let f = net(redirect("https://127.0.0.1/tcp/pg-1".into()).await).info(None).await.unwrap_err();
    assert!(f.what.contains("elsewhere") && f.fix.contains("https://127.0.0.1/tcp/pg-1"), "{f}");
    for to in ["https://127.0.0.1.example.com/tcp/pg-1", "https://127.0.0.1/tcp/pg-2", "https://127.0.0.1/login", "http://127.0.0.1:1/tcp/pg-1", "/tcp/pg-1"] {
        let f = reach(&address(redirect(to.into()).await), None, &quick()).await.err().unwrap();
        assert!(f.what.contains("elsewhere") && f.why.contains(to) && f.fix.contains("in a browser"), "{to}: {f}");
    }
}

/// A server that sends everybody somewhere else.
async fn redirect(to: String) -> SocketAddr {
    server(move |mut r| {
        let answer = format!("HTTP/1.1 301 X\r\nLocation: {to}\r\nContent-Length: 0\r\n\r\n");
        Box::pin(async move {
            let _ = r.s.write_all(answer.as_bytes()).await;
        })
    })
    .await
}

// ---- TLS ----

#[tokio::test]
async fn certificates() {
    use rcgen::{BasicConstraints, CertificateParams, CertifiedIssuer, IsCa, KeyPair, date_time_ymd};
    let mut p = CertificateParams::new(vec![]).unwrap();
    p.is_ca = IsCa::Ca(BasicConstraints::Unconstrained);
    let ca = CertifiedIssuer::self_signed(p, KeyPair::generate().unwrap()).unwrap();
    let dir = Temp::new();
    let file = dir.0.join("ca.pem");
    let pem = data_encoding::BASE64_MIME.encode(ca.der());
    std::fs::write(&file, format!("-----BEGIN CERTIFICATE-----\r\n{pem}-----END CERTIFICATE-----\r\n")).unwrap();

    let serve = async |name: &str, until: i32| {
        let mut p = CertificateParams::new(vec![name.to_owned()]).unwrap();
        p.not_after = date_time_ymd(until, 1, 1);
        let key = KeyPair::generate().unwrap();
        let cert = p.signed_by(&key, &ca).unwrap();
        #[expect(deprecated)] // the client's, see net.rs
        let crypto = Arc::new(rustls::crypto::ring::default_provider());
        let config = rustls::ServerConfig::builder_with_provider(crypto).with_safe_default_protocol_versions().unwrap().with_no_client_auth();
        let config = config.with_single_cert(vec![cert.der().clone()], rustls::pki_types::PrivatePkcs8KeyDer::from(key.serialize_der()).into()).unwrap();
        let tls = tokio_rustls::TlsAcceptor::from(Arc::new(config));
        let l = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let at = l.local_addr().unwrap();
        tokio::spawn(async move {
            while let Ok((c, _)) = l.accept().await {
                if let Ok(s) = tls.accept(c).await
                    && let Some(r) = Req::read(Box::new(s)).await
                {
                    r.answer(200, PUBLIC).await;
                }
            }
        });
        Address::parse(&format!("https://localhost:{}/tcp/pg-1", at.port())).unwrap()
    };
    let ask = async |a: &Address, ca: Option<&std::path::Path>| match Net::with(a, ca, proxy::Settings::default(), &quick()) {
        Ok(n) => n.info(None).await.map_err(|f| f.to_string()),
        Err(f) => Err(f.to_string()),
    };

    let good = serve("localhost", 2100).await;
    assert_eq!(ask(&good, Some(&file)).await.unwrap().name, "postgres");
    // The same address over http, sent to https by a proxy in front of Kild.
    let http = redirect(good.to_string()).await;
    let http = Address::parse(&format!("http://localhost:{}/tcp/pg-1", http.port())).unwrap();
    let (net, info) = reach(&http, Some(&file), &quick()).await.unwrap();
    assert_eq!((net.address, info.name.as_str()), (good.clone(), "postgres"));
    let f = reach(&http, None, &quick()).await.err().unwrap().to_string();
    assert!(f.contains("--ca"), "https is checked like any other: {f}");
    let f = ask(&good, None).await.unwrap_err();
    assert!(f.contains("--ca"), "{f}"); // untrusted, or a machine without any authority
    let f = ask(&serve("other.example.com", 2100).await, Some(&file)).await.unwrap_err();
    assert!(f.contains("not for localhost") && f.contains("other.example.com"), "{f}");
    let f = ask(&serve("localhost", 2020).await, Some(&file)).await.unwrap_err();
    assert!(f.contains("has expired") && f.contains("days ago") && f.contains("date and time"), "{f}");

    let l = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let plain = l.local_addr().unwrap();
    tokio::spawn(async move {
        let (mut c, _) = l.accept().await.unwrap();
        let _ = c.read(&mut [0; 1]).await;
        let _ = c.write_all(b"HTTP/1.1 400 Bad Request\r\n\r\n").await;
        let _ = c.read_to_end(&mut Vec::new()).await; // closing with bytes unread would reset it
    });
    let f = ask(&Address::parse(&format!("https://{plain}/tcp/pg-1")).unwrap(), Some(&file)).await.unwrap_err();
    assert!(f.contains("does not speak HTTPS"), "{f}");
    let f = ask(&good, Some(&dir.0.join("none.pem"))).await.unwrap_err();
    assert!(f.contains("none.pem"), "{f}");
}

// ---- the command ----

fn command(dir: &Temp, args: &[&str]) -> Command {
    let mut c = Command::new(env!("CARGO_BIN_EXE_kild-tcp"));
    c.args(args).env("KILD_TCP_DIR", &dir.0).env("KILD_TCP_NO_UPDATE_CHECK", "1").env_remove("KILD_TCP_TOKEN");
    c
}

#[tokio::test(flavor = "multi_thread")]
async fn opening_an_address_keeps_nothing() {
    let (at, _) = protected(|_| (200, r#"{"access_token":"the-session","token_type":"Bearer","expires_in":3600,"account":"ana@example.com"}"#)).await;
    let (url, dir) = (address(at).to_string(), Temp::new());
    let port = std::net::TcpListener::bind("127.0.0.1:0").unwrap().local_addr().unwrap().port().to_string();
    let open = async || {
        let mut c = tokio::process::Command::from(command(&dir, &[&url, "--port", &port, "--no-browser"]));
        let mut child = c.stdout(std::process::Stdio::piped()).stderr(std::process::Stdio::piped()).kill_on_drop(true).spawn().unwrap();
        let mut line = String::new();
        tokio::io::BufReader::new(child.stdout.take().unwrap()).read_line(&mut line).await.unwrap();
        child.kill().await.unwrap();
        assert!(line.contains(&url), "{line}");
        let mut said = String::new();
        child.stderr.take().unwrap().read_to_string(&mut said).await.unwrap();
        assert!(!said.contains("the-session"), "{said}");
        said
    };
    let kept = || ["config.json", "tokens.json"].map(|f| dir.0.join(f).exists());
    assert!(open().await.contains("until kild-tcp ends"));
    assert_eq!(kept(), [false, false]);

    let mut c = command(&dir, &["login", &url, "--no-browser"]);
    let out = tokio::task::spawn_blocking(move || c.output().unwrap()).await.unwrap();
    assert!(out.status.success(), "{out:?}");
    assert_eq!(kept(), [false, true]);
    assert!(!open().await.contains("Sign in"), "it has the sign-in of `login`");
}

#[tokio::test(flavor = "multi_thread")]
async fn the_command() {
    let at = public(|r| async { echo(r.upgrade().await).await }).await;
    let url = address(at).to_string();
    let dir = Temp::new();
    let run = async |args: &[&str]| {
        let out = tokio::task::spawn_blocking({
            let mut c = command(&dir, args);
            move || c.output().unwrap()
        });
        let out = out.await.unwrap();
        (out.status.code().unwrap(), String::from_utf8(out.stdout).unwrap(), String::from_utf8(out.stderr).unwrap())
    };

    let (code, out, _) = run(&["version"]).await;
    assert_eq!((code, out.trim()), (0, "kild-tcp dev"));
    for (args, says) in [
        (&["lgoin", "x"][..], "Did you mean `login`?"),
        (&["ls", "--port", "1"], "does not take --port"),
        (&[], "kild-tcp up"),
        (&["add"], "missing"),
        (&["up", "--nmae"], "--name"),
    ] {
        let (code, out, err) = run(args).await;
        assert!(code == 2 && out.is_empty() && err.contains(says), "{args:?}: {code} {err}");
    }
    let (code, _, err) = run(&["up"]).await;
    assert!(code == 1 && err.contains("kild-tcp add <address>"), "{err}");

    // A free port for the test: nothing else opens the one just closed.
    let port = std::net::TcpListener::bind("127.0.0.1:0").unwrap().local_addr().unwrap().port().to_string();
    let (code, _, err) = run(&["add", &url, "--port", &port]).await;
    assert_eq!(code, 0, "{err}");
    let (_, out, _) = run(&["ls"]).await;
    assert_eq!(out.trim_end(), format!("postgres\tlocalhost:{port}\t-\t{url}"));
    let (_, out, _) = run(&["login", "postgres"]).await;
    assert!(out.contains("public"), "{out}");

    let mut up = tokio::process::Command::from(command(&dir, &["up"]));
    let mut child = up.stdout(std::process::Stdio::piped()).stderr(std::process::Stdio::null()).kill_on_drop(true).spawn().unwrap();
    let mut line = String::new();
    tokio::io::BufReader::new(child.stdout.take().unwrap()).read_line(&mut line).await.unwrap();
    assert_eq!(line.trim_end(), format!("postgres\tlocalhost:{port}\t{url}"));
    let mut c = TcpStream::connect(format!("127.0.0.1:{port}")).await.unwrap();
    c.write_all(b"through the command").await.unwrap();
    c.shutdown().await.unwrap();
    assert_eq!(rest(&mut c).await.unwrap(), b"through the command");
    let (code, _, err) = run(&[&url, "--port", &port]).await;
    assert!(code == 1 && err.contains("is in use") && err.contains("--port "), "{err}");
    child.kill().await.unwrap();

    let (_, out, _) = run(&["rm", "postgres"]).await;
    assert!(out.contains(&format!("kild-tcp add {url} --name postgres --port {port}")), "{out}");
    assert_eq!(run(&["ls"]).await.1, "");
}
