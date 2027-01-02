//! A port on this machine that leads to an address: a listener, and one
//! WebSocket for each connection it accepts. There is no connection to Kild
//! while nobody uses the port, so there is none to lose either; what is
//! retried is opening one. A UDP port is the same with a WebSocket for each
//! program's socket, which is opened again when it breaks (udp.rs).

use crate::address::Address;
use crate::net::{Info, Net, Stream, Up};
use crate::store::{Settings, Token};
use crate::udp::{self, Flow, Flows, Pace, held};
use crate::{Fault, Kind, Service, wire};
use futures_util::{SinkExt, StreamExt};
use socket2::{Domain, SockRef, Socket, Type};
use std::io;
use std::net::{IpAddr, Ipv4Addr, Ipv6Addr, SocketAddr};
use std::path::PathBuf;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering::Relaxed};
use std::sync::{Arc, Mutex};
use std::time::Duration;
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::{TcpListener, TcpStream, UdpSocket};
use tokio::sync::{Notify, watch};
use tokio::task::{JoinHandle, JoinSet};
use tokio::time::{Instant, sleep, timeout};
use tokio_tungstenite::WebSocketStream;
use tokio_tungstenite::tungstenite::protocol::{CloseFrame, Message, frame::coding::CloseCode};

/// Asked for before every connection, so a sign-in made meanwhile (also by
/// the other program) counts at once.
pub type TokenSource = Arc<dyn Fn() -> Result<Option<Token>, Fault> + Send + Sync>;

pub struct Options {
    pub address: Address,
    /// The port on this machine; 0 takes any free one.
    pub port: u16,
    /// A UDP port, as far as anyone knows. The address says it for certain.
    pub udp: bool,
    pub bind: IpAddr,
    pub ca: Option<PathBuf>,
    pub settings: Settings,
    pub token: TokenSource,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum State {
    Opening,
    Listening,
    /// The port is open, but Kild lets nobody in without a sign-in.
    SignInNeeded(Fault),
    /// The port is open, but the last try did not get through. It recovers by
    /// itself when a try does.
    Down(Fault),
    /// The port is closed and stays so.
    Failed(Fault),
    /// Stopped.
    Off,
}

#[derive(Clone, Debug)]
pub struct Status {
    pub state: State,
    /// Where it listens.
    pub local: Option<SocketAddr>,
    /// That is a UDP port.
    pub udp: bool,
    /// The service's name, once the address told it.
    pub service: Option<String>,
    /// Open connections.
    pub open: usize,
    /// What last ended one connection and says nothing about the rest (idle
    /// for too long, too many at once).
    pub note: Option<Fault>,
}

struct Shared {
    status: watch::Sender<Status>,
    sent: AtomicU64,
    received: AtomicU64,
    /// UDP: datagrams that were not carried.
    dropped: Arc<AtomicU64>,
    flows: Flows,
    stop: Notify,
    recheck: Notify,
    address: Address,
    settings: Settings,
    token: TokenSource,
}

/// An open port. Dropping it closes everything too; `stop` also waits for it.
pub struct Tunnel {
    shared: Arc<Shared>,
    task: JoinHandle<()>,
}

impl Tunnel {
    /// Starts at once and returns; what becomes of it is in the status.
    pub fn start(rt: &tokio::runtime::Handle, o: Options) -> Tunnel {
        let status = Status { state: State::Opening, local: None, udp: o.udp, service: None, open: 0, note: None };
        let shared = Arc::new(Shared {
            status: watch::Sender::new(status),
            sent: AtomicU64::new(0),
            received: AtomicU64::new(0),
            dropped: Arc::default(),
            flows: Flows::default(),
            stop: Notify::new(),
            recheck: Notify::new(),
            address: o.address,
            settings: o.settings,
            token: o.token,
        });
        let s = shared.clone();
        let task = rt.spawn(async move {
            let mut open = JoinSet::new();
            let end = tokio::select! {
                () = s.stop.notified() => State::Off,
                f = s.run(o.bind, o.port, o.udp, o.ca, &mut open) => State::Failed(f),
            };
            open.shutdown().await;
            s.status.send_modify(|v| {
                v.state = end;
                v.local = None;
            });
        });
        Tunnel { shared, task }
    }

    pub fn status(&self) -> Status {
        self.shared.status.borrow().clone()
    }

    /// Bytes sent to the service and received from it, over all connections.
    pub fn traffic(&self) -> (u64, u64) {
        (self.shared.sent.load(Relaxed), self.shared.received.load(Relaxed))
    }

    /// Datagrams left out, since the line was too slow for them or there was none.
    pub fn dropped(&self) -> u64 {
        self.shared.dropped.load(Relaxed)
    }

    /// Follows the status: `changed().await`, then `borrow_and_update()`.
    /// Traffic alone is no change.
    pub fn subscribe(&self) -> watch::Receiver<Status> {
        self.shared.status.subscribe()
    }

