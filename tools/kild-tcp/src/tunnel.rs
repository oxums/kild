//! A port on this machine that leads to an address: a listener, and one
//! WebSocket for each connection it accepts. There is no connection to Kild
//! while nobody uses the port, so there is none to lose either; what is
//! retried is opening one.

use crate::address::Address;
use crate::net::{Info, Net, Stream, Up};
use crate::store::{Settings, Token};
use crate::{Fault, Kind, Service, wire};
use futures_util::{SinkExt, StreamExt};
use socket2::{Domain, SockRef, Socket, Type};
use std::io;
use std::net::{IpAddr, Ipv4Addr, Ipv6Addr, SocketAddr};
use std::path::PathBuf;
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering::Relaxed};
use std::time::Duration;
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::{TcpListener, TcpStream};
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
        let status = Status { state: State::Opening, local: None, service: None, open: 0, note: None };
        let shared = Arc::new(Shared {
            status: watch::Sender::new(status),
            sent: AtomicU64::new(0),
            received: AtomicU64::new(0),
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
                f = s.run(o.bind, o.port, o.ca, &mut open) => State::Failed(f),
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
    async fn run(self: &Arc<Self>, bind: IpAddr, port: u16, ca: Option<PathBuf>, open: &mut JoinSet<()>) -> Fault {
        let listeners = match listen(bind, port) {
            Ok(l) => l,
            Err(e) => return port_fault(&self.address, bind, port, &e),
        };
        self.status.send_modify(|s| s.local = listeners.0.local_addr().ok());
        let (address, settings) = (self.address.clone(), self.settings.clone());
        let net = match tokio::task::spawn_blocking(move || Net::new(&address, ca.as_deref(), &settings)).await {
            Ok(Ok(net)) => Arc::new(net),
            Ok(Err(f)) => return f,
            Err(e) => return Fault::new("kild-tcp could not start", format!("{e}."), "Report this as a bug in kild-tcp."),
        };
        tokio::select! {
            never = self.watch(&net) => match never {},
            never = self.serve(&net, &listeners.0, listeners.1.as_ref(), open) => match never {},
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

    /// Asks the address about itself: at the start, when asked to, and while
    /// it can't be reached or its service is down, until that is over. An
    /// older Kild does not say how the service is: then only a connection finds out.
    async fn watch(&self, net: &Net) -> std::convert::Infallible {
        let mut status = self.status.subscribe();
        let mut tells = false;
        let first = Settings::secs(self.settings.retry_first);
        let mut wait = first;
        let mut waited = false; // this look came by itself, some time after what went wrong
        loop {
            // A token that can't be read is said by known; the address answers without one.
            match net.info((self.token)().ok().flatten().as_ref()).await {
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
        let Ok((ws, machine)) = self.dial(net).await else { return };
        self.reached(false);
        // Nothing comes back: it may be waking up for this connection.
        let quiet = async {
            let before = self.received.load(Relaxed);
            sleep(Settings::secs(self.settings.retry_first)).await;
            if self.received.load(Relaxed) == before {
                self.recheck.notify_one();
            }
            std::future::pending::<std::convert::Infallible>().await
        };
        let end = tokio::select! {
            r = self.splice(ws, local) => r,
            never = quiet => match never {},
        };
        if let Err(f) = end {
            self.fault(self.explain(f, machine));
        }
    }

    /// Opens the WebSocket, trying again for a while when Kild can't be
    /// reached: a laptop waking up, Kild restarting.
    async fn dial(&self, net: &Net) -> Result<(WebSocketStream<Stream>, bool), ()> {
        let end = Instant::now() + Settings::secs(self.settings.retry_for);
        let mut wait = Duration::from_millis(250);
        loop {
            let token = match (self.token)() {
                Ok(t) => t,
                Err(f) => {
                    self.fault(f);
                    return Err(());
                }
            };
            let machine = token.as_ref().is_some_and(|t| t.machine);
            let f = match net.upgrade(token.as_ref()).await {
                Ok(ws) => return Ok((ws, machine)),
                Err(f) => f,
            };
            let again = matches!(f.kind, Kind::Retry | Kind::Target) && Instant::now() + wait < end;
            self.fault(self.explain(f, machine));
            if !again {
                return Err(());
            }
            sleep(wait).await;
            wait = (wait * 2).min(Duration::from_secs(5));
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
            End::Broken => Err(Fault::new("Kild sent something kild-tcp does not understand", "They speak different versions.", "Update kild-tcp.")),
        }
    }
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

/// Opens the port, for the default address also on ::1: `localhost` may
/// resolve there first, and someone else's program there would get the
/// connections.
fn listen(ip: IpAddr, port: u16) -> io::Result<(TcpListener, Option<TcpListener>)> {
    let first = bind(ip, port)?;
    if ip != Ipv4Addr::LOCALHOST {
        return Ok((first, None));
    }
    match bind(Ipv6Addr::LOCALHOST.into(), first.local_addr()?.port()) {
        Ok(l) => Ok((first, Some(l))),
        Err(e) if e.kind() == io::ErrorKind::AddrInUse && port != 0 => Err(e),
        Err(_) => Ok((first, None)), // no IPv6 here
    }
}

fn socket(ip: IpAddr, exclusive: bool) -> io::Result<Socket> {
    let s = Socket::new(if ip.is_ipv4() { Domain::IPV4 } else { Domain::IPV6 }, Type::STREAM, None)?;
    if ip.is_ipv6() {
        s.set_only_v6(true)?;
    }
    // Unix: a port whose old connections still linger opens again at once.
    #[cfg(unix)]
    s.set_reuse_address(true)?;
    // Windows: there SO_REUSEADDR would let any program take the port over;
    // this is its opposite.
    #[cfg(windows)]
    s.set_exclusive_address(exclusive)?;
    let _ = exclusive;
    Ok(s)
}

fn bind(ip: IpAddr, port: u16) -> io::Result<TcpListener> {
    // Windows and macOS let 127.0.0.1:5432 open beside someone's
    // 0.0.0.0:5432 and would quietly take its local connections. Another
    // wildcard socket is refused there, which gives it away.
    if cfg!(any(windows, target_os = "macos")) && port != 0 && !ip.is_unspecified() {
        let any = if ip.is_ipv4() { IpAddr::V4(Ipv4Addr::UNSPECIFIED) } else { Ipv6Addr::UNSPECIFIED.into() };
        match socket(any, false)?.bind(&SocketAddr::new(any, port).into()) {
            Err(e) if e.kind() == io::ErrorKind::AddrInUse => return Err(e),
            _ => {}
        }
    }
    let s = socket(ip, true)?;
    s.bind(&SocketAddr::new(ip, port).into())?;
    s.listen(1024)?;
    s.set_nonblocking(true)?;
    TcpListener::from_std(s.into())
}

/// A port nobody has now, of the system's choice.
pub fn any_port(ip: IpAddr) -> Option<u16> {
    std::net::TcpListener::bind((ip, 0)).ok()?.local_addr().ok().map(|a| a.port())
}

/// What keeps a port from being opened now, if anything does. It has to be
/// called inside a tokio runtime.
pub fn port_problem(address: &Address, ip: IpAddr, port: u16) -> Option<Fault> {
    listen(ip, port).err().map(|e| port_fault(address, ip, port, &e))
}

fn port_fault(address: &Address, ip: IpAddr, port: u16, e: &io::Error) -> Fault {
    // Only looked for to name it: which port to use is the person's choice.
    let free = (port.max(1023)..u16::MAX)
        .skip(1)
        .take(50)
        .find(|p| listen(ip, *p).is_ok())
        .or_else(|| any_port(ip))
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
            format!("Use another one: {other}. See the ranges with: netsh interface ipv4 show excludedportrange protocol=tcp"),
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
            let f = port_problem(&a, Ipv4Addr::LOCALHOST.into(), port).expect(at);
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
        assert_eq!(port_problem(&Address::parse("pg.example.com").unwrap(), Ipv4Addr::LOCALHOST.into(), 0), None);
    }
}
