//! What stays on this machine: the saved addresses and settings
//! (`config.json`) and the sign-ins (`tokens.json`). The command and the
//! window share both, so every change re-reads the file under a lock.
//!
//! Only what someone asked to keep is written (D405): the rest, an address
//! opened in the window or the sign-in of an address nobody saved, is held in
//! memory (`Memory`) and gone when the program ends.

use crate::address::{Address, loopback};
use crate::{Fault, Secret, clean, unix_now};
use serde::{Deserialize, Serialize, de::DeserializeOwned};
use serde_json::{Map, Value};
use std::collections::BTreeMap;
use std::fs::{self, File, OpenOptions, TryLockError};
use std::io::{self, Write};
use std::net::{IpAddr, Ipv4Addr};
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex, MutexGuard, PoisonError};
use std::time::{Duration, Instant};

/// The machine token (`kat_…`) a program without a browser signs in with.
pub const TOKEN_VAR: &str = "KILD_TCP_TOKEN";

const CONFIG: &str = "config.json";
const TOKENS: &str = "tokens.json";

/// A saved address.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
pub struct Saved {
    pub address: String,
    pub name: String,
    /// The port on this machine.
    pub port: u16,
    /// It is a UDP port. Learned from Kild when the address was added.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub udp: bool,
    #[serde(default = "localhost")]
    pub bind: IpAddr,
    /// An extra certificate authority to trust for it (PEM).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ca: Option<PathBuf>,
    /// Whether the window has it switched on.
    #[serde(default)]
    pub on: bool,
    /// Saved with `kild-tcp add`, so it stays whatever `remember` says.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub asked: bool,
    /// Held in memory only.
    #[serde(skip)]
    pub brief: bool,
    /// Fields a newer version wrote, kept as they are.
    #[serde(flatten)]
    pub rest: Map<String, Value>,
}

impl Saved {
    /// On disk because the window remembers, not because someone ran `add`.
    pub fn remembered(&self) -> bool {
        !self.asked && !self.brief
    }
}

pub fn localhost() -> IpAddr {
    IpAddr::V4(Ipv4Addr::LOCALHOST)
}

/// `config.json`.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(default)]
pub struct Config {
    pub addresses: Vec<Saved>,
    pub settings: Settings,
    /// The window's own (its size, theme); the command never looks inside.
    #[serde(skip_serializing_if = "Map::is_empty")]
    pub window: Map<String, Value>,
    #[serde(flatten)]
    pub rest: Map<String, Value>,
}

/// `settings` in `config.json`. Times are in seconds.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(default)]
pub struct Settings {
    pub connect_timeout: u64,
    pub request_timeout: u64,
    pub retry_for: u64,
    pub retry_first: u64,
    pub retry_max: u64,
    pub starting_max: u64,
    pub ping_interval: u64,
    pub max_connections: usize,
    pub udp_idle: u64,
    pub udp_max_delay_ms: u64,
    pub udp_queue: usize,
    pub update_check: bool,
    /// None: nobody chose yet (see `Config::remembers`).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub remember: Option<bool>,
    #[serde(flatten)]
    pub rest: Map<String, Value>,
}

impl Default for Settings {
    fn default() -> Self {
        Settings {
            connect_timeout: 10,
            request_timeout: 15,
            retry_for: 15,
            retry_first: 1,
            retry_max: 30,
            starting_max: 5,
            ping_interval: 30,
            max_connections: 256,
            udp_idle: 300,
            udp_max_delay_ms: 200,
            udp_queue: 1 << 20,
            update_check: true,
            remember: None,
            rest: Map::new(),
        }
    }
}

impl Settings {
    /// Every key and what it does.
    pub const KEYS: [(&str, &str); 13] = [
        ("connect_timeout", "How long reaching the address or a proxy may take, each step."),
        ("request_timeout", "How long Kild may take to answer a request."),
        ("retry_for", "How long a local connection waits while Kild can't be reached, before it is closed."),
        ("retry_first", "The pause before the first look again at such an address, or at one whose connection hears nothing; it then doubles."),
        ("retry_max", "The longest pause between two looks at an address that can't be reached, or whose service is down."),
        ("starting_max", "The longest pause between two looks at a service that is starting or waking up."),
        ("ping_interval", "How often an open connection is checked, so a dead network is noticed."),
        ("max_connections", "How many connections one address carries at once. On a UDP port, each program's socket is one."),
        ("udp_idle", "How long a UDP socket may be quiet before its connection is closed. The next datagram opens another one."),
        ("udp_max_delay_ms", "In milliseconds: a UDP datagram the line can't take within this time is dropped, as a late one is worth less than the next."),
        ("udp_queue", "How many bytes of UDP datagrams wait for the line, per socket. When it is full, the oldest are dropped."),
        ("update_check", "Whether to look once a day for a newer kild-tcp."),
        ("remember", "Whether to keep addresses opened in the window, and every sign-in. Not set: true if addresses were saved before this setting existed."),
    ];

