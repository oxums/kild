//! The VM's network over rtnetlink: the image may have no `ip`, and kild-init runs no programs.

use std::net::{IpAddr, Ipv4Addr, Ipv6Addr};

use crate::fail::{Fail, Res};
use crate::proto::Route;

const RTM_NEWADDR: u16 = 20;
const RTM_NEWROUTE: u16 = 24;
const RTM_NEWLINK: u16 = 16;
const RTM_DELADDR: u16 = 21;
const SOCK_DIAG_BY_FAMILY: u16 = 20;
const SOCK_DESTROY: u16 = 21;
const NLM_F_REQUEST_ACK: u16 = 1 | 4;
const NLM_F_CREATE_EXCL: u16 = 0x400 | 0x200;

/// "10.89.0.2/24" as an address and its prefix length.
pub fn prefix(s: &str) -> Res<(IpAddr, u8)> {
    let parsed = s.split_once('/').and_then(|(ip, len)| Some((ip.parse::<IpAddr>().ok()?, len.parse::<u8>().ok()?)));
    parsed
        .filter(|(ip, len)| *len <= if ip.is_ipv4() { 32 } else { 128 })
        .ok_or_else(|| Fail::invalid(format!("{s:?} is not an address with a prefix length, like 10.89.0.2/24")))
}

/// The network part of an address.
pub fn network(ip: IpAddr, len: u8) -> IpAddr {
    match ip {
        IpAddr::V4(ip) => {
            Ipv4Addr::from_bits(ip.to_bits() & u32::MAX.checked_shl(32 - u32::from(len)).unwrap_or(0)).into()
        }
        IpAddr::V6(ip) => {
            Ipv6Addr::from_bits(ip.to_bits() & u128::MAX.checked_shl(128 - u32::from(len)).unwrap_or(0)).into()
        }
    }
}

/// The file of a sysctl. Only the network's: everything else belongs to the VM and not to the workload.
pub fn sysctl(key: &str) -> Res<String> {
    let fine = |c: char| c.is_ascii_alphanumeric() || "._-/".contains(c);
    let bad =
        !key.chars().all(fine) || key.contains("..") || key.contains("./") || key.contains("/.") || key.contains("//");
    if !key.starts_with("net.") || bad || key.ends_with(['.', '/']) {
        return Err(Fail::invalid(format!(
            "the sysctl {key:?} is refused: only names under net. can be set for a workload"
        )));
    }
    // As sysctl(8): in a name written with dots, a slash stands for a dot (an interface's name can have one).
    let path: String = key
        .chars()
        .map(|c| {
            if c == '.' {
                '/'
            } else if c == '/' {
                '.'
            } else {
                c
            }
        })
        .collect();
    Ok(format!("/proc/sys/{path}"))
}

fn octets(ip: IpAddr) -> Vec<u8> {
    match ip {
        IpAddr::V4(ip) => ip.octets().to_vec(),
        IpAddr::V6(ip) => ip.octets().to_vec(),
    }
}

fn family(v6: bool) -> u8 {
    if v6 { 10 } else { 2 }
}

fn message(kind: u16, flags: u16, body: &[u8], attributes: &[(u16, Vec<u8>)]) -> Vec<u8> {
    let mut m = vec![0; 16];
    m.extend_from_slice(body);
    for (kind, data) in attributes {
        let len = u16::try_from(4 + data.len()).unwrap_or(u16::MAX);
        m.extend_from_slice(&len.to_ne_bytes());
        m.extend_from_slice(&kind.to_ne_bytes());
        m.extend_from_slice(data);
        m.resize(m.len().next_multiple_of(4), 0);
    }
    let len = u32::try_from(m.len()).unwrap_or(u32::MAX);
    m[..4].copy_from_slice(&len.to_ne_bytes());
    m[4..6].copy_from_slice(&kind.to_ne_bytes());
    m[6..8].copy_from_slice(&(NLM_F_REQUEST_ACK | flags).to_ne_bytes());
    m
}

/// Turns an interface on, with an MTU when it is not 0.
pub fn link_up(index: u32, mtu: u32) -> Vec<u8> {
    let up = 1u32.to_ne_bytes();
    let body = [&[0; 4], &index.to_ne_bytes()[..], &up, &up].concat();
    let mtu = (mtu != 0).then(|| (4, mtu.to_ne_bytes().to_vec()));
    message(RTM_NEWLINK, 0, &body, mtu.as_slice())
}

