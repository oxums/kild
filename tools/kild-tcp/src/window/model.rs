//! What the window knows and decides, without FLTK, so tests can hold it.

use kild_tcp::address::Address;
use kild_tcp::store::{self, Config, Saved, TOKEN_VAR};
use kild_tcp::tunnel::{self, State, Status};
use kild_tcp::{Fault, Kind, Service, clean, human};
use serde::{Deserialize, Serialize, de::DeserializeOwned};
use serde_json::{Map, Value};
use std::net::IpAddr;

// ---- motion ----

/// How a spring moves, in Apple's terms: how long it takes and how much it
/// overshoots (0: not at all).
#[derive(Clone, Copy, Debug)]
pub struct Pace {
    pub duration: f64,
    pub bounce: f64,
}

pub const KNOB: Pace = Pace { duration: 0.35, bounce: 0.3 };
pub const LIST: Pace = Pace { duration: 0.35, bounce: 0.1 };
pub const GLOW: Pace = Pace { duration: 0.18, bounce: 0.0 };
pub const SCROLL: Pace = Pace { duration: 0.22, bounce: 0.0 };

/// A value on its way to another. A new goal keeps the speed it has.
#[derive(Clone, Copy, Debug)]
pub struct Spring {
    pub at: f64,
    pub to: f64,
    speed: f64,
    pace: Pace,
}

impl Spring {
    pub fn at(at: f64, pace: Pace) -> Spring {
        Spring { at, to: at, speed: 0.0, pace }
    }

    /// Moves on by dt seconds; false: it rests.
    pub fn step(&mut self, dt: f64, still: bool) -> bool {
        // Of 1 a five-hundredth, of a height in pixels a tenth of one.
        let grain = 0.002 * self.to.abs().clamp(1.0, 50.0);
        if still || ((self.to - self.at).abs() < grain && self.speed.abs() < grain * 20.0) {
            (self.at, self.speed) = (self.to, 0.0);
            return false;
        }
        let w = std::f64::consts::TAU / self.pace.duration;
        // A machine that slept or was busy does not make it jump.
        let dt = dt.clamp(0.0, 0.05);
        let n = (dt / 0.002).ceil().max(1.0);
        for _ in 0..n as u32 {
            self.speed += (w * w * (self.to - self.at) - 2.0 * w * (1.0 - self.pace.bounce) * self.speed) * (dt / n);
            self.at += self.speed * (dt / n);
        }
        true
    }
}

// ---- the window's own settings ----

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum Theme {
    System,
    Light,
    Dark,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum Motion {
    System,
    Full,
    Reduced,
}

/// What closing the window does while connections are open.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum OnClose {
    Ask,
    Keep,
    Quit,
}

/// `window` in config.json. README.md documents the keys.
#[derive(Clone, Debug, PartialEq)]
pub struct Prefs {
    pub width: i32,
    pub height: i32,
    pub theme: Theme,
    pub motion: Motion,
    pub on_close: OnClose,
    /// Whether to look at the clipboard for an address when the window gets
    /// the focus.
    pub clipboard: bool,
    /// Seconds between two looks at the traffic.
    pub refresh: f64,
}

pub const MIN_SIZE: (i32, i32) = (360, 240);

impl Prefs {
    /// A value that makes no sense counts as absent.
    pub fn read(m: &Map<String, Value>) -> Prefs {
        fn get<T: DeserializeOwned>(m: &Map<String, Value>, key: &str) -> Option<T> {
            serde_json::from_value(m.get(key)?.clone()).ok()
        }
        Prefs {
            width: get(m, "width").unwrap_or(420).clamp(MIN_SIZE.0, 4000),
            height: get(m, "height").unwrap_or(540).clamp(MIN_SIZE.1, 4000),
            theme: get(m, "theme").unwrap_or(Theme::System),
            motion: get(m, "motion").unwrap_or(Motion::System),
            on_close: get(m, "on_close").unwrap_or(OnClose::Ask),
            clipboard: get(m, "clipboard").unwrap_or(true),
            refresh: get(m, "refresh").unwrap_or(1.0f64).clamp(0.2, 60.0),
        }
    }
}