    /// A setting in seconds as a duration that is neither zero nor absurd.
    pub fn secs(v: u64) -> Duration {
        Duration::from_secs(v.clamp(1, 86_400))
    }
}

/// A sign-in, kept until it ends.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
pub struct Session {
    pub token: Secret,
    /// Who signed in, as Kild names them.
    #[serde(default)]
    pub account: String,
    /// When it ends, in seconds since 1970.
    pub expires: u64,
}

impl Session {
    pub fn expired(&self) -> bool {
        self.expires <= unix_now()
    }
}

/// What an address is opened with.
#[derive(Clone, Debug, PartialEq)]
pub struct Token {
    pub secret: Secret,
    /// From KILD_TCP_TOKEN: signing in again does not change it.
    pub machine: bool,
    pub expired: bool,
}

/// What is not written down: `brief` addresses, and sign-ins of addresses that are not saved.
#[derive(Debug, Default)]
struct Memory {
    addresses: Mutex<Vec<Saved>>,
    sessions: Mutex<BTreeMap<String, Session>>,
}

fn held<T>(m: &Mutex<T>) -> MutexGuard<'_, T> {
    m.lock().unwrap_or_else(PoisonError::into_inner)
}

/// Adds what is held in memory to what the file has. One saved meanwhile is the file's.
fn join(brief: &mut Vec<Saved>, c: &mut Config) {
    brief.retain(|b| !c.addresses.iter().any(|s| s.address == b.address));
    c.addresses.extend(brief.iter().cloned());
}

/// The directory both files are in, and what this program holds beside them.
#[derive(Clone, Debug)]
pub struct Store {
    dir: PathBuf,
    memory: Arc<Memory>,
}

/// Where the files go, from the environment (var: std::env::var_os).
fn directory(var: impl Fn(&str) -> Option<std::ffi::OsString>) -> Option<PathBuf> {
    let path = |n: &str| var(n).filter(|v| !v.is_empty()).map(PathBuf::from);
    if let Some(dir) = path("KILD_TCP_DIR") {
        return Some(dir);
    }
    if cfg!(windows) {
        return Some(path("APPDATA")?.join("kild-tcp"));
    }
    if cfg!(target_os = "macos") {
        return Some(path("HOME")?.join("Library/Application Support/kild-tcp"));
    }
    // The XDG specification: a relative path is invalid and ignored.
    let base = path("XDG_CONFIG_HOME").filter(|p| p.is_absolute()).or_else(|| Some(path("HOME")?.join(".config")))?;
    Some(base.join("kild-tcp"))
}

fn file_fault(what: &str, path: &Path, e: &io::Error) -> Fault {
    let fix = match e.kind() {
        io::ErrorKind::PermissionDenied => "Check who owns it (kild-tcp should not run as root), or set KILD_TCP_DIR to a directory you can write to.",
        io::ErrorKind::StorageFull => "Free some disk space and try again.",
        _ => "Check that the disk works, or set KILD_TCP_DIR to another directory.",
    };
    Fault::new(format!("Can't {what} {}", path.display()), format!("The system says: {e}."), fix)
}

impl Store {
    pub fn open() -> Result<Store, Fault> {
        directory(|n| std::env::var_os(n)).map(Store::at).ok_or_else(|| {
            let var = if cfg!(windows) { "APPDATA" } else { "HOME" };
            Fault::new("There is nowhere to keep settings", format!("{var} is not set."), "Set KILD_TCP_DIR to a directory kild-tcp may use.")
        })
    }

    pub fn at(dir: impl Into<PathBuf>) -> Store {
        Store { dir: dir.into(), memory: Arc::default() }
    }

    pub fn config_path(&self) -> PathBuf {
        self.dir.join(CONFIG)
    }