/// Turns an interface off.
pub fn link_down(index: u32) -> Vec<u8> {
    message(RTM_NEWLINK, 0, &[&[0; 4], &index.to_ne_bytes()[..], &[0; 4], &1u32.to_ne_bytes()].concat(), &[])
}

/// Gives an interface that is off another hardware address.
pub fn link_mac(index: u32, mac: &str) -> Res<Vec<u8>> {
    let bytes: Option<Vec<u8>> = mac.split(':').map(|b| u8::from_str_radix(b, 16).ok()).collect();
    let bytes = bytes.filter(|b| b.len() == 6).ok_or_else(|| Fail::invalid(format!("{mac:?} is not a MAC address")))?;
    Ok(message(RTM_NEWLINK, 0, &[&[0; 4], &index.to_ne_bytes()[..], &[0; 8]].concat(), &[(1, bytes)]))
}

/// Takes an address from an interface.
pub fn no_address(index: u32, (ip, len): (IpAddr, u8)) -> Vec<u8> {
    message(
        RTM_DELADDR,
        0,
        &[&[family(ip.is_ipv6()), len, 0, 0], &index.to_ne_bytes()[..]].concat(),
        &[(2, octets(ip))],
    )
}

/// Asks for every TCP connection of a family (sock_diag(7), inet_diag_req_v2).
pub fn list_connections(v6: bool) -> Vec<u8> {
    const DUMP: u16 = 0x300;
    const TCP: u8 = 6;
    const LISTEN: u32 = 1 << 10;
    const CLOSED: u32 = 1 << 7;
    let states = 0x1ffe & !LISTEN & !CLOSED;
    let body = [&[family(v6), TCP, 0, 0], &u32::to_ne_bytes(states)[..], &[0; 48]].concat();
    message(SOCK_DIAG_BY_FAMILY, DUMP, &body, &[])
}

/// The connections in one answer that leave the machine, each as the request that ends it, and whether the list
/// goes on. What talks to itself over the loopback is whole in a snapshot: it stays.
pub fn to_end(answer: &[u8]) -> (Vec<Vec<u8>>, bool) {
    let u32_at = |b: &[u8], i: usize| b.get(i..i + 4).and_then(|b| b.try_into().ok()).map_or(0, u32::from_ne_bytes);
    let loopback = |v6: bool, b: &[u8]| match <[u8; 16]>::try_from(b) {
        Ok(b) if v6 => {
            let ip = Ipv6Addr::from(b);
            ip.is_loopback() || ip.to_ipv4_mapped().is_some_and(|ip| ip.is_loopback())
        }
        _ => b.first() == Some(&127),
    };
    let (mut out, mut rest) = (Vec::new(), answer);
    while rest.len() >= 16 {
        let (len, kind) = (u32_at(rest, 0) as usize, u16::from_ne_bytes([rest[4], rest[5]]));
        if kind != SOCK_DIAG_BY_FAMILY || len < 16 || len > rest.len() {
            return (out, false); // the end of the list, or an error
        }
        // inet_diag_msg: family, state, timer, retransmits, then who it is: ports, both addresses, interface, cookie.
        if let Some(m) = rest[16..len].get(..52) {
            let (v6, id) = (m[0] == family(true), &m[4..52]);
            if !loopback(v6, &id[4..20]) && !loopback(v6, &id[20..36]) {
                let body = [&[m[0], 6, 0, 0], &[0xff; 4][..], id].concat();
                out.push(message(SOCK_DESTROY, 0, &body, &[]));
            }
        }
        rest = rest.get(len.next_multiple_of(4)..).unwrap_or_default();
    }
    (out, true)
}

pub fn address(index: u32, (ip, len): (IpAddr, u8)) -> Vec<u8> {
    const NODAD: u8 = 2;
    let v6 = ip.is_ipv6();
    let body = [&[family(v6), len, if v6 { NODAD } else { 0 }, 0], &index.to_ne_bytes()[..]].concat();
    let mut attributes = vec![(2, octets(ip)), (1, octets(ip))]; // IFA_LOCAL, IFA_ADDRESS
    if let IpAddr::V4(v4) = ip
        && len < 31
    {
        attributes.push((4, (v4 | Ipv4Addr::from_bits(u32::MAX >> len)).octets().to_vec())); // IFA_BROADCAST
    }
    message(RTM_NEWADDR, NLM_F_CREATE_EXCL, &body, &attributes)
}