// ---- what can be done ----

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Act {
    // on a row
    Toggle,
    CopyLocal,
    CopyAddress,
    EditPort,
    Rename,
    UsePort(u16),
    More,
    Retry,
    Dismiss,
    SignIn,
    OpenPage,
    CopyPage,
    CancelSignIn,
    SignOut,
    AskRemove,
    Remove,
    Cancel,
    // on the window
    Add,
    CancelAdd,
    DropFault,
    DropHint,
    DropNotice,
    Download,
    DropNews,
    Menu,
    Keep,
    Quit,
    Stay,
    Theme(Theme),
    Motion(Motion),
    OnClose(OnClose),
    Clipboard,
    Remember,
    Forget,
    OpenConfig,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Tone {
    Off,
    Busy,
    Good,
    Warn,
    Bad,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Look {
    Plain,
    Primary,
    Danger,
}

/// A few lines under a row, or on a card of their own.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Detail {
    pub title: String,
    pub text: Vec<String>,
    /// The code to compare with the browser's.
    pub code: Option<String>,
    pub buttons: Vec<(String, Look, Act)>,
}

fn button(label: &str, look: Look, act: Act) -> (String, Look, Act) {
    (label.into(), look, act)
}

/// A fault as the window says it.
pub fn explained(f: &Fault, buttons: Vec<(String, Look, Act)>) -> Detail {
    let text = [f.why.clone(), advice(f)].into_iter().filter(|t| !t.is_empty()).collect();
    Detail { title: f.what.clone(), text, code: None, buttons }
}

/// How to fix a fault from here. The library's words name the command's
/// flags, which a window does not have.
pub fn advice(f: &Fault) -> String {
    let fix = &f.fix;
    if fix.contains("kild-tcp login") {
        String::new() // the button beside it does that
    } else if fix.contains("--port") {
        "Stop that program, or use another port here.".into()
    } else if fix.contains("--bind") {
        "Set its \"bind\" in config.json to 127.0.0.1 for this machine only, or to 0.0.0.0 for every network it is on.".into()
    } else if fix.contains("--ca <file>") {
        fix.replace("pass it: --ca <file>", "run: kild-tcp add <address> --ca <file>")
            .replace("pass one: --ca <file>", "run: kild-tcp add <address> --ca <file>")
            .replace("pass its certificate: --ca <file>", "run: kild-tcp add <address> --ca <file>")
    } else if fix.contains(TOKEN_VAR) {
        format!("Ask its owner for a machine token, and use it with the command: {TOKEN_VAR}=kat_... kild-tcp <address>")
    } else {
        fix.clone()
    }
}

// ---- a row ----

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Sign {
    No,
    Asking,
    Waiting { url: String, code: String, opened: bool },
    Failed(Fault),
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Field {
    Port,
    Name,
}

/// Why a value was not taken, and a port that would be.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Problem {
    pub what: String,
    pub offer: Option<u16>,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Edit {
    pub field: Field,
    pub problem: Option<Problem>,
}

/// Bytes so far and per second.
#[derive(Clone, Copy, Debug, Default, PartialEq)]
pub struct Traffic {
    pub sent: u64,
    pub received: u64,
    pub up: u64,
    pub down: u64,
    seen: Option<f64>,
}

impl Traffic {
    /// Takes the totals at a time; false: nothing to draw anew.
    pub fn sample(&mut self, now: f64, (sent, received): (u64, u64)) -> bool {
        let before = *self;
        let rate = |new: u64, old: u64| match before.seen {
            Some(t) if now - t > 0.05 => (new.saturating_sub(old) as f64 / (now - t)).round() as u64,
            _ => 0,
        };
        *self = Traffic { sent, received, up: rate(sent, before.sent), down: rate(received, before.received), seen: Some(now) };
        (before.sent, before.received, before.up, before.down) != (sent, received, self.up, self.down)
    }
}

pub struct Row {
    pub id: u32,
    pub saved: Saved,
    /// Err: the file was edited by hand and this is no address.
    pub address: Result<Address, Fault>,
    pub on: bool,
    /// Of its open port; none while it is closed.
    pub status: Option<Status>,
    pub sign: Sign,
    /// Whether it asks if it should really go.
    pub leaving: bool,
    pub edit: Option<Edit>,
    /// Unfolded.
    pub more: bool,
    /// The note that was read already.
    pub read: Option<Fault>,
    /// Who is signed in, looked up when it unfolds.
    pub account: Option<String>,
    /// A free port, when its own could not be opened.
    pub offer: Option<u16>,
    pub traffic: Traffic,
    /// UDP: datagrams that were not carried.
    pub dropped: u64,
    pub knob: Spring,
}

impl Row {
    pub fn new(id: u32, saved: Saved) -> Row {
        Row {
            id,
            address: Address::parse(&saved.address),
            on: saved.on,
            knob: Spring::at(f64::from(saved.on), KNOB),
            saved,
            status: None,
            sign: Sign::No,
            leaving: false,
            edit: None,
            more: false,
            read: None,
            account: None,
            offer: None,
            traffic: Traffic::default(),
            dropped: 0,
        }
    }

    pub fn switch(&mut self, on: bool) {
        self.on = on;
        self.knob.to = f64::from(on);
    }

    pub fn open(&self) -> usize {
        self.status.as_ref().map_or(0, |s| s.open)
    }

    pub fn udp(&self) -> bool {
        self.status.as_ref().map_or(self.saved.udp, |s| s.udp)
    }

    pub fn active(&self) -> bool {
        self.on && self.address.is_ok()
    }

    /// Where programs find it, as they take it.
    pub fn local(&self) -> String {
        let port = self.status.as_ref().and_then(|s| s.local).map_or(self.saved.port, |a| a.port());
        match self.saved.bind {
            // 0.0.0.0 is where it listens, not where one connects to.
            ip if ip == store::localhost() || ip.is_unspecified() => format!("localhost:{port}"),
            IpAddr::V6(ip) => format!("[{ip}]:{port}"),
            ip => format!("{ip}:{port}"),
        }
    }

    pub fn page(&self) -> Option<&str> {
        match &self.sign {
            Sign::Waiting { url, .. } => Some(url),
            _ => None,
        }
    }

    /// Its status in words.
    pub fn say(&self) -> (String, Tone) {
        let s = |t: &str, tone| (t.to_owned(), tone);
        if self.address.is_err() {
            return s("Not an address", Tone::Bad);
        }
        if !self.on {
            return s("Off", Tone::Off);
        }
        match &self.sign {
            Sign::Asking => return s("Signing in", Tone::Busy),
            Sign::Waiting { .. } => return s("Waiting for your browser", Tone::Warn),
            Sign::Failed(_) => return s("Sign-in failed", Tone::Bad),
            Sign::No => {}
        }
        match self.status.as_ref().map_or(&State::Opening, |s| &s.state) {
            State::Opening | State::Off => s("Connecting", Tone::Busy),
            State::Listening => s(if self.udp() { "On (UDP)" } else { "On" }, Tone::Good),
            State::SignInNeeded(_) => s("Sign-in needed", Tone::Warn),
            State::Down(f) => match f.kind {
                Kind::Target => match f.service {
                    Some(Service::Starting) => s("Starting", Tone::Busy),
                    Some(Service::Waking) => s("Waking up", Tone::Busy),
                    Some(Service::Deploying) => s("Deploying", Tone::Busy),
                    Some(Service::Silent) => s("Not answering", Tone::Bad),
                    Some(Service::NoReplica) => s("No replica runs", Tone::Bad),
                    Some(Service::Asleep) => s("Asleep", Tone::Warn),
                    Some(Service::Paused) => s("Paused", Tone::Warn),
                    Some(Service::Failed) => s("Deployment failed", Tone::Bad),
                    Some(Service::Crashed) => s("Crashed", Tone::Bad),
                    Some(Service::Stopped) => s("Not running", Tone::Bad),
                    Some(Service::Other) | None => s("Service is down", Tone::Bad),
                },
                Kind::Retry => s("Can't reach Kild", Tone::Bad),
                Kind::Gone => s("Switched off in Kild", Tone::Bad),
                _ => s("Not working", Tone::Bad),
            },
            State::Failed(_) => s("Failed", Tone::Bad),
        }
    }

    /// What everyone who uses it should know.
    pub fn warnings(&self) -> Vec<String> {
        let mut out = Vec::new();
        if self.address.as_ref().is_ok_and(store::unencrypted) {
            out.push("Not encrypted: others on the way can read it.".to_owned());
        }
        if !self.saved.bind.is_loopback() {
            out.push(format!("Others on your network can use it ({}).", self.saved.bind));
        }
        out
    }

    /// The lines under the row, the most pressing first.
    pub fn detail(&self) -> Option<Detail> {
        let mut d = self.pressing();
        if self.more && !self.leaving && self.edit.is_none() {
            let d = d.get_or_insert_with(Detail::default);
            d.text.push(self.saved.address.clone());
            if let Some(a) = &self.account {
                d.text.push(if a.is_empty() { "Signed in.".into() } else { format!("Signed in as {a}.") });
            }
            if self.dropped > 0 {
                d.text.push(format!("{} dropped: the line was too slow for them, or down.", datagrams(self.dropped)));
            }
            d.buttons.push(button("Copy HTTPS address", Look::Plain, Act::CopyAddress));
            d.buttons.push(button("Rename", Look::Plain, Act::Rename));
            if self.account.is_some() {
                d.buttons.push(button("Sign out", Look::Plain, Act::SignOut));
            }
            d.buttons.push(button("Remove", Look::Danger, Act::AskRemove));
        }
        d
    }

    fn pressing(&self) -> Option<Detail> {
        if self.leaving {
            let mut text = vec!["Its sign-in on this machine is forgotten too. The address itself stays in Kild.".to_owned()];
            if self.open() > 0 {
                text.insert(0, format!("{} and will be cut off.", connections(self.open(), "is", "are")));
            }
            return Some(Detail {
                title: format!("Remove {}?", self.saved.name),
                text,
                code: None,
                buttons: vec![button("Cancel", Look::Plain, Act::Cancel), button("Remove", Look::Danger, Act::Remove)],
            });
        }
        if let Some(e) = &self.edit {
            return match &e.problem {
                Some(p) => Some(Detail {
                    title: p.what.clone(),
                    buttons: p.offer.iter().map(|p| (format!("Use {p}"), Look::Primary, Act::UsePort(*p))).collect(),
                    ..Detail::default()
                }),
                None if e.field == Field::Port && self.open() > 0 => Some(Detail {
                    text: vec![format!("{} and will be cut off when you change it.", connections(self.open(), "is", "are"))],
                    ..Detail::default()
                }),
                None => None,
            };
        }
        if let Err(f) = &self.address {
            return Some(Detail {
                title: f.what.clone(),
                text: vec!["config.json was changed by hand. Correct it there, or remove this and add the address again.".into()],
                code: None,
                buttons: vec![button("Remove", Look::Danger, Act::AskRemove)],
            });
        }
        if !self.on {
            return None;
        }
        match &self.sign {
            Sign::Asking => {
                return Some(Detail {
                    text: vec!["Asking Kild for a code.".into()],
                    buttons: vec![button("Cancel", Look::Plain, Act::CancelSignIn)],
                    ..Detail::default()
                });
            }
            Sign::Waiting { url, code, opened } => {
                let mut text = vec!["Press Allow in your browser if the page shows this code:".to_owned()];
                if !opened {
                    text =
                        vec!["No browser could be opened here. Open this page on any machine, and press Allow if it shows the code below:".into(), url.clone()];
                }
                return Some(Detail {
                    title: String::new(),
                    text,
                    code: Some(code.clone()),
                    buttons: vec![
                        button("Open the page again", Look::Plain, Act::OpenPage),
                        button("Copy link", Look::Plain, Act::CopyPage),
                        button("Cancel", Look::Plain, Act::CancelSignIn),
                    ],
                });
            }
            Sign::Failed(f) => {
                return Some(explained(f, vec![button("Sign in again", Look::Primary, Act::SignIn), button("Not now", Look::Plain, Act::CancelSignIn)]));
            }
            Sign::No => {}
        }
        let s = self.status.as_ref()?;
        match &s.state {
            State::SignInNeeded(f) => {
                Some(Detail { text: vec![f.why.clone()], buttons: vec![button("Sign in", Look::Primary, Act::SignIn)], ..Detail::default() })
            }
            State::Failed(f) => {
                let mut buttons = vec![button("Try again", Look::Plain, Act::Retry)];
                if let Some(p) = self.offer {
                    buttons.insert(0, (format!("Use {p}"), Look::Primary, Act::UsePort(p)));
                }
                Some(explained(f, buttons))
            }
            // These pass by themselves; the words in the row are enough until someone asks.
            // What someone has to look at in Kild is said at once.
            State::Down(f) if matches!(f.kind, Kind::Retry | Kind::Target) && f.service.is_none_or(Service::coming) && !self.more => None,
            State::Down(f) => {
                if f.kind == Kind::Target {
                    let mut d = explained(f, vec![]);
                    // An older Kild does not say how the service is: only a connection finds out.
                    d.text.push(if f.service.is_some() { "It turns to On by itself." } else { "Your program's next connection tries again." }.into());
                    return Some(d);
                }
                let mut d = explained(f, vec![button("Try now", Look::Plain, Act::Retry)]);
                if f.kind == Kind::Retry {
                    d.text.push("It goes on by itself once that works again.".into());
                }
                Some(d)
            }
            _ => match &s.note {
                Some(n) if self.read.as_ref() != Some(n) => Some(explained(n, vec![button("OK", Look::Plain, Act::Dismiss)])),
                _ => None,
            },
        }
    }

    /// Its context menu: label, action, why it can't be used now, and whether
    /// a line follows. The fastest first.
    pub fn menu(&self) -> Vec<(String, Act, Option<&'static str>, bool)> {
        let no_address = self.address.is_err().then_some("not an address");
        let sign = match (&self.account, &self.status) {
            (Some(a), _) => (if a.is_empty() { "Sign out".into() } else { format!("Sign out {a}") }, Act::SignOut, None),
            (None, Some(s)) if matches!(s.state, State::SignInNeeded(_)) => ("Sign in".into(), Act::SignIn, None),
            _ => ("Sign out".into(), Act::SignOut, Some("not signed in")),
        };
        vec![
            (format!("Copy {}", self.local()), Act::CopyLocal, None, false),
            ("Copy HTTPS address".into(), Act::CopyAddress, None, true),
            (if self.on { "Switch off" } else { "Switch on" }.into(), Act::Toggle, no_address, false),
            ("Change port...".into(), Act::EditPort, None, false),
            ("Rename...".into(), Act::Rename, None, true),
            (sign.0, sign.1, sign.2, false),
            ("Remove...".into(), Act::AskRemove, None, false),
        ]
    }
}

/// "1 connection is open", "3 connections are open".
pub fn connections(n: usize, one: &str, many: &str) -> String {
    if n == 1 { format!("1 connection {one} open") } else { format!("{n} connections {many} open") }
}

fn datagrams(n: u64) -> String {
    if n == 1 { "1 datagram was".into() } else { format!("{n} datagrams were") }
}

/// Bytes a second in a width that hardly changes.
pub fn rate(n: u64) -> String {
    format!("{}/s", human(n))
}

// ---- what people type ----

/// A port that neither the list nor the machine has: one of the next from
/// `from` on, else (Windows reserves whole ranges) the one the system picks.
pub fn free_port(list: &Config, bind: IpAddr, udp: bool, from: u16, machine: &dyn Fn(u16) -> Option<Fault>) -> Option<u16> {
    let mut p = from;
    for _ in 0..50 {
        p = list.next_port(bind, udp, p);
        if machine(p).is_none() {
            return Some(p);
        }
        // 80 becomes 8080: the ports next to it often need root as well.
        p = if p < 1024 { p + 8000 } else { p.saturating_add(1) };
    }
    tunnel::any_port(bind, udp).filter(|p| list.next_port(bind, udp, *p) == *p && machine(*p).is_none())
}

/// A port someone typed for a saved address. `machine` says what keeps a port
/// from being opened now.
pub fn check_port(text: &str, of: &Saved, all: &[Saved], machine: &dyn Fn(u16) -> Option<Fault>) -> Result<u16, Problem> {
    let Some(port) = text.trim().parse::<u16>().ok().filter(|p| *p != 0) else {
        return Err(Problem { what: "A port is a number from 1 to 65535.".into(), offer: None });
    };
    let others = Config { addresses: all.iter().filter(|s| s.address != of.address).cloned().collect(), ..Config::default() };
    let what = if others.next_port(of.bind, of.udp, port) != port {
        let name = others.addresses.iter().find(|s| s.port == port && s.udp == of.udp).map_or("another address", |s| s.name.as_str());
        format!("Port {port} is taken by {name} in this list.")
    } else if let Some(f) = machine(port) {
        format!("{}. {}", f.what, f.why)
    } else {
        return Ok(port);
    };
    Err(Problem { what, offer: free_port(&others, of.bind, of.udp, port, machine) })
}

pub fn check_name(text: &str, of: &Saved, all: &[Saved]) -> Result<String, Problem> {
    let name = clean(text, 60);
    let bad = |what: String| Err(Problem { what, offer: None });
    if name.is_empty() {
        return bad("A name needs at least one character.".into());
    }
    match all.iter().find(|s| s.address != of.address && s.name.eq_ignore_ascii_case(&name)) {
        Some(s) => bad(format!("{} is already the name of {}.", s.name, s.address)),
        None => Ok(name),
    }
}

/// The address in what was copied, if it is one for certain: almost any
/// word is a host name, and offering every one of them would only annoy.
pub fn offered(text: &str, all: &[Saved]) -> Option<Address> {
    let text = text.trim();
    let command = text.strip_prefix("kild-tcp ");
    let bare = command.unwrap_or(text).trim();
    if bare.len() > 300 || bare.contains(char::is_whitespace) || !bare.contains(['.', ':']) || (command.is_none() && !bare.contains("://")) {
        return None;
    }
    let a = Address::parse(bare).ok()?;
    // core/tcphttp makes them so: a name, a dash, and random letters of base32.
    let made = a.id().rsplit_once('-').is_some_and(|(name, r)| {
        let digit = r.bytes().any(|b| b.is_ascii_digit());
        !name.is_empty() && r.bytes().all(|b| matches!(b, b'a'..=b'z' | b'2'..=b'7')) && (r.len() == 8 || (r.len() >= 6 && digit))
    });
    (command.is_some() || !a.base.is_empty() || made).then_some(a).filter(|a| !all.iter().any(|s| s.address == a.to_string()))
}

#[cfg(test)]
pub mod tests {
    use super::*;

    pub fn saved(address: &str, name: &str, port: u16) -> Saved {
        Saved {
            address: address.into(),
            name: name.into(),
            port,
            udp: false,
            bind: store::localhost(),
            ca: None,
            on: true,
            asked: false,
            brief: false,
            rest: Map::new(),
        }
    }

    pub fn status(state: State) -> Option<Status> {
        Some(Status { state, local: None, udp: false, service: None, open: 0, note: None })
    }

    fn settle(s: &mut Spring) -> (u32, f64) {
        let (mut n, mut top) = (0, s.at);
        while s.step(1.0 / 60.0, false) {
            n += 1;
            top = top.max(s.at);
            assert!(n < 300, "it never rests: {s:?}");
        }
        (n, top)
    }

    #[test]
    fn springs() {
        let mut s = Spring::at(0.0, KNOB);
        assert!(!s.step(0.016, false), "at rest it asks for no more frames");
        s.to = 1.0;
        let (frames, top) = settle(&mut s);
        assert_eq!(s.at, 1.0);
        assert!((10..60).contains(&frames), "{frames} frames");
        assert!(top > 1.01 && top < 1.15, "a small overshoot: {top}");

        let mut h = Spring::at(0.0, GLOW);
        h.to = 80.0;
        assert!(settle(&mut h).1 <= 80.1, "no bounce, no overshoot");

        // Turned round half way it slows down first instead of jumping.
        let mut s = Spring::at(0.0, KNOB);
        s.to = 1.0;
        (0..5).for_each(|_| _ = s.step(0.016, false));
        let was = s.at;
        s.to = 0.0;
        s.step(0.004, false);
        assert!(s.at > was);
        settle(&mut s);
        // After an hour asleep it is where it belongs, not at infinity.
        s.to = 1.0;
        s.step(3600.0, false);
        assert!((0.0..1.5).contains(&s.at));
        assert!(!s.step(0.0, true));
        assert_eq!(s.at, 1.0, "with reduced motion it is there at once");
    }

    #[test]
    fn preferences() {
        let read = |t: &str| Prefs::read(&serde_json::from_str(t).unwrap());
        let d = read("{}");
        assert_eq!((d.theme, d.motion, d.on_close, d.clipboard, d.refresh), (Theme::System, Motion::System, OnClose::Ask, true, 1.0));
        let p = read(r#"{"theme":"dark","motion":"reduced","on_close":"keep","clipboard":false,"refresh":0.0,"width":1,"height":99999,"later":1}"#);
        assert_eq!((p.theme, p.motion, p.on_close, p.clipboard, p.refresh), (Theme::Dark, Motion::Reduced, OnClose::Keep, false, 0.2));
        assert_eq!((p.width, p.height), (MIN_SIZE.0, 4000));
        // One wrong value does not cost the others.
        let p = read(r#"{"theme":"pink","width":"wide","on_close":"quit"}"#);
        assert_eq!((p.theme, p.width, p.on_close), (Theme::System, 420, OnClose::Quit));
        for (v, t) in
            [(serde_json::to_value(OnClose::Keep), "keep"), (serde_json::to_value(Theme::Light), "light"), (serde_json::to_value(Motion::Full), "full")]
        {
            assert_eq!(v.unwrap(), t);
        }
    }

    #[test]
    fn the_clipboard() {
        let have = [saved("https://pg-7k2xq6ab.apps.example.com", "pg", 1)];
        for yes in [
            "https://redis-abcdefgh.apps.example.com",
            " https://my-db-7k2xq6ab.apps.example.com/\n",
            "https://kild.example.com/tcp/x",
            "kild-tcp https://db.example.com",
            "kild-tcp db.example.com",
            "http://localhost:4000/tcp/a-7k2xq6ab",
        ] {
            assert!(offered(yes, &have).is_some(), "{yes}");
        }
        for no in [
            "",
            "hello",
            "pg.example.com",
            "https://example.com",
            "https://www.example.com/tcp/a/b",
            "https://my-site.example.com",
            "https://github.com/oxums/kild",
            "https://pg-7k2xq6ab.apps.example.com", // saved already
            "kild-tcp up",
            "kild-tcp ls",
            "see https://redis-abcdefgh.apps.example.com for it",
            "hunter2",
            "postgres://u:p@db-abcdefgh.example.com/x",
            &format!("https://{}.example.com", "a-7k2xq6ab".repeat(100)),
        ] {
            assert!(offered(no, &have).is_none(), "{no}");
        }
    }

    #[test]
    fn ports() {
        let all = [saved("https://a.example.com", "main db", 5432), saved("https://b.example.com", "cache", 6379), saved("https://c.example.com", "c", 5433)];
        let free = |_: u16| None;
        let used = |p: u16| (p == 5434 || p == 80).then(|| Fault::new(format!("Port {p} is in use on this machine"), "Another program listens there.", "x"));
        for bad in ["", "0", "65536", "-1", "5432x", "5 432", "1e3"] {
            assert!(check_port(bad, &all[0], &all, &free).unwrap_err().what.contains("1 to 65535"), "{bad:?}");
        }
        assert_eq!(check_port(" 5432 ", &all[0], &all, &free), Ok(5432), "its own");
        assert_eq!(check_port("65535", &all[0], &all, &free), Ok(65535));
        let p = check_port("5432", &all[1], &all, &used).unwrap_err();
        assert!(p.what.contains("main db"), "{p:?}");
        assert_eq!(p.offer, Some(5435), "5433 is in the list, 5434 in use");
        let p = check_port("5434", &all[1], &all, &used).unwrap_err();
        assert!(p.what.contains("in use on this machine"), "{p:?}");
        assert_eq!(check_port("80", &all[1], &all, &used).unwrap_err().offer, Some(8080));
        assert_eq!(check_port("65535", &all[1], &all, &|_| Some(Fault::new("x", "", ""))).unwrap_err().offer, None, "there is none after the last");
        let range = |p: u16| (5432..5600).contains(&p).then(|| Fault::new("reserved", "", ""));
        let p = check_port("5432", &all[1], &all, &range).unwrap_err().offer.expect("past a reserved range");
        assert!(!(5432..5600).contains(&p));
        // Another of the machine's addresses has its own ports, every network has none.
        let mut other = saved("https://d.example.com", "d", 1);
        other.bind = "127.0.0.2".parse().unwrap();
        assert!(check_port("5432", &other, &all, &free).is_ok());
        other.bind = "0.0.0.0".parse().unwrap();
        assert!(check_port("5432", &other, &all, &free).is_err());
    }

    #[test]
    fn names() {
        let all = [saved("https://a.example.com", "Main", 1), saved("https://b.example.com", "b", 2)];
        assert_eq!(check_name("  prod\u{202e} db\n", &all[1], &all).unwrap(), "prod db");
        assert_eq!(check_name("main", &all[0], &all).unwrap(), "main", "only the case of its own changes");
        assert!(check_name("main", &all[1], &all).unwrap_err().what.contains("https://a.example.com"));
        assert!(check_name(" \u{200b} ", &all[1], &all).is_err());
        assert_eq!(check_name(&"x".repeat(500), &all[1], &all).unwrap().len(), 60);
    }

    #[test]
    fn traffic() {
        let mut t = Traffic::default();
        assert!(t.sample(10.0, (500, 1000)));
        assert_eq!((t.up, t.down), (0, 0), "no rate from one look");
        assert!(t.sample(12.0, (1500, 1000)));
        assert_eq!((t.up, t.down, t.sent), (500, 0, 1500));
        assert!(t.sample(13.0, (1500, 1000)), "back to zero");
        assert!(!t.sample(14.0, (1500, 1000)), "nothing moved, nothing to draw");
        t.sample(15.0, (0, 0));
        assert_eq!(t.up, 0, "opened anew it starts from zero");
    }

    #[test]
    fn a_row_in_words() {
        let mut r = Row::new(1, saved("https://a.example.com", "a", 5432));
        assert_eq!(r.say(), ("Connecting".into(), Tone::Busy));
        let f = |k| Fault::new("What", "Why", "Fix").kind(k);
        for (state, words, tone, shown) in [
            (State::Listening, "On", Tone::Good, false),
            (State::SignInNeeded(f(Kind::SignIn)), "Sign-in needed", Tone::Warn, true),
            (State::Down(f(Kind::Target)), "Service is down", Tone::Bad, false),
            (State::Down(f(Kind::Retry)), "Can't reach Kild", Tone::Bad, false),
            (State::Down(f(Kind::Gone)), "Switched off in Kild", Tone::Bad, true),
            (State::Down(f(Kind::Stop)), "Not working", Tone::Bad, true),
            (State::Failed(f(Kind::Stop)), "Failed", Tone::Bad, true),
        ] {
            r.status = status(state);
            assert_eq!(r.say(), (words.into(), tone));
            assert_eq!(r.detail().is_some(), shown, "{words}");
        }
        // What Kild says of the service: on its way needs nobody, the rest is explained at once.
        for (service, words, tone, shown) in [
            (Service::Starting, "Starting", Tone::Busy, false),
            (Service::Waking, "Waking up", Tone::Busy, false),
            (Service::Deploying, "Deploying", Tone::Busy, false),
            (Service::Silent, "Not answering", Tone::Bad, true),
            (Service::NoReplica, "No replica runs", Tone::Bad, true),
            (Service::Paused, "Paused", Tone::Warn, true),
            (Service::Failed, "Deployment failed", Tone::Bad, true),
            (Service::Crashed, "Crashed", Tone::Bad, true),
            (Service::Stopped, "Not running", Tone::Bad, true),
            (Service::Other, "Service is down", Tone::Bad, true),
        ] {
            r.status = status(State::Down(f(Kind::Target).service(service)));
            assert_eq!(r.say(), (words.into(), tone));
            assert_eq!(r.detail().is_some(), shown, "{words}");
            r.more = true;
            assert_eq!(r.detail().unwrap().text[..3], ["Why", "Fix", "It turns to On by itself."], "{words}");
            r.more = false;
        }
        // Asked for, a passing fault says all of it.
        r.status = status(State::Down(f(Kind::Retry)));
        r.more = true;
        let d = r.detail().unwrap();
        assert_eq!((d.title.as_str(), &d.text[..2]), ("What", &["Why".to_owned(), "Fix".to_owned()][..]));
        assert!(d.buttons.iter().any(|b| b.2 == Act::Retry) && d.buttons.iter().any(|b| b.2 == Act::AskRemove));
        r.more = false;
        r.switch(false);
        assert_eq!((r.say().0.as_str(), r.detail()), ("Off", None));
    }

    #[test]
    fn a_sign_in() {
        let mut r = Row::new(1, saved("https://a.example.com", "a", 5432));
        r.status = status(State::SignInNeeded(Fault::new("Sign in first", "Only named people.", "Run: kild-tcp login x").kind(Kind::SignIn)));
        let d = r.detail().unwrap();
        assert_eq!((d.text, d.buttons[0].2.clone()), (vec!["Only named people.".to_owned()], Act::SignIn));
        r.sign = Sign::Waiting { url: "https://a.example.com/x".into(), code: "ABCD-EFGH".into(), opened: true };
        let d = r.detail().unwrap();
        assert_eq!(d.code.as_deref(), Some("ABCD-EFGH"));
        assert!(d.buttons.iter().any(|b| b.2 == Act::CancelSignIn) && !d.text.concat().contains("https"));
        r.sign = Sign::Waiting { url: "https://a.example.com/x".into(), code: "ABCD-EFGH".into(), opened: false };
        assert!(r.detail().unwrap().text.concat().contains("https://a.example.com/x"), "without a browser the page is named");
        r.sign = Sign::Failed(Fault::new("The sign-in was denied", "Someone pressed Deny.", "Start again."));
        assert_eq!(r.detail().unwrap().buttons[0].2, Act::SignIn);
    }

    #[test]
    fn questions_come_first() {
        let mut r = Row::new(1, saved("https://a.example.com", "main", 5432));
        r.status = status(State::Failed(Fault::new("x", "", "")));
        r.status.as_mut().unwrap().open = 3;
        r.edit = Some(Edit { field: Field::Port, problem: None });
        assert!(r.detail().unwrap().text[0].contains("3 connections are open"));
        r.edit = Some(Edit { field: Field::Port, problem: Some(Problem { what: "Taken.".into(), offer: Some(5433) }) });
        assert_eq!(r.detail().unwrap().buttons[0].2, Act::UsePort(5433));
        r.leaving = true;
        let d = r.detail().unwrap();
        assert!(d.title.contains("main") && d.text[0].contains("3 connections are open"));
        assert_eq!(d.buttons.iter().map(|b| b.2.clone()).collect::<Vec<_>>(), [Act::Cancel, Act::Remove]);
        r.status.as_mut().unwrap().open = 1;
        assert!(r.detail().unwrap().text[0].starts_with("1 connection is open"));
    }

    #[test]
    fn notes_are_read_once() {
        let mut r = Row::new(1, saved("https://a.example.com", "a", 5432));
        r.status = status(State::Listening);
        let n = Fault::new("Closed after being idle", "Nothing moved.", "Connect again.").kind(Kind::Once);
        r.status.as_mut().unwrap().note = Some(n.clone());
        assert_eq!(r.detail().unwrap().buttons[0].2, Act::Dismiss);
        r.read = Some(n);
        assert_eq!(r.detail(), None);
    }

    #[test]
    fn no_command_line_words() {
        for (fix, has) in [
            ("Run: kild-tcp login https://a.example.com", ""),
            ("Stop it, or open the address on another port: kild-tcp https://a --port 5433", "another port"),
            ("Leave out --bind for this machine only, or use --bind 0.0.0.0 for every network it is on.", "config.json"),
            ("Get that authority's certificate (PEM) from your IT, and pass it: --ca <file>", "kild-tcp add <address> --ca"),
            ("Ask its owner for a machine token and set KILD_TCP_TOKEN=kat_…", "with the command"),
            ("Try again.", "Try again."),
        ] {
            let a = advice(&Fault::new("", "", fix));
            assert!(a.contains(has) && !a.contains("--port") && !a.contains("--bind"), "{a}");
        }
    }

    #[test]
    fn addresses_and_warnings() {
        let mut r = Row::new(1, saved("http://db.example.com", "a", 5432));
        assert_eq!((r.local().as_str(), r.warnings().len()), ("localhost:5432", 1));
        r.saved.bind = "0.0.0.0".parse().unwrap();
        assert_eq!((r.local().as_str(), r.warnings().len()), ("localhost:5432", 2));
        r.saved.bind = "::1".parse().unwrap();
        assert_eq!((r.local().as_str(), r.warnings().len()), ("[::1]:5432", 1));
        assert!(Row::new(1, saved("http://localhost:4000/tcp/a", "a", 1)).warnings().is_empty());
        let broken = Row::new(1, saved("not an address", "a", 1));
        assert!(!broken.active() && broken.detail().is_some());
        assert_eq!(broken.menu().iter().find(|m| m.1 == Act::Toggle).unwrap().2, Some("not an address"));
    }

    #[test]
    fn the_menu() {
        let mut r = Row::new(1, saved("https://a.example.com", "a", 5432));
        let m = r.menu();
        assert_eq!((m[0].0.as_str(), m[0].1.clone(), m[2].0.as_str()), ("Copy localhost:5432", Act::CopyLocal, "Switch off"));
        assert_eq!(m[5].2, Some("not signed in"), "shown with the reason, not hidden");
        r.account = Some("ana@example.com".into());
        assert_eq!((r.menu()[5].0.as_str(), r.menu()[5].2), ("Sign out ana@example.com", None));
        assert_eq!(r.menu().last().unwrap().1, Act::AskRemove);
    }
}