    /// Looks at the address again now, after a sign-in for example.
    pub fn recheck(&self) {
        self.shared.recheck.notify_one();
    }

    /// Closes its connections and the port; both are gone when it returns.
    pub async fn stop(mut self) {
        self.shared.stop.notify_one();
        let _ = (&mut self.task).await;
    }
}

impl Drop for Tunnel {
    fn drop(&mut self) {
        self.task.abort();
    }
}

impl Shared {
    /// Runs until something it can't recover from.
    async fn run(self: &Arc<Self>, bind: IpAddr, port: u16, udp: bool, ca: Option<PathBuf>, open: &mut JoinSet<()>) -> Fault {
        let mut listeners = match Port::open(bind, port, udp, self.settings.udp_queue) {
            Ok(l) => l,
            Err(e) => return port_fault(&self.address, bind, port, udp, &e),
        };
        self.status.send_modify(|s| s.local = listeners.at());
        let (address, settings) = (self.address.clone(), self.settings.clone());
        let net = match tokio::task::spawn_blocking(move || Net::new(&address, ca.as_deref(), &settings)).await {
            Ok(Ok(net)) => Arc::new(net),
            Ok(Err(f)) => return f,
            Err(e) => return Fault::new("kild-tcp could not start", format!("{e}."), "Report this as a bug in kild-tcp."),
        };
        loop {
            tokio::select! {
                () = self.watch(&net, matches!(listeners, Port::Udp(..))) => {}
                never = async {
                    match &listeners {
                        Port::Tcp(a, b) => self.serve(&net, a, b.as_ref(), open).await,
                        Port::Udp(a, b) => self.datagrams(&net, a, b.as_ref(), open).await,
                    }
                } => match never {},
            }
            // Saved without a look at it, and it is a UDP port.
            open.shutdown().await;
            drop(listeners);
            listeners = match Port::open(bind, port, true, self.settings.udp_queue) {
                Ok(l) => l,
                Err(e) => return port_fault(&self.address, bind, port, true, &e),
            };
            self.status.send_modify(|s| (s.local, s.udp) = (listeners.at(), true));
        }
    }

    async fn serve(self: &Arc<Self>, net: &Arc<Net>, first: &TcpListener, second: Option<&TcpListener>, open: &mut JoinSet<()>) -> std::convert::Infallible {
        loop {
            let got = tokio::select! {
                r = first.accept() => r,
                r = async { match second { Some(l) => l.accept().await, None => std::future::pending().await } } => r,
                Some(_) = open.join_next() => continue,
            };
            let Ok((local, _)) = got else {
                sleep(Duration::from_millis(100)).await; // out of file descriptors: they come back as connections close
                continue;
            };
            let _ = local.set_nodelay(true);
            // Until it ended well, dropping it resets it: the program sees a
            // failure, not a short answer. The port is free at once, too.
            let _ = SockRef::from(&local).set_linger(Some(Duration::ZERO));
            if open.len() >= self.settings.max_connections.max(1) {
                self.fault(
                    Fault::new(
                        format!("{} connections are open", open.len()),
                        "That is the most kild-tcp carries for one address (max_connections); one more was closed.",
                        "Use a smaller pool in your program, or raise settings.max_connections in config.json.",
                    )
                    .kind(Kind::Once),
                );
                continue;
            }
            let (shared, net) = (self.clone(), net.clone());
            open.spawn(async move { shared.carry(&net, local).await });
        }
    }

    /// Hands each datagram to the flow of the program it came from.
    async fn datagrams(
        self: &Arc<Self>,
        net: &Arc<Net>,
        first: &Arc<UdpSocket>,
        second: Option<&Arc<UdpSocket>>,
        open: &mut JoinSet<()>,
    ) -> std::convert::Infallible {
        let (mut a, mut b) = (vec![0; udp::MAX_DATAGRAM + 1], vec![0; udp::MAX_DATAGRAM + 1]);
        loop {
            let (got, socket) = tokio::select! {
                r = udp::receive(first, &mut a) => (r, first),
                r = async { match second { Some(s) => udp::receive(s, &mut b).await, None => std::future::pending().await } } => (r, second.unwrap_or(first)),
                Some(_) = open.join_next() => {
                    self.flows.sweep();
                    continue;
                }
            };
            let (m, from) = match got {
                Ok(v) => v,
                // Windows says so after an answer to a program that is gone; the port is fine.
                Err(e) if e.kind() == io::ErrorKind::ConnectionReset => continue,
                Err(_) => {
                    sleep(Duration::from_millis(10)).await;
                    continue;
                }
            };
            let m = match self.flows.get(&from) {
                Some(f) => match f.put(m) {
                    Ok(()) => continue,
                    Err(m) => m,
                },
                None => m,
            };
            if open.len() >= self.settings.max_connections.max(1) && !self.flows.spare(self.udp_idle() / 10) {
                self.dropped.fetch_add(1, Relaxed);
                self.fault(
                    Fault::new(
                        format!("{} UDP sockets use this port", self.settings.max_connections.max(1)),
                        "That is the most kild-tcp carries for one address (max_connections), and none of them is quiet; what another one sent was dropped.",
                        "Close some programs, or raise settings.max_connections in config.json.",
                    )
                    .kind(Kind::Once),
                );
                continue;
            }
            let f = Arc::new(Flow::new(from, socket.clone(), self.settings.udp_queue, self.dropped.clone()));
            let _ = f.put(m);
            self.flows.add(f.clone());
            let (shared, net) = (self.clone(), net.clone());
            open.spawn(async move {
                shared.flow(&net, &f).await;
                f.end();
            });
        }
    }