/// A route. A gateway outside every subnet of the interface is reached on the link itself.
pub fn route(index: u32, r: &Route, addresses: &[(IpAddr, u8)]) -> Res<Vec<u8>> {
    const ONLINK: u32 = 4;
    let (to, len) = match r.to.as_str() {
        "" | "default" if r.v6 => (Ipv6Addr::UNSPECIFIED.into(), 0),
        "" | "default" => (Ipv4Addr::UNSPECIFIED.into(), 0),
        to if to.contains('/') => prefix(to)?,
        to => {
            let ip: IpAddr =
                to.parse().map_err(|_| Fail::invalid(format!("{to:?} is not \"default\", an address or a prefix")))?;
            (ip, if ip.is_ipv4() { 32 } else { 128 })
        }
    };
    let mut attributes = vec![(4, index.to_ne_bytes().to_vec())]; // RTA_OIF
    if len > 0 {
        attributes.push((1, octets(network(to, len)))); // RTA_DST
    }
    let mut flags = 0;
    if !r.via.is_empty() {
        let via: IpAddr = r.via.parse().ok().filter(|v: &IpAddr| v.is_ipv6() == to.is_ipv6()).ok_or_else(|| {
            Fail::invalid(format!(
                "the gateway {:?} of the route to {:?} is not an address of the same family",
                r.via, r.to
            ))
        })?;
        attributes.push((5, octets(via))); // RTA_GATEWAY
        if !addresses.iter().any(|(ip, len)| ip.is_ipv6() == via.is_ipv6() && network(*ip, *len) == network(via, *len))
        {
            flags = ONLINK;
        }
    }
    // Table main, protocol static, scope link for what is on the link (IPv4 only knows it), unicast.
    let scope = if r.via.is_empty() && to.is_ipv4() { 253 } else { 0 };
    let body = [&[family(to.is_ipv6()), len, 0, 0, 254, 4, scope, 1], &u32::to_ne_bytes(flags)[..]].concat();
    Ok(message(RTM_NEWROUTE, NLM_F_CREATE_EXCL, &body, &attributes))
}

#[cfg(target_os = "linux")]
pub use linux::{configure, detach, end_connections, loopback};

#[cfg(target_os = "linux")]
mod linux {
    use std::fs::{self, File};
    use std::io::{self, Read, Write};

    use super::{address, link_down, link_mac, link_up, list_connections, no_address, prefix, route, to_end};
    use crate::fail::{Fail, Res, Why};
    use crate::proto::Network;
    use crate::sys;

    struct Netlink(File);

    impl Netlink {
        fn open() -> Res<Self> {
            sys::netlink(libc::NETLINK_ROUTE).map(Self).why("open a netlink socket")
        }

        /// Sends one request and reads its answer. What exists already is fine.
        fn ask(&mut self, request: &[u8]) -> io::Result<()> {
            self.0.write_all(request)?;
            let mut buf = [0; 8192];
            let n = self.0.read(&mut buf)?;
            // nlmsghdr (type 2 is an error or, with 0, the acknowledgement), then the errno, negative.
            let code = buf[..n].get(16..20).and_then(|b| b.try_into().ok()).map(i32::from_ne_bytes);
            match (buf[4], code) {
                (2, Some(0)) => Ok(()),
                (2, Some(e)) if e == -libc::EEXIST => Ok(()),
                (2, Some(e)) => Err(io::Error::from_raw_os_error(-e)),
                _ => Err(io::Error::other("an answer that is not understood")),
            }
        }
    }

    pub fn loopback() -> Res<()> {
        Netlink::open()?.ask(&link_up(1, 0)).why("turn the loopback interface on")
    }

    fn by_mac(mac: &str) -> Res<u32> {
        let read = |p: std::path::PathBuf| fs::read_to_string(p).unwrap_or_default().trim().to_owned();
        for e in fs::read_dir("/sys/class/net").why("list the network interfaces")?.flatten() {
            if read(e.path().join("address")).eq_ignore_ascii_case(mac)
                && let Ok(index) = read(e.path().join("ifindex")).parse()
            {
                return Ok(index);
            }
        }
        Err(Fail::precondition(format!(
            "the VM has no network interface with the address {mac}: the node's microVM component did not add it"
        )))
    }