    /// What the file has, and the addresses held in memory.
    pub fn load(&self) -> Result<Config, Fault> {
        let mut brief = held(&self.memory.addresses); // first: an address may be on its way between the two
        let mut c = self.read(CONFIG)?;
        join(&mut brief, &mut c);
        Ok(c)
    }

    /// Changes the configuration: what the file has now, `change`, and back.
    /// When `change` fails nothing is written.
    pub fn update<T>(&self, change: impl FnOnce(&mut Config) -> Result<T, Fault>) -> Result<T, Fault> {
        let mut brief = held(&self.memory.addresses);
        let (out, left) = self.modify(CONFIG, |c: &mut Config| {
            if c.settings.remember.is_none() && c.remembers() {
                c.settings.remember = Some(true); // or removing the last of them would switch it off
            }
            join(&mut brief, c);
            let out = change(c)?;
            Ok((out, c.addresses.extract_if(.., |s| s.brief).collect()))
        })?;
        *brief = left;
        Ok(out)
    }

    /// Switches remembering on or off. On writes down what is held in memory; off takes back what
    /// only the window saved, with its sign-ins, and holds it until the program ends.
    pub fn set_remember(&self, on: bool) -> Result<Config, Fault> {
        let c = self.update(|c| {
            c.settings.remember = Some(on);
            if on {
                for s in c.addresses.extract_if(.., |s| s.brief).collect::<Vec<_>>() {
                    // `kild-tcp add` could not see these: the name or the port may be taken by now.
                    let port = c.next_port(s.bind, s.udp, s.port);
                    c.add(Saved { port, brief: false, ..s })?;
                }
            } else {
                c.addresses.iter_mut().filter(|s| s.remembered()).for_each(|s| s.brief = true);
            }
            Ok(c.clone())
        })?;
        let mut sessions = held(&self.memory.sessions);
        self.modify(TOKENS, |all: &mut BTreeMap<String, Session>| {
            if on {
                all.extend(sessions.clone());
            } else {
                sessions.extend(c.addresses.iter().filter(|s| s.brief).filter_map(|s| all.remove_entry(&s.address)));
            }
            Ok(())
        })?;
        if on {
            sessions.clear();
        }
        Ok(c)
    }

    /// The sign-in of an address, also an expired one: the one that lasts longest of the file's and
    /// the one in memory.
    pub fn session(&self, address: &Address) -> Result<Option<Session>, Fault> {
        let key = address.to_string();
        let brief = held(&self.memory.sessions).get(&key).cloned();
        let saved = self.read::<BTreeMap<String, Session>>(TOKENS)?.remove(&key);
        Ok(brief.into_iter().chain(saved).max_by_key(|s| s.expires))
    }

    /// Keeps a sign-in as long as its address: on disk when that is saved or everything is
    /// remembered, else in memory. True: on disk.
    pub fn keep_session(&self, address: &Address, session: Session) -> Result<bool, Fault> {
        let key = address.to_string();
        let on_disk = self.load().is_ok_and(|c| c.remembers() || c.addresses.iter().any(|s| s.address == key && !s.brief));
        if on_disk {
            self.save_session(address, session)?;
        } else {
            held(&self.memory.sessions).insert(key, session);
        }
        Ok(on_disk)
    }

    pub fn save_session(&self, address: &Address, session: Session) -> Result<(), Fault> {
        self.modify(TOKENS, |all: &mut BTreeMap<String, Session>| {
            all.retain(|_, s| !s.expired());
            all.insert(address.to_string(), session);
            Ok(())
        })
    }

    /// Forgets a sign-in; false: there was none.
    pub fn forget_session(&self, address: &Address) -> Result<bool, Fault> {
        let key = address.to_string();
        let brief = held(&self.memory.sessions).remove(&key).is_some();
        Ok(self.modify(TOKENS, |all: &mut BTreeMap<String, Session>| Ok(all.remove(&key).is_some()))? || brief)
    }

    /// What to open an address with: the machine token of the environment,
    /// else the saved sign-in.
    pub fn token(&self, address: &Address) -> Result<Option<Token>, Fault> {
        if let Some(t) = machine_token()? {
            return Ok(Some(t));
        }
        self.saved_token(address)
    }