    fn udp_idle(&self) -> Duration {
        Settings::secs(self.settings.udp_idle)
    }

    fn udp_late(&self) -> Duration {
        Duration::from_millis(self.settings.udp_max_delay_ms.clamp(10, 60_000))
    }

    /// Carries a program's datagrams until it is quiet for long enough. The
    /// connection may break and come back meanwhile: the program notices no
    /// more than a gap.
    async fn flow(&self, net: &Net, f: &Flow) {
        let _open = Open::new(&self.status);
        let (idle, late) = (self.udp_idle(), self.udp_late());
        let over = async {
            loop {
                match idle.saturating_sub(f.quiet()) {
                    Duration::ZERO => break,
                    left => sleep(left).await,
                }
            }
        };
        tokio::pin!(over);
        // What was sent before the first connection was there waits for it: a program often starts with its one question.
        let mut patience = Settings::secs(self.settings.connect_timeout);
        let mut wait = FIRST_WAIT;
        loop {
            let dialed = tokio::select! {
                r = self.dial(net, true, || self.flows.spare(idle / 10)) => r,
                () = f.leave.notified() => return,
                () = &mut over => return,
            };
            let mut failed = dialed.is_err();
            if let Ok((ws, machine)) = dialed {
                self.reached(false);
                f.freshen(patience);
                patience = late;
                let began = Instant::now();
                let end = tokio::select! {
                    r = self.relay(ws, f, idle, late) => r,
                    never = self.quiet() => match never {},
                };
                match end {
                    Relayed::Left => return,
                    Relayed::Done if f.finish() => return,
                    Relayed::Done | Relayed::Again => {}
                    Relayed::Fault(e) => {
                        self.fault(self.explain(e, machine));
                        failed = true;
                    }
                }
                if !failed && began.elapsed() < Duration::from_secs(10) {
                    sleep(wait).await; // one that never lasts
                    wait = (wait * 2).min(MOST_WAIT);
                } else {
                    wait = FIRST_WAIT;
                }
            }
            if failed {
                // The status says why. Another try when that is over, or after a while, and only for a program that still sends.
                let mut status = self.status.subscribe();
                let fine = status.borrow_and_update().state == State::Listening;
                tokio::select! {
                    () = sleep(Settings::secs(if fine { self.settings.retry_first } else { self.settings.retry_max })) => {}
                    _ = status.wait_for(|s| s.state == State::Listening), if !fine => {}
                    () = f.leave.notified() => return,
                    () = &mut over => return,
                }
                f.freshen(late);
                if f.finish() {
                    return;
                }
            }
        }
    }

