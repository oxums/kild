//! A TCP address as people paste it: `https://pg-7k2xq9ab.apps.example.com`,
//! the same without the scheme, or `https://kild.example.com/tcp/pg-7k2xq9ab`.

use crate::Fault;
use std::fmt;

#[derive(Clone, Debug, PartialEq, Eq, Hash)]
pub struct Address {
    pub secure: bool,
    /// Lower case, without the brackets of an IPv6 address.
    pub host: String,
    pub port: u16,
    /// "" on a host of its own, else "/tcp/<id>".
    pub base: String,
}

impl Address {
    pub fn parse(input: &str) -> Result<Address, Fault> {
        let bad = |why: &str| {
            Fault::new(
                format!("{:?} is not a TCP address", input.trim()),
                why,
                "Copy it from Kild: the service's Settings › Networking, HTTP address next to the TCP port. It looks like https://pg-7k2xq9ab.apps.example.com or https://kild.example.com/tcp/pg-7k2xq9ab.",
            )
        };
        let s = input.trim().trim_start_matches("kild-tcp ").trim();
        let (secure, rest) = match s.split_once("://") {
            Some((p, r)) if p.eq_ignore_ascii_case("https") || p.eq_ignore_ascii_case("wss") => (true, r),
            Some((p, r)) if p.eq_ignore_ascii_case("http") || p.eq_ignore_ascii_case("ws") => (false, r),
            Some(_) => return Err(bad("It has to start with https://.")),
            None => (true, s),
        };
        let (authority, path) = rest.split_once('/').map_or((rest, ""), |(a, p)| (a, p));
        if authority.is_empty() || path.contains(['?', '#']) || !rest.is_ascii() || rest.contains(|c: char| c.is_ascii_control() || " @\"'<>\\`".contains(c)) {
            return Err(bad("It has characters an address does not have."));
        }
        let (host, port) = split_port(authority, if secure { 443 } else { 80 }).ok_or_else(|| bad("Its port is not a number."))?;
        if host.is_empty() {
            return Err(bad("It has no host."));
        }
        let base = match path.trim_end_matches('/') {
            "" => String::new(),
            p if p.strip_prefix("tcp/").is_some_and(|id| !id.is_empty() && !id.contains('/')) => format!("/{p}"),
            _ => return Err(bad("After the host it can only have /tcp/ and a name.")),
        };
        Ok(Address { secure, host: host.to_ascii_lowercase(), port, base })
    }

    /// host[:port] as URLs and the Host header have it.
    pub fn authority(&self) -> String {
        let host = if self.host.contains(':') { format!("[{}]", self.host) } else { self.host.clone() };
        if self.port == if self.secure { 443 } else { 80 } { host } else { format!("{host}:{}", self.port) }
    }

    pub fn origin(&self) -> String {
        format!("{}://{}", if self.secure { "https" } else { "http" }, self.authority())
    }

    /// The short name in it: pg-7k2xq9ab.
    pub fn id(&self) -> &str {
        match self.base.rsplit_once('/') {
            Some((_, id)) => id,
            None => self.host.split('.').next().unwrap_or(&self.host),
        }
    }

    pub fn loopback(&self) -> bool {
        loopback(&self.host)
    }
}

impl fmt::Display for Address {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "{}{}", self.origin(), self.base)
    }
}

pub fn loopback(host: &str) -> bool {
    host == "localhost" || host.ends_with(".localhost") || host.parse::<std::net::IpAddr>().is_ok_and(|ip| ip.is_loopback())
}

/// Splits host:port, [v6]:port and either without a port.
pub fn split_port(authority: &str, default: u16) -> Option<(&str, u16)> {
    if let Some(rest) = authority.strip_prefix('[') {
        let (host, after) = rest.split_once(']')?;
        return match after.strip_prefix(':') {
            Some(p) => Some((host, p.parse().ok()?)),
            None if after.is_empty() => Some((host, default)),
            None => None,
        };
    }
    match authority.split_once(':') {
        Some((host, p)) => Some((host, p.parse().ok()?)),
        None => Some((authority, default)),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_what_people_paste() {
        for (given, url, id) in [
            ("https://PG-7k2x.apps.example.com/", "https://pg-7k2x.apps.example.com", "pg-7k2x"),
            ("  pg-7k2x.apps.example.com", "https://pg-7k2x.apps.example.com", "pg-7k2x"),
            ("kild-tcp https://kild.example.com/tcp/pg-7k2x", "https://kild.example.com/tcp/pg-7k2x", "pg-7k2x"),
            ("http://[::1]:4000/tcp/pg-7k2x/", "http://[::1]:4000/tcp/pg-7k2x", "pg-7k2x"),
            ("https://kild.example.com:8443/tcp/a", "https://kild.example.com:8443/tcp/a", "a"),
            ("wss://a.example.com:443", "https://a.example.com", "a"),
        ] {
            let a = Address::parse(given).unwrap();
            assert_eq!((a.to_string().as_str(), a.id()), (url, id));
            assert_eq!(Address::parse(url).unwrap(), a);
        }
        for bad in [
            "",
            "https://",
            "ftp://a.example.com",
            "https://a.example.com/x",
            "https://a.example.com/tcp/",
            "https://a.example.com/tcp/a/b",
            "https://u:p@a.example.com",
            "https://a.example.com/tcp/a?b=c",
            "https://a.example.com:x",
            "https://[::1",
            "a b.example.com",
            "https://a.example.com/tcp/a\r\nX: y",
        ] {
            assert!(Address::parse(bad).is_err(), "{bad:?}");
        }
        assert!(Address::parse("http://localhost:4000/tcp/a").unwrap().loopback());
        assert!(!Address::parse("http://127.example.com/tcp/a").unwrap().loopback());
    }
}