    /// The saved sign-in alone. A machine token is for one service: who opens
    /// several addresses at once must not send it to all of them.
    pub fn saved_token(&self, address: &Address) -> Result<Option<Token>, Fault> {
        Ok(self.session(address)?.map(|s| Token { expired: s.expired(), secret: s.token, machine: false }))
    }

    pub(crate) fn read<T: DeserializeOwned + Default>(&self, name: &str) -> Result<T, Fault> {
        let path = self.dir.join(name);
        if name == TOKENS {
            private(&path)?;
        }
        let text = match fs::read(&path) {
            Ok(t) => t,
            Err(e) if e.kind() == io::ErrorKind::NotFound => return Ok(T::default()),
            Err(e) => return Err(file_fault("read", &path, &e)),
        };
        let text = text.strip_prefix(b"\xef\xbb\xbf").unwrap_or(&text); // Notepad's
        if text.iter().all(u8::is_ascii_whitespace) {
            return Ok(T::default());
        }
        serde_json::from_slice(text).map_err(|e| {
            Fault::new(
                format!("{} can't be read", path.display()),
                format!("It is not what kild-tcp writes: {e}. It was left as it is."),
                "Correct it at that line, or move it away and kild-tcp starts a new one.",
            )
        })
    }

    pub(crate) fn modify<T, R>(&self, name: &str, change: impl FnOnce(&mut T) -> Result<R, Fault>) -> Result<R, Fault>
    where
        T: DeserializeOwned + Serialize + Default,
    {
        let _lock = self.lock()?;
        let mut v: T = self.read(name)?;
        let path = self.dir.join(name);
        let text = |v: &T| serde_json::to_vec_pretty(v).map_err(|e| file_fault("write", &path, &io::Error::other(e)));
        let before = text(&v)?;
        let out = change(&mut v)?;
        let mut text = text(&v)?;
        if text == before {
            return Ok(out); // what is only held in memory touches no file
        }
        // Dotfile managers keep a link here; the file behind it is the one to replace.
        let path = fs::canonicalize(&path).unwrap_or(path);
        text.push(b'\n');
        replace(&path, &text).map_err(|e| file_fault("write", &path, &e))?;
        Ok(out)
    }

    /// One writer at a time. The system drops the lock when its owner ends,
    /// however it ends, so it never stays behind.
    fn lock(&self) -> Result<Option<File>, Fault> {
        let mut dir = fs::DirBuilder::new();
        dir.recursive(true);
        #[cfg(unix)]
        std::os::unix::fs::DirBuilderExt::mode(&mut dir, 0o700);
        dir.create(&self.dir).map_err(|e| file_fault("create", &self.dir, &e))?;
        let path = self.dir.join("lock");
        let file = OpenOptions::new().create(true).truncate(false).write(true).open(&path).map_err(|e| file_fault("write", &path, &e))?;
        let end = Instant::now() + Duration::from_secs(5);
        loop {
            match file.try_lock() {
                Ok(()) => return Ok(Some(file)),
                Err(TryLockError::WouldBlock) if Instant::now() < end => std::thread::sleep(Duration::from_millis(10)),
                Err(TryLockError::WouldBlock) => {
                    return Err(Fault::new(
                        "Another kild-tcp is writing its settings",
                        format!("It has held {} for 5 seconds.", path.display()),
                        "Close the other kild-tcp or its window, then try again.",
                    ));
                }
                // A file system without locks (some network homes): the rename still keeps the file whole.
                Err(TryLockError::Error(_)) => return Ok(None),
            }
        }
    }
}

/// The machine token of the environment.
pub fn machine_token() -> Result<Option<Token>, Fault> {
    parse_machine_token(std::env::var(TOKEN_VAR).unwrap_or_default())
}

fn parse_machine_token(v: String) -> Result<Option<Token>, Fault> {
    let secret = Secret::new(v.trim());
    if secret.expose().is_empty() {
        return Ok(None);
    }
    if !secret.fits_header() {
        return Err(Fault::new(
            format!("{TOKEN_VAR} is not a token"),
            "It has spaces or characters a token never has.",
            "Copy it again from the service's Access › Machine tokens. It starts with kat_.",
        ));
    }
    Ok(Some(Token { secret, machine: true, expired: false }))
}