    /// Carries datagrams both ways over one WebSocket until it ends.
    async fn relay(&self, ws: WebSocketStream<Stream>, f: &Flow, idle: Duration, late: Duration) -> Relayed {
        let (mut tx, mut rx) = ws.split();
        let pace = Mutex::new(Pace::new(late));
        let (back, beat, beating) = (Notify::new(), Notify::new(), AtomicBool::new(false));

        let up = async {
            loop {
                let (ready, ask) = {
                    let (now, mut p) = (Instant::now(), held(&pace));
                    let ready = p.ready(now);
                    (ready, p.prove(now, ready) || beating.swap(false, Relaxed))
                };
                if ask && tx.send(Message::Ping(Vec::new().into())).await.is_err() {
                    std::future::pending::<()>().await; // the reader finds out why
                }
                if !ready {
                    back.notified().await;
                    continue;
                }
                let Some(m) = f.take(late) else {
                    tokio::select! {
                        () = f.more.notified() => {}
                        () = beat.notified() => {}
                    }
                    continue;
                };
                let n = m.len();
                if tx.send(Message::binary(m)).await.is_err() {
                    std::future::pending::<()>().await;
                }
                held(&pace).wrote(n);
                self.sent.fetch_add(n as u64 - 1, Relaxed);
            }
        };

        let (every, dead) = (Settings::secs(self.settings.ping_interval), Settings::secs(self.settings.connect_timeout));
        let down = async {
            let mut tick = tokio::time::interval(Duration::from_secs(1));
            tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
            let mut spoke = false;
            loop {
                let m = tokio::select! {
                    m = rx.next() => m,
                    () = f.leave.notified() => return (Relayed::Left, Some(CloseCode::Normal)),
                    _ = tick.tick() => {
                        if f.quiet() >= idle {
                            return (Relayed::Done, Some(CloseCode::Normal));
                        }
                        let (now, mut p) = (Instant::now(), held(&pace));
                        if p.silent(now) >= dead {
                            return (Relayed::Again, None); // the line is dead: it always answers, unlike one that carries TCP
                        }
                        if p.ask(now, every) {
                            beating.store(true, Relaxed);
                            beat.notify_one();
                        }
                        continue;
                    }
                };
                match m {
                    Some(Ok(Message::Binary(b))) => {
                        let Some(wire::Frame::Data(p)) = wire::decode(&b) else { return (broken(), Some(CloseCode::Protocol)) };
                        f.moved();
                        match f.socket.send_to(p, f.from).await {
                            Ok(_) => _ = self.received.fetch_add(p.len() as u64, Relaxed),
                            Err(_) => f.lost_one(), // the program is gone, or the system takes none that long
                        };
                        if !std::mem::replace(&mut spoke, true) {
                            self.reached(true);
                        }
                    }
                    Some(Ok(Message::Pong(_))) => {
                        held(&pace).pong(Instant::now());
                        back.notify_one();
                    }
                    Some(Ok(Message::Ping(_) | Message::Frame(_))) => {}
                    Some(Ok(Message::Text(_))) => return (broken(), Some(CloseCode::Protocol)),
                    Some(Ok(Message::Close(c))) => {
                        let end = match c {
                            Some(c) if u16::from(c.code) == wire::close::IDLE => Relayed::Done,
                            Some(c) => match wire::closed(c.code.into(), &c.reason) {
                                None => Relayed::Done,
                                Some(e) if e.kind == Kind::Retry => Relayed::Again,
                                Some(e) => Relayed::Fault(e),
                            },
                            None => Relayed::Again,
                        };
                        return (end, None);
                    }
                    Some(Err(_)) | None => return (Relayed::Again, None),
                }
            }
        };

        let (end, farewell): (Relayed, Option<CloseCode>) = tokio::select! {
            never = up => never,
            e = down => e,
        };
        if let Some(code) = farewell {
            let _ = timeout(Duration::from_secs(1), async {
                let _ = tx.send(Message::Close(Some(CloseFrame { code, reason: "".into() }))).await;
                while let Some(Ok(_)) = rx.next().await {}
            })
            .await;
        }
        end
    }

    /// Asks the address about itself: at the start, when asked to, and while
    /// it can't be reached or its service is down, until that is over. An
    /// older Kild does not say how the service is: then only a connection finds out.
    /// It returns when a port opened for TCP turns out to be a UDP one.
    async fn watch(&self, net: &Net, udp: bool) {
        let mut status = self.status.subscribe();
        let mut tells = false;
        let first = Settings::secs(self.settings.retry_first);
        let mut wait = first;
        let mut waited = false; // this look came by itself, some time after what went wrong
        loop {
            // A token that can't be read is said by known; the address answers without one.
            match net.info((self.token)().ok().flatten().as_ref()).await {
                Ok(i) if i.udp && !udp => return,
                Ok(i) if !i.udp && udp => self.fault(Fault::new(
                    "This Kild is older than the address",
                    "The address carries UDP, and the Kild that runs there now carries only TCP.",
                    "Ask its owner to update Kild.",
                )),
                Ok(i) => {
                    tells = i.up != Up::Unknown;
                    self.known(&i, waited);
                }
                Err(f) => self.fault(f),
            }
            let pause = |s: &State| match s {
                State::Down(f) if f.kind == Kind::Target && f.service.is_some_and(Service::coming) => Some(self.settings.starting_max),
                State::Down(f) if f.kind == Kind::Retry || f.kind == Kind::Target && tells => Some(self.settings.retry_max),
                _ => None,
            };
            let most = pause(&status.borrow_and_update().state).map(Settings::secs);
            if let Some(most) = most {
                wait = wait.min(most);
                waited = tokio::select! {
                    () = sleep(wait) => { wait *= 2; true }
                    () = self.recheck.notified() => false
                };
            } else {
                waited = false;
                wait = first;
                tokio::select! {
                    () = self.recheck.notified() => {}
                    _ = status.wait_for(|s| pause(&s.state).is_some()) => {}
                }
            }
        }
    }

