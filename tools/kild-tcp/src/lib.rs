//! The parts of kild-tcp the command and the window share: the protocol
//! (`wire`), addresses, the way out through proxies and TLS (`net`), the
//! listener that carries connections (`tunnel`, and `udp` for what UDP needs
//! beside it), signing in and the saved
//! addresses (`store`). The protocol is written down in
//! docs/31-tcp-over-http-plan.md.

pub mod address;
pub mod net;
pub mod proxy;
pub mod signin;
pub mod store;
pub mod tunnel;
pub mod udp;
pub mod update;
pub mod wire;

use std::fmt;

/// Something that went wrong, said so a person can act on it: what happened,
/// why, and how to fix it.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Fault {
    pub what: String,
    pub why: String,
    pub fix: String,
    pub kind: Kind,
    /// For Kind::Target: what the service does, when Kild says it. None: an
    /// older Kild, or only a failed connection told so far.
    pub service: Option<Service>,
}

/// How the service behind an address is while it takes no connections
/// (state in the info document, core/tcphttp/state.go).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Service {
    /// Its process runs, nothing listens on its port yet.
    Starting,
    /// Nothing listens on its port, for longer than a start should take.
    Silent,
    /// Asleep, and what this address carries does not wake it (UDP).
    Asleep,
    Waking,
    Deploying,
    NoReplica,
    Paused,
    Failed,
    Crashed,
    Stopped,
    /// A state this version does not know. Kild's own words say it.
    Other,
}

impl Service {
    /// It is on its way: soon worth another look.
    pub fn coming(self) -> bool {
        matches!(self, Service::Starting | Service::Waking | Service::Deploying)
    }
}

/// What a program does about a fault.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Kind {
    /// Someone has to act; trying again changes nothing.
    Stop,
    /// Kild can't be reached right now. It may pass by itself: worth another try.
    Retry,
    /// Kild answers, but the service behind the address does not. Worth another try.
    Target,
    /// It concerns one connection only; the next one may be fine.
    Once,
    /// The same, and ending another connection makes room for it (UDP).
    Full,
    /// The service wants a sign-in.
    SignIn,
    /// The address was switched off, revoked, or never was.
    Gone,
}

impl Fault {
    pub fn new(what: impl Into<String>, why: impl Into<String>, fix: impl Into<String>) -> Self {
        Fault { what: what.into(), why: why.into(), fix: fix.into(), kind: Kind::Stop, service: None }
    }

    pub fn kind(mut self, kind: Kind) -> Self {
        self.kind = kind;
        self
    }

    pub fn service(mut self, s: Service) -> Self {
        self.service = Some(s);
        self
    }
}

impl fmt::Display for Fault {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "{}", self.what)?;
        for line in [&self.why, &self.fix] {
            if !line.is_empty() {
                write!(f, "\n  {line}")?;
            }
        }
        Ok(())
    }
}

impl std::error::Error for Fault {}

/// A token or a password. It never shows in logs or error messages.
#[derive(Clone, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
#[serde(transparent)]
pub struct Secret(String);

impl Secret {
    pub fn new(s: impl Into<String>) -> Self {
        Secret(s.into())
    }

    pub fn expose(&self) -> &str {
        &self.0
    }

    /// Whether it can stand in a header without breaking out of it.
    pub fn fits_header(&self) -> bool {
        !self.0.is_empty() && self.0.bytes().all(|b| b.is_ascii_graphic())
    }
}

impl fmt::Debug for Secret {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("(secret)")
    }
}

/// Text another machine sent, made safe to show: no control characters, which
/// a terminal would obey, none that reorder text, and at most `max` characters.
pub fn clean(s: &str, max: usize) -> String {
    let hidden = |c: char| matches!(c, '\u{200b}'..='\u{200f}' | '\u{2028}'..='\u{202e}' | '\u{2060}'..='\u{206f}' | '\u{feff}');
    let s: String = s.chars().map(|c| if c.is_whitespace() { ' ' } else { c }).filter(|c| !c.is_control() && !hidden(*c)).take(max).collect();
    s.trim().to_owned()
}

/// Seconds since 1970, by this machine's clock.
pub(crate) fn unix_now() -> u64 {
    std::time::SystemTime::now().duration_since(std::time::UNIX_EPOCH).map_or(0, |d| d.as_secs())
}

/// A program that comes with Windows, by its full path: one with the same
/// name in the current directory or in Downloads must not run instead.
#[cfg(windows)]
pub fn system32(exe: &str) -> std::path::PathBuf {
    std::path::PathBuf::from(std::env::var_os("SystemRoot").unwrap_or_else(|| r"C:\Windows".into())).join("System32").join(exe)
}

/// The version the release was built as.
pub fn version() -> &'static str {
    option_env!("KILD_TCP_VERSION").unwrap_or("dev")
}

/// Bytes as people read them: 1.2 MB.
pub fn human(n: u64) -> String {
    const UNITS: [&str; 5] = ["B", "kB", "MB", "GB", "TB"];
    let (mut v, mut i) = (n as f64, 0);
    while v >= 1000.0 && i < UNITS.len() - 1 {
        v /= 1000.0;
        i += 1;
    }
    if i == 0 || v >= 100.0 { format!("{v:.0} {}", UNITS[i]) } else { format!("{v:.1} {}", UNITS[i]) }
}

#[cfg(test)]
mod tests {
    #[test]
    fn hostile_text_and_secrets() {
        assert_eq!(super::clean("a\x1b[2J\u{9b}1m\r\nb\u{202e}c\0", 100), "a[2J1m  bc");
        assert_eq!(super::clean("  abcdef", 4), "ab");
        assert_eq!(format!("{:?}", super::Secret::new("hunter2")), "(secret)");
        assert!(!super::Secret::new("a\r\nX: y").fits_header() && !super::Secret::new("").fits_header());
    }

    #[test]
    fn human_bytes() {
        for (n, want) in [(0, "0 B"), (999, "999 B"), (1200, "1.2 kB"), (150_000, "150 kB"), (3_400_000_000, "3.4 GB")] {
            assert_eq!(super::human(n), want);
        }
    }
}