/// Sign-ins are the owner's alone; one others could read is closed again.
#[cfg(unix)]
fn private(path: &Path) -> Result<(), Fault> {
    use std::os::unix::fs::PermissionsExt;
    let Ok(meta) = fs::metadata(path) else { return Ok(()) };
    if meta.permissions().mode() & 0o077 == 0 {
        return Ok(());
    }
    fs::set_permissions(path, fs::Permissions::from_mode(0o600)).map_err(|e| {
        Fault::new(
            format!("Others can read {}", path.display()),
            format!("It holds your sign-ins, and closing it failed: {e}."),
            format!("Run: sudo chown \"$USER\" '{0}' && chmod 600 '{0}'", path.display()),
        )
    })
}

/// Windows: the profile directory's own access list keeps other users out.
#[cfg(not(unix))]
fn private(_: &Path) -> Result<(), Fault> {
    Ok(())
}

/// Writes a file whole or not at all, readable by its owner only from the start.
fn replace(path: &Path, text: &[u8]) -> io::Result<()> {
    let mut tmp = path.as_os_str().to_owned();
    tmp.push(".tmp");
    let _ = fs::remove_file(&tmp); // left by a crash
    let mut o = OpenOptions::new();
    o.write(true).create_new(true);
    #[cfg(unix)]
    std::os::unix::fs::OpenOptionsExt::mode(&mut o, 0o600);
    let mut f = o.open(&tmp)?;
    let mut out = f.write_all(text).and_then(|()| f.sync_all());
    drop(f);
    if out.is_ok() {
        out = fs::rename(&tmp, path);
        for _ in 0..10 {
            // Windows refuses while a virus scanner or indexer has the old file open.
            if !cfg!(windows) || out.is_ok() {
                break;
            }
            std::thread::sleep(Duration::from_millis(20));
            out = fs::rename(&tmp, path);
        }
    }
    if out.is_err() {
        let _ = fs::remove_file(&tmp);
    }
    out
}

impl Config {
    /// Whether what is opened in the window, and every sign-in, is written down. Off for a new
    /// installation; on where addresses were saved before the setting existed, so nobody loses any.
    pub fn remembers(&self) -> bool {
        self.settings.remember.unwrap_or_else(|| self.addresses.iter().any(Saved::remembered))
    }

    /// A saved address by its name, its address or the short id in it.
    pub fn find(&self, given: &str) -> Option<&Saved> {
        let given = given.trim();
        let by = |f: &dyn Fn(&Saved) -> bool| self.addresses.iter().find(|s| f(s));
        by(&|s| s.name.eq_ignore_ascii_case(given))
            .or_else(|| Address::parse(given).ok().and_then(|a| by(&|s| s.address == a.to_string())))
            .or_else(|| by(&|s| Address::parse(&s.address).is_ok_and(|a| a.id().eq_ignore_ascii_case(given))))
    }

    /// Adds an address, or changes the one already saved. Its name is made
    /// unique; a port another saved address has is a fault, since only one of
    /// the two could be open.
    pub fn add(&mut self, mut new: Saved) -> Result<&Saved, Fault> {
        let address = Address::parse(&new.address)?;
        new.address = address.to_string();
        let mut others: Vec<Saved> = std::mem::take(&mut self.addresses);
        let at = others.iter().position(|s| s.address == new.address);
        if let Some(i) = at {
            let old = others.remove(i);
            new.rest = old.rest;
        }
        let at = at.unwrap_or(others.len());
        let clash = others.iter().find(|s| same_port(s, new.bind, new.udp, new.port)).cloned();
        self.addresses = others;
        if let Some(o) = clash {
            let free = self.next_port(new.bind, new.udp, new.port);
            return Err(Fault::new(
                format!("Port {} is taken by {:?} in your list", new.port, o.name),
                "Two addresses can't be open on the same local port.",
                format!("Use another one: kild-tcp add {} --port {free}", new.address),
            ));
        }
        let base = Some(clean(&new.name, 60)).filter(|n| !n.is_empty()).unwrap_or_else(|| address.id().to_owned());
        new.name = base.clone();
        let mut n = 2;
        while self.addresses.iter().any(|s| s.name.eq_ignore_ascii_case(&new.name)) {
            new.name = format!("{base}-{n}");
            n += 1;
        }
        self.addresses.insert(at, new);
        Ok(&self.addresses[at])
    }