    fn known(&self, i: &Info, waited: bool) {
        let token = (self.token)();
        let needed = i.sign_in && matches!(&token, Ok(t) if t.as_ref().is_none_or(|t| t.expired));
        self.status.send_if_modified(|s| {
            let named = s.service.as_ref() != Some(&i.name);
            s.service = Some(i.name.clone());
            let next = match (&token, &s.state) {
                (Err(f), _) => State::Down(f.clone()),
                _ if needed => State::SignInNeeded(sign_in(&self.address, "This service lets in only people its access policy names.")),
                _ if let Up::No(f) = &i.up => State::Down(f.clone()),
                // A connection just found it down, and Kild knows of nothing yet: what it says a while later counts.
                (_, State::Down(f)) if f.kind == Kind::Target && f.service.is_none() && !(waited && i.up == Up::Yes) => return named,
                _ => State::Listening,
            };
            let changed = s.state != next;
            s.state = next;
            named || changed
        });
    }

    fn fault(&self, f: Fault) {
        self.status.send_if_modified(|s| {
            let next = match f.kind {
                Kind::Once => {
                    let changed = s.note.as_ref() != Some(&f);
                    s.note = Some(f);
                    return changed;
                }
                Kind::SignIn => State::SignInNeeded(f),
                Kind::Target if matches!(&s.state, State::Down(was) if was.service.is_some()) => {
                    self.recheck.notify_one(); // Kild said why already, unless that changed
                    return false;
                }
                _ => State::Down(f),
            };
            let changed = s.state != next;
            s.state = next;
            changed
        });
    }

    /// A new connection got through to Kild, or heard from the service
    /// (spoke). Only that shows that the service is back; and it shows no
    /// more, since an old connection outlives the sign-in it was opened with.
    fn reached(&self, spoke: bool) {
        self.status.send_if_modified(|s| {
            let back = match &s.state {
                State::Listening => false,
                State::Down(f) if f.kind == Kind::Target => spoke,
                _ => !spoke,
            };
            if back {
                s.state = State::Listening;
            }
            back
        });
    }

    async fn carry(&self, net: &Net, local: TcpStream) {
        let _open = Open::new(&self.status);
        let Ok((ws, machine)) = self.dial(net, false, || false).await else { return };
        self.reached(false);
        let end = tokio::select! {
            r = self.splice(ws, local) => r,
            never = self.quiet() => match never {},
        };
        if let Err(f) = end {
            self.fault(self.explain(f, machine));
        }
    }

    /// Asks how the service is when nothing comes back: it may be waking up for this connection.
    async fn quiet(&self) -> std::convert::Infallible {
        let before = self.received.load(Relaxed);
        sleep(Settings::secs(self.settings.retry_first)).await;
        if self.received.load(Relaxed) == before {
            self.recheck.notify_one();
        }
        std::future::pending().await
    }

    /// Opens the WebSocket, trying again for a while when Kild can't be
    /// reached: a laptop waking up, Kild restarting. Or after `spare` made room
    /// for one more.
    async fn dial(&self, net: &Net, udp: bool, spare: impl Fn() -> bool) -> Result<(WebSocketStream<Stream>, bool), ()> {
        let end = Instant::now() + Settings::secs(self.settings.retry_for);
        let mut wait = FIRST_WAIT;
        loop {
            let token = match (self.token)() {
                Ok(t) => t,
                Err(f) => {
                    self.fault(f);
                    return Err(());
                }
            };
            let machine = token.as_ref().is_some_and(|t| t.machine);
            let f = match net.upgrade(token.as_ref(), udp).await {
                Ok(ws) => return Ok((ws, machine)),
                Err(f) => f,
            };
            let time = Instant::now() + wait < end;
            let again = time && matches!(f.kind, Kind::Retry | Kind::Target);
            let room = time && f.kind == Kind::Once && spare();
            if !room {
                self.fault(self.explain(f, machine));
            }
            if !again && !room {
                return Err(());
            }
            sleep(wait).await;
            wait = (wait * 2).min(MOST_WAIT);
        }
    }

    /// Adds what only this side knows: how to sign in, or that a machine
    /// token is in use, which signing in does not change.
    fn explain(&self, f: Fault, machine: bool) -> Fault {
        match f.kind {
            Kind::SignIn if machine => Fault::new(f.what, f.why, "Check KILD_TCP_TOKEN, or unset it to sign in as yourself.").kind(Kind::Stop),
            Kind::SignIn => sign_in(&self.address, &f.why),
            _ => f,
        }
    }

