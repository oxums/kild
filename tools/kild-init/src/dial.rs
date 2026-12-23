//! Port forwarding: a TCP connection from inside the VM.

use std::fs::{self, File};
use std::io::{ErrorKind, Write};
use std::net::{IpAddr, Ipv4Addr, SocketAddr, TcpListener, TcpStream, ToSocketAddrs};
use std::os::fd::{AsFd, OwnedFd};
use std::os::unix::net::UnixStream;
use std::path::PathBuf;
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering::SeqCst};
use std::thread;
use std::time::{Duration, Instant};

use crate::conn::{Conn, STILL_THERE};
use crate::fail::{Fail, Res, Why, text};
use crate::files::Tree;
use crate::paths;
use crate::proto::{Dial, End, ToGuest, from_guest::Msg, to_guest::Msg as To};
use crate::rules::is_metadata;
use crate::sys::{self, GONE};
use crate::vm::Vm;

/// When the host gives no timeout.
const DEFAULT_TIMEOUT: Duration = Duration::from_secs(10);

pub fn dial(vm: &Vm, conn: &Arc<Conn>, version: u32, d: &Dial) -> Res<()> {
    let run = vm.running()?;
    if d.host.starts_with('/') {
        let socket = unix(vm, run.pid, &d.host)?;
        if conn.send(Vm::opened(version)).is_err() {
            return Ok(());
        }
        return relay(conn, &socket).why("forward the connection");
    }
    let port =
        u16::try_from(d.port).ok().filter(|p| *p != 0).ok_or_else(|| Fail::invalid("a dial needs a port (1-65535)"))?;
    let timeout = if d.timeout_ms == 0 { DEFAULT_TIMEOUT } else { Duration::from_millis(d.timeout_ms.into()) };
    let tcp = if d.listen {
        match accept(vm, conn, port)? {
            Some(c) => c,
            None => return Ok(()), // the host does not wait any more
        }
    } else {
        connect(vm, &d.host, port, timeout)?
    };
    if conn.send(Vm::opened(version)).is_err() {
        return Ok(());
    }
    relay(conn, &OwnedFd::from(tcp).into()).why("forward the connection")
}

/// Connects to a unix socket at a path of the workload's.
fn unix(vm: &Vm, pid: i32, path: &str) -> Res<File> {
    let root = vm.plain.clone().unwrap_or_else(|| PathBuf::from(format!("/proc/{pid}/root")));
    let at = |p: &str| root.join(p.trim_start_matches('/'));
    let p = paths::resolve(path, false, |p| {
        let m = fs::symlink_metadata(at(p))?;
        Ok(if m.is_symlink() { Some(fs::read_link(at(p))?.to_string_lossy().into_owned()) } else { None })
    })?;
    UnixStream::connect(at(&p)).map(|s| OwnedFd::from(s).into()).map_err(|e| {
        Fail::unavailable(format!("nothing answers on {path} inside the workload ({}). Is it running?", text(&e)))
    })
}

/// Waits for a connection from inside the VM to 127.0.0.1:port. Several may wait: each gets one.
fn accept(vm: &Vm, conn: &Conn, port: u16) -> Res<Option<TcpStream>> {
    let listener = {
        let mut all = sys::lock(&vm.listeners);
        match all.get(&port) {
            Some(l) => Arc::clone(l),
            None => {
                let l = TcpListener::bind((Ipv4Addr::LOCALHOST, port))
                    .and_then(|l| l.set_nonblocking(true).map(|()| Arc::new(l)))
                    .why(format!("listen on 127.0.0.1:{port} in the VM"))?;
                all.insert(port, Arc::clone(&l));
                l
            }
        }
    };
    loop {
        let watch = [(Some(listener.as_fd()), libc::POLLIN), (Some(conn.file().as_fd()), libc::POLLRDHUP)];
        let [_, host] = sys::poll(watch, -1).why("wait for a connection")?;
        if host & GONE != 0 {
            return Ok(None);
        }
        match listener.accept() {
            Ok((c, _)) => return Ok(Some(c)),
            // Another one that waited was faster, or the client left again.
            Err(e)
                if matches!(
                    e.kind(),
                    ErrorKind::WouldBlock | ErrorKind::ConnectionAborted | ErrorKind::Interrupted
                ) => {}
            Err(e) => return Err(Fail::io(&e, format!("accept a connection on 127.0.0.1:{port} in the VM"))),
        }
    }
}

