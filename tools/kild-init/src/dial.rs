//! Port forwarding: a TCP connection from inside the VM.

use std::fs;
use std::io::{ErrorKind, Write};
use std::net::{IpAddr, Shutdown, SocketAddr, TcpStream, ToSocketAddrs};
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering::SeqCst};
use std::thread;
use std::time::{Duration, Instant};

use crate::conn::Conn;
use crate::fail::{Fail, Res, Why, text};
use crate::files::Tree;
use crate::proto::{Dial, End, ToGuest, from_guest::Msg, to_guest::Msg as To};
use crate::rules::is_metadata;
use crate::vm::Vm;

/// When the host gives no timeout.
const DEFAULT_TIMEOUT: Duration = Duration::from_secs(10);

pub fn dial(vm: &Vm, conn: &Arc<Conn>, version: u32, d: &Dial) -> Res<()> {
    vm.running()?;
    let port =
        u16::try_from(d.port).ok().filter(|p| *p != 0).ok_or_else(|| Fail::invalid("a dial needs a port (1-65535)"))?;
    let timeout = if d.timeout_ms == 0 { DEFAULT_TIMEOUT } else { Duration::from_millis(d.timeout_ms.into()) };
    let tcp = connect(vm, &d.host, port, timeout)?;
    if conn.send(Vm::opened(version)).is_err() {
        return Ok(());
    }
    relay(conn, &tcp).why("forward the connection")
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

fn write(mut tcp: &TcpStream, data: &[u8]) -> bool {
    tcp.write_all(data).is_ok()
}

/// Data both ways, each with its own end, until both ended or one side is gone.
fn relay(conn: &Conn, tcp: &TcpStream) -> std::io::Result<()> {
    let (in_ended, out_ended) = (AtomicBool::new(false), AtomicBool::new(false));
    thread::scope(|s| {
        let from_workload = || {
            let fine = conn.pump(tcp, Msg::Data).is_ok() && conn.send(End {}).is_ok();
            out_ended.store(true, SeqCst);
            // The other direction is over too, or this one broke: wake the reader below.
            if !fine || in_ended.load(SeqCst) {
                conn.hang_up();
            }
        };
        if let Err(e) = thread::Builder::new().spawn_scoped(s, from_workload) {
            conn.hang_up();
            return Err(e);
        }
        while let Ok(m) = conn.receive::<ToGuest>() {
            match m.msg {
                Some(To::Data(d)) if write(tcp, &d) => {}
                Some(To::End(_)) => {
                    let _ = tcp.shutdown(Shutdown::Write);
                    in_ended.store(true, SeqCst);
                    if out_ended.load(SeqCst) {
                        break;
                    }
                }
                _ => break,
            }
        }
        let _ = tcp.shutdown(Shutdown::Both); // which ends the thread above
        Ok(())
    })
}