    /// Takes a saved address off the list (see `find`).
    pub fn remove(&mut self, given: &str) -> Result<Saved, Fault> {
        let Some(address) = self.find(given).map(|s| s.address.clone()) else { return Err(self.unknown(given)) };
        let i = self.addresses.iter().position(|s| s.address == address).unwrap_or_default();
        Ok(self.addresses.remove(i))
    }

    /// The first port from `wanted` on that no saved address has.
    pub fn next_port(&self, bind: IpAddr, udp: bool, wanted: u16) -> u16 {
        (wanted..=u16::MAX).find(|p| !self.addresses.iter().any(|s| same_port(s, bind, udp, *p))).unwrap_or(wanted)
    }

    pub fn unknown(&self, given: &str) -> Fault {
        let names: Vec<&str> = self.addresses.iter().map(|s| s.name.as_str()).collect();
        let why = if names.is_empty() { "Nothing is saved yet.".to_owned() } else { format!("Saved are: {}.", names.join(", ")) };
        Fault::new(format!("There is no saved address {:?}", clean(given, 100)), why, "Save one with: kild-tcp add <address>")
    }
}

/// TCP and UDP ports of one number are two.
fn same_port(s: &Saved, bind: IpAddr, udp: bool, port: u16) -> bool {
    s.port == port && s.udp == udp && (s.bind == bind || s.bind.is_unspecified() || bind.is_unspecified())
}

/// Whether an address sends what it carries, and its sign-in, in the clear.
pub fn unencrypted(a: &Address) -> bool {
    !a.secure && !loopback(&a.host)
}

#[cfg(test)]
pub(crate) mod tests {
    use super::*;
    use std::sync::atomic::{AtomicU32, Ordering};

    /// A directory of its own for one test, removed at the end.
    pub(crate) struct Temp(pub PathBuf);
    impl Temp {
        pub(crate) fn new() -> Temp {
            static N: AtomicU32 = AtomicU32::new(0);
            Temp(std::env::temp_dir().join(format!("kild-tcp-test-{}-{}", std::process::id(), N.fetch_add(1, Ordering::Relaxed))))
        }
    }
    impl Drop for Temp {
        fn drop(&mut self) {
            let _ = fs::remove_dir_all(&self.0);
        }
    }

    fn saved(address: &str, name: &str, port: u16) -> Saved {
        Saved {
            address: address.into(),
            name: name.into(),
            port,
            udp: false,
            bind: localhost(),
            ca: None,
            on: false,
            asked: false,
            brief: false,
            rest: Map::new(),
        }
    }

    #[test]
    fn directories() {
        let env = |vars: &'static [(&'static str, &'static str)]| move |n: &str| vars.iter().find(|(k, _)| *k == n).map(|(_, v)| (*v).into());
        assert_eq!(directory(env(&[("KILD_TCP_DIR", "here"), ("HOME", "/h"), ("APPDATA", "/a")])), Some("here".into()));
        assert_eq!(directory(env(&[("KILD_TCP_DIR", "")])), None);
        #[cfg(windows)]
        assert_eq!(directory(env(&[("APPDATA", r"C:\a")])), Some(r"C:\a\kild-tcp".into()));
        #[cfg(all(unix, not(target_os = "macos")))]
        {
            assert_eq!(directory(env(&[("XDG_CONFIG_HOME", "/x"), ("HOME", "/h")])), Some("/x/kild-tcp".into()));
            assert_eq!(directory(env(&[("XDG_CONFIG_HOME", "x"), ("HOME", "/h")])), Some("/h/.config/kild-tcp".into()));
        }
    }

    #[test]
    fn unknown_fields_survive() {
        let t = Temp::new();
        let s = Store::at(&t.0);
        fs::create_dir_all(&t.0).unwrap();
        let text = "\u{feff}{\"addresses\":[{\"address\":\"https://a.example.com\",\"name\":\"a\",\"port\":5432,\"colour\":\"red\"}],\"settings\":{\"retry_for\":3,\"new\":1},\"window\":{\"width\":420},\"later\":[1]}";
        fs::write(s.config_path(), text).unwrap();
        s.update(|c| c.add(saved("https://a.example.com", "main", 5433)).map(|_| ())).unwrap();
        let v: Value = serde_json::from_slice(&fs::read(s.config_path()).unwrap()).unwrap();
        assert_eq!((&v["addresses"][0]["colour"], &v["addresses"][0]["port"], &v["addresses"][0]["name"]), (&"red".into(), &5433.into(), &"main".into()));
        assert_eq!((&v["settings"]["retry_for"], &v["settings"]["new"], &v["window"]["width"], &v["later"][0]), (&3.into(), &1.into(), &420.into(), &1.into()));
        assert_eq!(s.load().unwrap().settings.connect_timeout, 10);
    }