    /// Carries bytes both ways until both ended or one side is gone. Err is
    /// what a person should know; the local connection is reset unless the
    /// service's own end reached it.
    async fn splice(&self, ws: WebSocketStream<Stream>, mut local: TcpStream) -> Result<(), Fault> {
        /// The most that may be unconfirmed when a missing pong counts: with
        /// more, the service may be slow to read, which holds up pongs too,
        /// and TCP notices a dead path by itself.
        const UNPROVEN: u64 = 32 << 10;
        enum End {
            Closed(Option<CloseFrame>),
            Lost(String),
            LocalGone,
            Broken,
        }

        let (mut tx, mut rx) = ws.split();
        let (mut from, mut to) = local.split();
        let (sent, ping, done) = (AtomicU64::new(0), Notify::new(), AtomicBool::new(false));
        let mut ended = false;

        let up = async {
            loop {
                let mut m = Vec::with_capacity(1 + wire::CHUNK);
                m.push(wire::DATA);
                let send = tokio::select! {
                    r = from.read_buf(&mut m) => match r {
                        Ok(0) => {
                            let r = tx.send(Message::binary(vec![wire::END])).await;
                            done.store(true, Relaxed);
                            if r.is_err() { std::future::pending::<()>().await }
                            break;
                        }
                        Ok(n) => {
                            let r = tx.send(Message::binary(m)).await;
                            sent.fetch_add(n as u64, Relaxed);
                            self.sent.fetch_add(n as u64, Relaxed);
                            r
                        }
                        Err(_) => return End::LocalGone,
                    },
                    () = ping.notified() => tx.send(Message::Ping(sent.load(Relaxed).to_be_bytes().to_vec().into())).await,
                };
                if send.is_err() {
                    std::future::pending::<()>().await; // the reader finds out why
                }
            }
            loop {
                ping.notified().await;
                if tx.send(Message::Ping(sent.load(Relaxed).to_be_bytes().to_vec().into())).await.is_err() {
                    std::future::pending::<()>().await;
                }
            }
        };

        let every = Settings::secs(self.settings.ping_interval);
        let down = async {
            let mut tick = tokio::time::interval_at(Instant::now() + every, every);
            tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
            let (mut waiting, mut quiet, mut proven, mut spoke) = (false, true, 0, false);
            loop {
                let m = tokio::select! {
                    biased; // what arrived while a slow program held this up counts before the clock does
                    m = rx.next() => m,
                    _ = tick.tick() => {
                        if ended && done.load(Relaxed) {
                            return End::Closed(None); // both ended, and Kild's close got lost
                        }
                        if waiting && quiet && sent.load(Relaxed) - proven <= UNPROVEN {
                            return End::Lost(format!("Nothing came back for {} seconds.", every.as_secs()));
                        }
                        if !waiting {
                            waiting = true;
                            ping.notify_one();
                        }
                        quiet = true;
                        continue;
                    }
                };
                quiet = false;
                match m {
                    Some(Ok(Message::Binary(b))) => match wire::decode(&b) {
                        Some(wire::Frame::Data(p)) if !ended => {
                            if to.write_all(p).await.is_err() {
                                return End::LocalGone;
                            }
                            self.received.fetch_add(p.len() as u64, Relaxed);
                            if !std::mem::replace(&mut spoke, true) {
                                self.reached(true);
                            }
                        }
                        Some(wire::Frame::End) if !ended => {
                            ended = true;
                            // It has everything: a plain close from here on. Before the
                            // shutdown, as macOS refuses options once both ways are shut.
                            let _ = SockRef::from(AsRef::<TcpStream>::as_ref(&to)).set_linger(None);
                            let _ = to.shutdown().await;
                        }
                        _ => return End::Broken,
                    },
                    Some(Ok(Message::Pong(b))) => {
                        waiting = false;
                        proven = b.as_ref().try_into().map_or(proven, u64::from_be_bytes).min(sent.load(Relaxed));
                    }
                    Some(Ok(Message::Ping(_) | Message::Frame(_))) => {}
                    Some(Ok(Message::Text(_))) => return End::Broken,
                    Some(Ok(Message::Close(f))) => return End::Closed(f),
                    Some(Err(e)) => return End::Lost(format!("The system says: {e}.")),
                    None => return End::Lost("The other side hung up.".into()),
                }
            }
        };

        let end = tokio::select! { e = up => e, e = down => e };
        let farewell = match end {
            End::Closed(_) | End::Lost(_) => None,
            End::LocalGone => Some(CloseFrame { code: CloseCode::Normal, reason: "".into() }),
            End::Broken => Some(CloseFrame { code: CloseCode::Protocol, reason: "not a kild-tcp.v1 message".into() }),
        };
        drop(local);
        // A moment for the close to go through; the local side no longer waits.
        let _ = timeout(Duration::from_secs(1), async {
            if let Some(f) = farewell {
                let _ = tx.send(Message::Close(Some(f))).await;
            }
            if !matches!(end, End::Lost(_)) {
                while let Some(Ok(_)) = rx.next().await {}
            }
        })
        .await;
        match end {
            End::LocalGone => Ok(()),
            End::Closed(None) if ended => Ok(()),
            End::Lost(_) if ended => Ok(()),
            End::Closed(None) => Err(lost("The other side closed it without a word.")),
            End::Closed(Some(f)) => wire::closed(f.code.into(), &f.reason).map_or(Ok(()), Err),
            End::Lost(why) => Err(lost(&why)),
            End::Broken => Err(misunderstood()),
        }
    }
}

/// The pauses between two tries of one connection.
const FIRST_WAIT: Duration = Duration::from_millis(250);
const MOST_WAIT: Duration = Duration::from_secs(5);

/// How a WebSocket that carried datagrams ended.
enum Relayed {
    /// Another program needs its place.
    Left,
    /// It was quiet for long enough.
    Done,
    /// It broke, or Kild said to connect again.
    Again,
    Fault(Fault),
}

fn broken() -> Relayed {
    Relayed::Fault(misunderstood())
}

fn misunderstood() -> Fault {
    Fault::new("Kild sent something kild-tcp does not understand", "They speak different versions.", "Update kild-tcp.")
}

fn lost(why: &str) -> Fault {
    Fault::new("A connection to Kild was lost", why, "Connect again.").kind(Kind::Retry)
}

fn sign_in(address: &Address, why: &str) -> Fault {
    Fault::new("Sign in first", why, format!("Run: kild-tcp login {address}")).kind(Kind::SignIn)
}

/// Counts a connection for as long as it lives, however it ends.
struct Open<'a>(&'a watch::Sender<Status>);