fn connect(vm: &Vm, host: &str, port: u16, timeout: Duration) -> Res<TcpStream> {
    let end = Instant::now() + timeout;
    let shown = if host.is_empty() || host == "localhost" { "127.0.0.1" } else { host };
    let addresses = match host.parse::<IpAddr>() {
        Ok(ip) => vec![ip],
        Err(_) if shown != host => vec![[127, 0, 0, 1].into(), "::1".parse().unwrap_or(IpAddr::from([127, 0, 0, 1]))],
        Err(_) => lookup(vm, host, timeout)?,
    };
    let mut last = std::io::Error::from(ErrorKind::TimedOut);
    for ip in addresses {
        if is_metadata(ip) {
            return Err(Fail::denied(format!(
                "{host} resolves to the cloud metadata address, which is never forwarded"
            )));
        }
        let left = end.saturating_duration_since(Instant::now());
        if left.is_zero() {
            break;
        }
        match TcpStream::connect_timeout(&SocketAddr::new(ip, port), left) {
            Ok(c) => return Ok(c),
            Err(e) => last = e,
        }
    }
    Err(Fail::unavailable(format!(
        "nothing answers on {shown}:{port} inside the workload ({}). Is the app listening on that port and address?",
        text(&last)
    )))
}

/// Resolves a name with the workload's own resolver.
fn lookup(vm: &Vm, host: &str, timeout: Duration) -> Res<Vec<IpAddr>> {
    let mut server = String::new();
    if vm.plain.is_none() {
        let conf = Tree::open(vm)?.read_small("/etc/resolv.conf", 64 << 10).unwrap_or_default();
        let conf = String::from_utf8_lossy(&conf);
        let first = conf.lines().find_map(|l| {
            let mut f = l.split_whitespace();
            f.next().filter(|k| *k == "nameserver").and(f.next()).filter(|ip| ip.parse::<IpAddr>().is_ok())
        });
        server = first
            .ok_or_else(|| {
                Fail::precondition(format!(
                    "the workload has no nameserver in /etc/resolv.conf to resolve {host}; forward to an IP address instead"
                ))
            })?
            .to_owned();
        // The C library reads kild-init's own /etc/resolv.conf: it becomes the workload's. A rename, because
        // another dial may be reading it.
        let seconds = timeout.as_secs().clamp(1, 60);
        let new = format!("/etc/resolv.conf.{:?}", thread::current().id());
        fs::write(&new, format!("{conf}\noptions timeout:{seconds}\n"))
            .and_then(|()| fs::rename(&new, "/etc/resolv.conf"))
            .why("prepare the lookup of a name")?;
    }
    let found = (host, 0).to_socket_addrs().map(|a| a.map(|a| a.ip()).collect::<Vec<_>>());
    match found {
        Ok(ips) if !ips.is_empty() => Ok(ips),
        r => Err(Fail::not_found(format!(
            "{host} does not resolve inside the workload (nameserver {server}): {}. Use the service's .internal name or an IP",
            r.err().map_or("no address".to_owned(), |e| text(&e))
        ))),
    }
}

/// Writes to an app that may not read, without missing that the client left. False: one of them is gone.
fn write(conn: &Conn, mut to: &File, mut data: &[u8]) -> bool {
    while !data.is_empty() {
        match to.write(data) {
            Ok(n) => data = &data[n..],
            Err(e) if e.kind() == ErrorKind::Interrupted => {}
            // The write timeout: the app took nothing.
            Err(e) if e.kind() == ErrorKind::WouldBlock => {
                if conn.probe(Msg::Data(Vec::new())).is_err() {
                    return false;
                }
            }
            Err(_) => return false,
        }
    }
    true
}

/// Data both ways, each with its own end, until the host hangs up or one side breaks. The host does once it has
/// read the workload's end, and has everything then.
fn relay(conn: &Conn, tcp: &File) -> std::io::Result<()> {
    sys::socket_timeout(tcp, libc::SO_SNDTIMEO, STILL_THERE);
    let (in_ended, out_ended) = (AtomicBool::new(false), AtomicBool::new(false));
    let end = |this: &AtomicBool, other: &AtomicBool| {
        this.store(true, SeqCst);
        if other.load(SeqCst) {
            conn.finish();
        }
    };
    thread::scope(|s| {
        let from_workload = || {
            if conn.pump(tcp, Msg::Data).is_ok() && conn.send(End {}).is_ok() {
                end(&out_ended, &in_ended);
            } else {
                conn.hang_up(); // which wakes the reader below
            }
        };
        if let Err(e) = thread::Builder::new().spawn_scoped(s, from_workload) {
            conn.hang_up();
            return Err(e);
        }
        let mut reads = true; // an app that does not any more may still have answered: that goes its way
        while let Ok(m) = conn.receive::<ToGuest>() {
            match m.msg {
                Some(To::Data(d)) => reads = reads && write(conn, tcp, &d),
                Some(To::End(_)) => {
                    sys::shutdown(tcp, libc::SHUT_WR);
                    end(&in_ended, &out_ended);
                }
                _ => break,
            }
        }
        sys::shutdown(tcp, libc::SHUT_RDWR); // which ends the thread above
        Ok(())
    })
}