    #[test]
    fn a_broken_file_is_named_and_kept() {
        let t = Temp::new();
        let s = Store::at(&t.0);
        fs::create_dir_all(&t.0).unwrap();
        fs::write(s.config_path(), "{ \"addresses\": [").unwrap();
        for e in [s.load().unwrap_err(), s.update(|_| Ok(())).unwrap_err()] {
            assert!(e.what.contains("config.json"), "{e}");
        }
        assert_eq!(fs::read_to_string(s.config_path()).unwrap(), "{ \"addresses\": [");
    }

    #[test]
    fn writers_at_the_same_time_lose_nothing() {
        let t = Temp::new();
        let s = Store::at(&t.0);
        fs::create_dir_all(&t.0).unwrap();
        fs::write(t.0.join("config.json.tmp"), "left by a crash").unwrap();
        fs::write(t.0.join("lock"), "left by a crash").unwrap();
        std::thread::scope(|scope| {
            for i in 0..8u16 {
                let s = &s;
                scope.spawn(move || s.update(|c| c.add(saved(&format!("https://a{i}.example.com"), "a", 5000 + i)).map(|_| ())).unwrap());
            }
        });
        let c = s.load().unwrap();
        assert_eq!(c.addresses.len(), 8);
        let names: std::collections::BTreeSet<_> = c.addresses.iter().map(|a| a.name.clone()).collect();
        assert_eq!(names.len(), 8, "names are unique: {names:?}");
        assert!(!t.0.join("config.json.tmp").exists());
    }

    #[test]
    fn the_list() {
        let mut c = Config::default();
        c.add(saved("https://pg-1.example.com/", "main db", 5432)).unwrap();
        for given in ["Main DB", "pg-1", "pg-1.example.com", "https://PG-1.example.com"] {
            assert!(c.find(given).is_some(), "{given}");
        }
        let e = c.add(saved("https://pg-2.example.com", "", 5432)).unwrap_err();
        assert!(e.what.contains("main db") && e.fix.contains("--port 5433"), "{e}");
        assert_eq!(c.addresses.len(), 1);
        c.add(saved("https://pg-1.example.com", "main db", 5432)).unwrap(); // the same one again
        assert_eq!(c.add(saved("https://pg-2.example.com", "\x1b", 5433)).unwrap().name, "pg-2");
        let mut other = saved("https://pg-3.example.com", "x", 5432);
        other.bind = "127.0.0.2".parse().unwrap();
        c.add(other).unwrap(); // another loopback address has its own ports
        assert_eq!(c.next_port(localhost(), false, 5432), 5434);
        assert!(c.remove("nope").unwrap_err().why.contains("main db"));
        assert_eq!(c.remove("PG-1").unwrap().name, "main db");
    }