impl<'a> Open<'a> {
    fn new(s: &'a watch::Sender<Status>) -> Self {
        s.send_modify(|s| s.open += 1);
        Open(s)
    }
}

impl Drop for Open<'_> {
    fn drop(&mut self) {
        self.0.send_modify(|s| s.open = s.open.saturating_sub(1));
    }
}

// ---- the port ----

enum Port {
    Tcp(TcpListener, Option<TcpListener>),
    Udp(Arc<UdpSocket>, Option<Arc<UdpSocket>>),
}

impl Port {
    fn open(ip: IpAddr, port: u16, udp: bool, room: usize) -> io::Result<Port> {
        if udp {
            let (a, b) = both(ip, port, |ip, port| bind_udp(ip, port, room).map(Arc::new), |s| s.local_addr())?;
            return Ok(Port::Udp(a, b));
        }
        let (a, b) = listen(ip, port)?;
        Ok(Port::Tcp(a, b))
    }

    fn at(&self) -> Option<SocketAddr> {
        match self {
            Port::Tcp(l, _) => l.local_addr().ok(),
            Port::Udp(s, _) => s.local_addr().ok(),
        }
    }
}

fn listen(ip: IpAddr, port: u16) -> io::Result<(TcpListener, Option<TcpListener>)> {
    both(ip, port, bind, TcpListener::local_addr)
}

/// Opens the port, for the default address also on ::1: `localhost` may
/// resolve there first, and someone else's program there would get the
/// connections, or nobody the datagrams.
fn both<L>(ip: IpAddr, port: u16, bind: impl Fn(IpAddr, u16) -> io::Result<L>, at: impl Fn(&L) -> io::Result<SocketAddr>) -> io::Result<(L, Option<L>)> {
    let first = bind(ip, port)?;
    if ip != Ipv4Addr::LOCALHOST {
        return Ok((first, None));
    }
    match bind(Ipv6Addr::LOCALHOST.into(), at(&first)?.port()) {
        Ok(l) => Ok((first, Some(l))),
        Err(e) if e.kind() == io::ErrorKind::AddrInUse && port != 0 => Err(e),
        Err(_) => Ok((first, None)), // no IPv6 here
    }
}

fn socket(ip: IpAddr, exclusive: bool, kind: Type) -> io::Result<Socket> {
    let s = Socket::new(if ip.is_ipv4() { Domain::IPV4 } else { Domain::IPV6 }, kind, None)?;
    if ip.is_ipv6() {
        s.set_only_v6(true)?;
    }
    // Unix: a port whose old connections still linger opens again at once. For
    // UDP it would let two programs share the port.
    #[cfg(unix)]
    if kind == Type::STREAM {
        s.set_reuse_address(true)?;
    }
    // Windows: there SO_REUSEADDR would let any program take the port over;
    // this is its opposite.
    #[cfg(windows)]
    s.set_exclusive_address(exclusive)?;
    let _ = exclusive;
    Ok(s)
}

fn bound(ip: IpAddr, port: u16, kind: Type) -> io::Result<Socket> {
    // Windows and macOS let 127.0.0.1:5432 open beside someone's
    // 0.0.0.0:5432 and would quietly take its local connections. Another
    // wildcard socket is refused there, which gives it away.
    if cfg!(any(windows, target_os = "macos")) && port != 0 && !ip.is_unspecified() {
        let any = if ip.is_ipv4() { IpAddr::V4(Ipv4Addr::UNSPECIFIED) } else { Ipv6Addr::UNSPECIFIED.into() };
        match socket(any, false, kind)?.bind(&SocketAddr::new(any, port).into()) {
            Err(e) if e.kind() == io::ErrorKind::AddrInUse => return Err(e),
            _ => {}
        }
    }
    let s = socket(ip, true, kind)?;
    s.bind(&SocketAddr::new(ip, port).into())?;
    s.set_nonblocking(true)?;
    Ok(s)
}