    /// Turns the interface off and takes its addresses: configure gives it the ones of whoever this VM is then.
    pub fn detach(n: &Network) -> Res<()> {
        let index = by_mac(&n.mac)?;
        let mut nl = Netlink::open()?;
        nl.ask(&link_down(index)).why("turn the network interface off")?;
        for a in &n.addresses {
            match nl.ask(&no_address(index, prefix(a)?)) {
                Err(e) if e.raw_os_error() == Some(libc::EADDRNOTAVAIL) => {} // IPv6 ones went with the link
                r => r.why(format!("remove the address {a}"))?,
            }
        }
        Ok(())
    }

    /// Ends every TCP connection that leaves the machine: its other side is gone, or belongs to another copy of
    /// this VM. The programs learn of it at once and not after minutes of silence.
    pub fn end_connections() -> Res<()> {
        let open = || sys::netlink(libc::NETLINK_SOCK_DIAG).map(Netlink).why("open a netlink socket");
        for v6 in [false, true] {
            let (mut nl, mut found) = (open()?, Vec::new());
            nl.0.write_all(&list_connections(v6)).why("list the connections")?;
            let mut buf = vec![0; 32 << 10];
            loop {
                let n = nl.0.read(&mut buf).why("list the connections")?;
                let (some, more) = to_end(&buf[..n]);
                found.extend(some);
                if !more {
                    break;
                }
            }
            let mut nl = open()?;
            for c in found {
                match nl.ask(&c) {
                    Err(e) if e.raw_os_error() == Some(libc::ENOENT) => {} // it ended by itself
                    r => r.why("end a connection")?,
                }
            }
        }
        Ok(())
    }