    #[test]
    fn sessions() {
        let t = Temp::new();
        let s = Store::at(&t.0);
        let (a, b) = (Address::parse("a.example.com").unwrap(), Address::parse("b.example.com").unwrap());
        let live = Session { token: Secret::new("tok"), account: "ana@example.com".into(), expires: unix_now() + 60 };
        s.save_session(&a, live.clone()).unwrap();
        s.save_session(&b, Session { expires: 1, ..live.clone() }).unwrap();
        assert_eq!(s.session(&a).unwrap(), Some(live.clone()));
        assert!(s.session(&b).unwrap().unwrap().expired());
        assert!(!format!("{live:?}").contains("tok\""));
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            let mode = |p: &Path| fs::metadata(p).unwrap().permissions().mode() & 0o777;
            assert_eq!((mode(&t.0), mode(&t.0.join(TOKENS))), (0o700, 0o600));
            fs::set_permissions(t.0.join(TOKENS), fs::Permissions::from_mode(0o644)).unwrap();
            s.session(&a).unwrap();
            assert_eq!(mode(&t.0.join(TOKENS)), 0o600);
        }
        assert!(s.forget_session(&a).unwrap() && !s.forget_session(&a).unwrap());
    }

    #[test]
    fn only_what_was_asked_for_is_written() {
        let t = Temp::new();
        let (s, a) = (Store::at(&t.0), Address::parse("a.example.com").unwrap());
        let (config, tokens) = (t.0.join(CONFIG), t.0.join(TOKENS));
        let live = Session { token: Secret::new("tok"), account: "ana@example.com".into(), expires: unix_now() + 60 };
        let on_disk = || Store::at(&t.0).load().unwrap(); // a program started now
        let brief = |address: &str, port| Saved { brief: true, ..saved(address, "pg", port) };

        // New: the window's address and its sign-in are there, but no file is.
        assert!(!s.load().unwrap().remembers());
        s.update(|c| c.add(brief("https://a.example.com", 5432)).map(|_| ())).unwrap();
        assert!(!s.keep_session(&a, live.clone()).unwrap());
        assert_eq!((s.load().unwrap().addresses.len(), s.clone().session(&a).unwrap()), (1, Some(live.clone())));
        assert!(!config.exists() && !tokens.exists());

        // `kild-tcp add` saves, and is no wish to remember everything else.
        Store::at(&t.0).update(|c| c.add(Saved { asked: true, ..saved("https://b.example.com", "pg", 5432) }).map(|_| ())).unwrap();
        assert!(!s.load().unwrap().remembers());
        assert!(!fs::read_to_string(&config).unwrap().contains("a.example.com"));
        assert!(s.keep_session(&Address::parse("b.example.com").unwrap(), live.clone()).unwrap(), "the sign-in of a saved address is saved");

        // On: what is open is written, beside what took its name and port meanwhile.
        s.set_remember(true).unwrap();
        let c = on_disk();
        assert!(c.remembers());
        assert_eq!(c.addresses.iter().map(|s| (s.name.as_str(), s.port)).collect::<Vec<_>>(), [("pg", 5432), ("pg-2", 5433)]);
        assert_eq!(Store::at(&t.0).session(&a).unwrap(), Some(live.clone()));

        // Off: gone from the disk, still there until the program ends; `add`'s stays.
        s.set_remember(false).unwrap();
        assert_eq!((on_disk().addresses.len(), on_disk().addresses[0].address.as_str()), (1, "https://b.example.com"));
        assert_eq!((Store::at(&t.0).session(&a).unwrap(), s.session(&a).unwrap()), (None, Some(live)));
        assert_eq!(s.load().unwrap().addresses.len(), 2);
        assert!(s.forget_session(&a).unwrap() && s.session(&a).unwrap().is_none());

        // Saved by the command meanwhile, it is there once, as the file has it.
        Store::at(&t.0).update(|c| c.add(Saved { asked: true, ..saved("https://a.example.com", "mine", 5999) }).map(|_| ())).unwrap();
        let c = s.load().unwrap();
        assert_eq!((c.addresses.len(), c.find("mine").map(|s| s.port)), (2, Some(5999)));
    }

    #[test]
    fn addresses_from_before_the_setting_stay() {
        let t = Temp::new();
        let s = Store::at(&t.0);
        fs::create_dir_all(&t.0).unwrap();
        fs::write(s.config_path(), r#"{"addresses":[{"address":"https://a.example.com","name":"a","port":5432}]}"#).unwrap();
        assert!(s.load().unwrap().remembers());
        s.update(|c| c.remove("a").map(|_| ())).unwrap();
        assert!(s.load().unwrap().remembers(), "removing the last one does not switch it off");
    }

    #[test]
    fn machine_tokens() {
        assert_eq!(parse_machine_token(" ".into()).unwrap(), None);
        assert!(parse_machine_token(" kat_abc\n".into()).unwrap().unwrap().machine);
        let e = parse_machine_token("kat_a\r\nX: y".into()).unwrap_err();
        assert!(!e.to_string().contains("kat_a"), "{e}");
    }

    #[test]
    fn every_setting_is_documented() {
        let Value::Object(all) = serde_json::to_value(Settings { remember: Some(false), ..Settings::default() }).unwrap() else { panic!() };
        let documented: std::collections::BTreeSet<_> = Settings::KEYS.iter().map(|(k, _)| (*k).to_owned()).collect();
        assert_eq!(all.keys().cloned().collect::<std::collections::BTreeSet<_>>(), documented);
        assert_eq!((Settings::secs(0).as_secs(), Settings::secs(u64::MAX).as_secs()), (1, 86_400));
    }
}