fn bind(ip: IpAddr, port: u16) -> io::Result<TcpListener> {
    let s = bound(ip, port, Type::STREAM)?;
    s.listen(1024)?;
    TcpListener::from_std(s.into())
}

fn bind_udp(ip: IpAddr, port: u16, room: usize) -> io::Result<UdpSocket> {
    let s = bound(ip, port, Type::DGRAM)?;
    // A burst waits here until it is read. macOS sends no datagram longer than its send buffer, 9216 bytes at first.
    // The system may allow less: then it is what it was.
    let _ = s.set_recv_buffer_size(room.max(2 * udp::MAX_DATAGRAM));
    let _ = s.set_send_buffer_size(2 * udp::MAX_DATAGRAM);
    UdpSocket::from_std(s.into())
}

/// A port nobody has now, of the system's choice.
pub fn any_port(ip: IpAddr, udp: bool) -> Option<u16> {
    if udp {
        return std::net::UdpSocket::bind((ip, 0)).ok()?.local_addr().ok().map(|a| a.port());
    }
    std::net::TcpListener::bind((ip, 0)).ok()?.local_addr().ok().map(|a| a.port())
}

/// What keeps a port from being opened now, if anything does. It has to be
/// called inside a tokio runtime.
pub fn port_problem(address: &Address, ip: IpAddr, port: u16, udp: bool) -> Option<Fault> {
    Port::open(ip, port, udp, 0).err().map(|e| port_fault(address, ip, port, udp, &e))
}

fn port_fault(address: &Address, ip: IpAddr, port: u16, udp: bool, e: &io::Error) -> Fault {
    // Only looked for to name it: which port to use is the person's choice.
    let free = (port.max(1023)..u16::MAX)
        .skip(1)
        .take(50)
        .find(|p| Port::open(ip, *p, udp, 0).is_ok())
        .or_else(|| any_port(ip, udp))
        .map_or("<another port>".into(), |p| p.to_string());
    let other = format!("kild-tcp {address} --port {free}");
    match e.kind() {
        io::ErrorKind::AddrInUse => Fault::new(
            format!("Port {port} is in use on this machine"),
            "Another program listens there: the same kind of server running locally, or another kild-tcp.",
            format!("Stop it, or open the address on another port: {other}"),
        ),
        io::ErrorKind::PermissionDenied if cfg!(unix) && port < 1024 => {
            Fault::new(format!("Port {port} needs root"), "Ports below 1024 are reserved on this system.", format!("Use a higher one: {other}"))
        }
        io::ErrorKind::PermissionDenied => Fault::new(
            format!("Port {port} is reserved"),
            "The system keeps it for itself. On Windows, Hyper-V and WSL reserve whole ranges.",
            format!("Use another one: {other}. See the ranges with: netsh interface ipv4 show excludedportrange protocol={}", if udp { "udp" } else { "tcp" }),
        ),
        io::ErrorKind::AddrNotAvailable => Fault::new(
            format!("{ip} is not an address of this machine"),
            "Only its own addresses can be listened on.",
            "Leave out --bind for this machine only, or use --bind 0.0.0.0 for every network it is on.",
        ),
        _ => Fault::new(format!("Port {port} can't be opened on {ip}"), format!("The system says: {e}."), format!("Try another one: {other}")),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn taken_ports() {
        let a = Address::parse("pg.example.com").unwrap();
        // Someone's server on every network, on this machine only, and on ::1 only.
        for at in ["0.0.0.0:0", "127.0.0.1:0", "[::1]:0"] {
            let Ok(other) = std::net::TcpListener::bind(at) else { continue }; // no IPv6 here
            let port = other.local_addr().unwrap().port();
            let e = listen(Ipv4Addr::LOCALHOST.into(), port).map(|_| ()).expect_err(at);
            assert_eq!(e.kind(), io::ErrorKind::AddrInUse, "{at}");
            let f = port_problem(&a, Ipv4Addr::LOCALHOST.into(), port, false).expect(at);
            assert!(f.what.contains(&port.to_string()) && f.fix.contains("--port ") && !f.fix.contains(&format!("--port {port}")), "{f}");
        }
    }

    #[tokio::test]
    async fn localhost_is_both() {
        let (v4, v6) = listen(Ipv4Addr::LOCALHOST.into(), 0).unwrap();
        if let Some(v6) = v6 {
            assert_eq!(v4.local_addr().unwrap().port(), v6.local_addr().unwrap().port());
        }
        assert!(listen("192.0.2.1".parse().unwrap(), 0).is_err());
        assert_eq!(port_problem(&Address::parse("pg.example.com").unwrap(), Ipv4Addr::LOCALHOST.into(), 0, false), None);
    }
}