    /// `was` is the hardware address the interface has now; it gets the network's own.
    pub fn configure(n: &Network, was: &str) -> Res<()> {
        let index = by_mac(was)?;
        let addresses = n.addresses.iter().map(|a| prefix(a)).collect::<Res<Vec<_>>>()?;
        let mut nl = Netlink::open()?;
        if !was.eq_ignore_ascii_case(&n.mac) {
            nl.ask(&link_mac(index, &n.mac)?).why("give the network interface its new address")?;
        }
        nl.ask(&link_up(index, n.mtu)).why(format!("turn the network interface on (MTU {})", n.mtu))?;
        for (a, text) in addresses.iter().zip(&n.addresses) {
            nl.ask(&address(index, *a)).why(format!("add the address {text}"))?;
        }
        for r in &n.routes {
            nl.ask(&route(index, r, &addresses)?).why(format!("add the route to {:?} via {:?}", r.to, r.via))?;
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn prefixes() {
        assert_eq!(prefix("10.89.0.2/24").unwrap(), ("10.89.0.2".parse().unwrap(), 24));
        for bad in ["10.0.0.1", "10.0.0.1/33", "fd00::1/129", "x/8", ""] {
            assert_eq!(prefix(bad).unwrap_err().code, 3, "{bad}");
        }
        let net = |s: &str| {
            let (ip, len) = prefix(s).unwrap();
            network(ip, len).to_string()
        };
        assert_eq!([net("10.89.3.2/24"), net("10.1.2.3/0"), net("10.1.2.3/32")], ["10.89.3.0", "0.0.0.0", "10.1.2.3"]);
        assert_eq!([net("fd00:1::5/64"), net("fd00::5/0"), net("fd00::5/128")], ["fd00:1::", "::", "fd00::5"]);
    }

    #[test]
    fn sysctls() {
        assert_eq!(
            sysctl("net.ipv4.ip_unprivileged_port_start").unwrap(),
            "/proc/sys/net/ipv4/ip_unprivileged_port_start"
        );
        assert_eq!(sysctl("net.ipv4.conf.eth0/100.forwarding").unwrap(), "/proc/sys/net/ipv4/conf/eth0.100/forwarding");
        for bad in [
            "kernel.core_pattern",
            "net",
            "net.",
            "net.//kernel",
            "net...x",
            "net.a/../../b",
            "net.x y",
            "vm.net.x",
            "",
        ] {
            assert_eq!(sysctl(bad).unwrap_err().code, 3, "{bad}");
        }
    }

    #[test]
    fn messages() {
        let m = link_up(2, 1450);
        assert_eq!(m.len(), 16 + 16 + 8);
        assert_eq!(m[..4], 40u32.to_ne_bytes());
        assert_eq!(m[20..24], 2u32.to_ne_bytes());
        assert_eq!(m[36..40], 1450u32.to_ne_bytes());
        assert_eq!(link_up(1, 0).len(), 32);

        let a = address(2, prefix("10.89.0.2/24").unwrap());
        assert_eq!(a[16..20], [2, 24, 0, 0]);
        assert!(a.ends_with(&[10, 89, 0, 255]));
        assert_eq!(address(2, prefix("fd00::2/64").unwrap())[16..20], [10, 64, 2, 0]); // nodad
    }

    #[test]
    fn connections() {
        let ask = list_connections(true);
        assert_eq!((ask.len(), ask[16], ask[17]), (72, 10, 6));
        let states = u32::from_ne_bytes(ask[20..24].try_into().unwrap());
        assert!(states & (1 << 1) != 0 && states & (1 << 10) == 0, "established ones, and none that listen");

        // An answer with one socket, as the kernel sends it.
        let socket = |family: u8, from: &[u8], to: &[u8]| {
            let mut id = [0; 48];
            id[..4].copy_from_slice(&[0x9c, 0x40, 0x01, 0xbb]);
            id[4..4 + from.len()].copy_from_slice(from);
            id[20..20 + to.len()].copy_from_slice(to);
            message(SOCK_DIAG_BY_FAMILY, 0, &[&[family, 1, 0, 0], &id[..], &[0; 20]].concat(), &[])
        };
        let mapped = |ip: [u8; 4]| Ipv4Addr::from(ip).to_ipv6_mapped().octets();
        let all = [
            socket(2, &[10, 89, 0, 2], &[1, 1, 1, 1]),
            socket(2, &[127, 0, 0, 1], &[127, 0, 0, 1]),
            socket(10, &Ipv6Addr::LOCALHOST.octets(), &Ipv6Addr::LOCALHOST.octets()),
            socket(10, &mapped([127, 0, 0, 1]), &mapped([127, 0, 0, 1])),
            socket(10, &mapped([10, 89, 0, 2]), &mapped([10, 0, 0, 9])),
        ]
        .concat();
        let (end, more) = to_end(&all);
        assert!(more && end.len() == 2);
        assert_eq!(end[0].len(), 72);
        assert_eq!(end[0][4..6], SOCK_DESTROY.to_ne_bytes());
        assert_eq!(end[0][24..28], [0x9c, 0x40, 0x01, 0xbb]);
        assert_eq!(end[0][28..32], [10, 89, 0, 2]);
        let done = message(3, 0, &[0; 4], &[]);
        assert_eq!(to_end(&done), (Vec::new(), false));
        assert_eq!(to_end(&[]).0.len(), 0);
    }

    #[test]
    fn another_machine() {
        let m = link_mac(2, "02:aa:00:0f:10:ff").unwrap();
        assert!(m.windows(6).any(|w| w == [2, 0xaa, 0, 0x0f, 0x10, 0xff]));
        for bad in ["", "02:aa", "02:aa:00:0f:10:zz"] {
            assert_eq!(link_mac(2, bad).unwrap_err().code, 3, "{bad}");
        }
        let down = link_down(2);
        assert_eq!((&down[24..28], &down[28..32]), (&[0; 4][..], &1u32.to_ne_bytes()[..]));
        assert!(no_address(2, prefix("10.89.0.2/24").unwrap()).ends_with(&[10, 89, 0, 2]));
    }

    #[test]
    fn routes() {
        let on = [prefix("10.89.0.2/24").unwrap(), prefix("fd00::2/64").unwrap()];
        let r = |to: &str, via: &str, v6| route(2, &Route { to: to.into(), via: via.into(), v6 }, &on);
        let flags = |m: Vec<u8>| u32::from_ne_bytes(m[24..28].try_into().unwrap());
        assert_eq!(flags(r("default", "10.89.0.1", false).unwrap()), 0);
        assert_eq!(flags(r("default", "10.1.1.1", false).unwrap()), 4);
        assert_eq!(flags(r("default", "fe80::1", true).unwrap()), 4);
        let link = r("10.7.7.9/16", "", false).unwrap();
        assert_eq!((link[17], link[22]), (16, 253));
        assert!(link.ends_with(&[10, 7, 0, 0]));
        assert_eq!(r("default", "10.0.0.1", true).unwrap_err().code, 3);
        assert_eq!(r("nowhere", "", false).unwrap_err().code, 3);
        assert_eq!(r("10.0.0.9", "", false).unwrap()[17], 32);
    }
}
