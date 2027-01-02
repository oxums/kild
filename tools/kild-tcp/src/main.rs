//! The kild-tcp command. What it says to a person goes to stderr, results to
//! stdout; stdout that is no terminal gets tab-separated fields.

use kild_tcp::address::Address;
use kild_tcp::net::{Info, Net, reach};
use kild_tcp::store::{self, Config, Saved, Session, Settings, Store};
use kild_tcp::tunnel::{Options, State, Status, Tunnel};
use kild_tcp::{Fault, Kind, Service, human, signin, update, version};
use lexopt::ValueExt;
use std::collections::VecDeque;
use std::io::{IsTerminal, Write};
use std::net::{IpAddr, SocketAddr};
use std::path::PathBuf;
use std::process::ExitCode;
use std::sync::Arc;
use std::time::Duration;
use tokio::sync::mpsc;
use tokio::task::JoinSet;

const HELP: &str = "\
kild-tcp opens a TCP or UDP port of a Kild service as a port on this machine.

  kild-tcp <address>             open it now, signing in first if it asks
  kild-tcp add <address>         save it, for `up` and the window
  kild-tcp up [name...]          open every saved address, or only these
  kild-tcp ls                    list the saved addresses
  kild-tcp rm <name>             take one off the list
  kild-tcp login <address|name>  sign in through the browser
  kild-tcp logout <address|name> forget the sign-in
  kild-tcp version               print the version
  kild-tcp help <command>        more about a command, or: help settings

Options for <address>, add and up are in `kild-tcp help open`.
Example: kild-tcp https://pg-7k2xq9ab.apps.example.com --port 5433
";

struct Command {
    name: &'static str,
    flags: &'static [&'static str],
    /// How many words may follow the command, least and most.
    words: (usize, usize),
    help: &'static str,
}

const COMMANDS: [Command; 9] = [
    Command {
        name: "open",
        flags: &["port", "bind", "ca", "no-browser"],
        words: (1, 1),
        help: "\
kild-tcp <address|name> [--port N] [--bind IP] [--ca FILE] [--no-browser]

Opens the address as a port on this machine until you press Ctrl-C: a TCP port,
or a UDP port if it is one of those.
Nothing is kept unless the address is saved: `kild-tcp add` saves it,
`kild-tcp login` keeps only the sign-in.

  --port N       the local port (default: the service's own port)
  --bind IP      where to listen (default: 127.0.0.1, this machine only)
  --ca FILE      also trust this certificate authority (PEM)
  --no-browser   only print the sign-in page, don't open it

KILD_TCP_TOKEN=kat_... signs in with a machine token instead of a browser.
HTTPS_PROXY and NO_PROXY say which proxy leads out.
When stdout is no terminal it prints name, host:port and address, tab-separated.

Examples:
  kild-tcp https://pg-7k2xq9ab.apps.example.com
  kild-tcp https://kild.example.com/tcp/pg-7k2xq9ab --port 5433
",
    },
    Command {
        name: "add",
        flags: &["name", "port", "bind", "ca"],
        words: (1, 1),
        help: "\
kild-tcp add <address> [--name NAME] [--port N] [--bind IP] [--ca FILE]

Saves an address. Adding one that is saved already changes it.

Examples:
  kild-tcp add https://pg-7k2xq9ab.apps.example.com --name main-db
  kild-tcp add https://pg-7k2xq9ab.apps.example.com --port 5433
",
    },
    Command {
        name: "up",
        flags: &["no-browser"],
        words: (0, usize::MAX),
        help: "\
kild-tcp up [name...] [--no-browser]

Opens every saved address, or only the named ones, until you press Ctrl-C.
One that fails does not stop the others.

Examples:
  kild-tcp up
  kild-tcp up main-db cache
",
    },
    Command {
        name: "ls",
        flags: &[],
        words: (0, 0),
        help: "kild-tcp ls\n\nLists the saved addresses. Into a pipe: name, host:port, account and address, tab-separated.\n",
    },
    Command {
        name: "rm",
        flags: &[],
        words: (1, 1),
        help: "kild-tcp rm <name>\n\nTakes an address off the list and forgets its sign-in.\n\nExample:\n  kild-tcp rm main-db\n",
    },
    Command {
        name: "login",
        flags: &["ca", "no-browser"],
        words: (1, 1),
        help: "\
kild-tcp login <address|name> [--ca FILE] [--no-browser]

Signs in through the browser and keeps the sign-in on this machine until it ends.
The page can be opened on another machine too.

Example:
  kild-tcp login main-db
",
    },
    Command {
        name: "logout",
        flags: &[],
        words: (1, 1),
        help: "kild-tcp logout <address|name>\n\nForgets the sign-in on this machine.\n\nExample:\n  kild-tcp logout main-db\n",
    },
    Command { name: "version", flags: &[], words: (0, 0), help: "kild-tcp version\n\nPrints the version.\n" },
    Command { name: "help", flags: &[], words: (0, 1), help: HELP },
];

#[derive(Default)]
struct Args {
    words: Vec<String>,
    given: Vec<&'static str>,
    port: Option<u16>,
    bind: Option<IpAddr>,
    ca: Option<PathBuf>,
    name: Option<String>,
    no_browser: bool,
    help: bool,
    version: bool,
}

enum Stop {
    Usage(String),
    Fault(Fault),
}

impl From<Fault> for Stop {
    fn from(f: Fault) -> Self {
        Stop::Fault(f)
    }
}

fn main() -> ExitCode {
    let done = match parse(lexopt::Parser::from_env()) {
        Ok(a) => {
            let rt = match tokio::runtime::Builder::new_multi_thread().enable_all().build() {
                Ok(rt) => rt,
                Err(e) => {
                    eprintln!("kild-tcp could not start\n  The system says: {e}.\n  Close some programs and try again.");
                    return ExitCode::FAILURE;
                }
            };
            let done = rt.block_on(run(a));
            rt.shutdown_background(); // a name lookup that hangs must not hold up the end
            done
        }
        Err(e) => Err(e),
    };
    match done {
        Ok(code) => code,
        Err(Stop::Fault(f)) => {
            eprintln!("{f}");
            ExitCode::FAILURE
        }
        Err(Stop::Usage(m)) => {
            eprintln!("{m}");
            ExitCode::from(2)
        }
    }
}

// ---- arguments ----

fn parse(mut p: lexopt::Parser) -> Result<Args, Stop> {
    use lexopt::Arg::{Long, Short, Value};
    let usage = |e: lexopt::Error| Stop::Usage(format!("{e}\n  See: kild-tcp help"));
    let mut a = Args::default();
    while let Some(arg) = p.next().map_err(usage)? {
        match arg {
            Long("port") | Short('p') => {
                let v = p.value().map_err(usage)?;
                let port = v.to_str().and_then(|v| v.parse::<u16>().ok()).filter(|p| *p != 0);
                a.port = Some(port.ok_or_else(|| Stop::Usage(format!("{v:?} is not a port\n  A port is a number from 1 to 65535, e.g. --port 5433")))?);
                a.given.push("port");
            }
            Long("bind") => {
                let v = p.value().map_err(usage)?;
                let ip = match v.to_str() {
                    Some("localhost") => Some(store::localhost()),
                    v => v.and_then(|v| v.trim_matches(['[', ']']).parse().ok()),
                };
                a.bind = Some(ip.ok_or_else(|| {
                    Stop::Usage(format!("{v:?} is not an IP address\n  --bind takes one of this machine's, e.g. --bind 127.0.0.1. The port goes in --port."))
                })?);
                a.given.push("bind");
            }
            Long("ca") => {
                a.ca = Some(p.value().map_err(usage)?.into());
                a.given.push("ca");
            }
            Long("name") => {
                a.name = Some(p.value().and_then(ValueExt::string).map_err(usage)?);
                a.given.push("name");
            }
            Long("no-browser") => {
                a.no_browser = true;
                a.given.push("no-browser");
            }
            Long("help") | Short('h' | '?') => a.help = true,
            Long("version") | Short('V') => a.version = true,
            Value(v) => a.words.push(v.string().map_err(usage)?),
            Long("token") => {
                return Err(Stop::Usage(format!(
                    "A token is not taken as a flag: other programs on this machine could read it\n  Set it in the environment instead: {}=kat_...",
                    store::TOKEN_VAR
                )));
            }
            Long(f) => {
                let near =
                    nearest(f, ["port", "bind", "ca", "name", "no-browser", "help", "version"]).map_or(String::new(), |n| format!(" Did you mean --{n}?"));
                return Err(Stop::Usage(format!("There is no flag --{f}.{near}\n  See: kild-tcp help")));
            }
            Short(c) => return Err(Stop::Usage(format!("There is no flag -{c}\n  See: kild-tcp help"))),
        }
    }
    Ok(a)
}

/// The name a typo was probably meant to be: at most two edits away.
fn nearest(given: &str, names: impl IntoIterator<Item = &'static str>) -> Option<&'static str> {
    let distance = |b: &str| {
        let mut row: Vec<usize> = (0..=b.chars().count()).collect();
        for (i, x) in given.chars().enumerate() {
            let mut diagonal = std::mem::replace(&mut row[0], i + 1);
            for (j, y) in b.chars().enumerate() {
                let next = (diagonal + usize::from(x != y)).min(row[j] + 1).min(row[j + 1] + 1);
                diagonal = std::mem::replace(&mut row[j + 1], next);
            }
        }
        row[b.chars().count()]
    };
    names.into_iter().map(|n| (distance(n), n)).filter(|(d, n)| *d <= 2 && *d < n.len()).min().map(|(_, n)| n)
}

async fn run(mut a: Args) -> Result<ExitCode, Stop> {
    if a.version {
        a.words = vec!["version".into()];
    } else if a.words.is_empty() {
        if a.help {
            out(HELP.trim_end());
            return Ok(ExitCode::SUCCESS);
        }
        return Err(Stop::Usage(HELP.trim_end().into()));
    }
    let command = COMMANDS.iter().find(|c| c.name == a.words[0]);
    let command = if let Some(c) = command {
        a.words.remove(0);
        c
    } else if a.words.len() > 1 && !a.words[0].contains(['.', ':', '/']) {
        return Err(unknown_command(&a.words[0]));
    } else {
        &COMMANDS[0]
    };
    if a.help {
        out(command.help.trim_end());
        return Ok(ExitCode::SUCCESS);
    }
    let see = if command.name == "open" { "kild-tcp help open".into() } else { format!("kild-tcp help {}", command.name) };
    if let Some(f) = a.given.iter().find(|f| !command.flags.contains(f)) {
        return Err(Stop::Usage(format!("`{}` does not take --{f}\n  See: {see}", command.name)));
    }
    if a.words.len() < command.words.0 {
        return Err(Stop::Usage(format!("Something is missing after `{}`\n\n{}", command.name, command.help.trim_end())));
    }
    if a.words.len() > command.words.1 {
        return Err(Stop::Usage(format!("{:?} is one word too many\n  See: {see}", a.words[command.words.1])));
    }
    match command.name {
        "version" => {
            out(&format!("kild-tcp {}", version()));
            return Ok(ExitCode::SUCCESS);
        }
        "help" => return help(a.words.first().map(String::as_str)),
        _ => {}
    }
    let store = Store::open()?;
    let config = store.load()?;
    match command.name {
        "open" => open(&a, store, &config).await,
        "add" => add(&a, &store, &config).await,
        "up" => up(&a, store, &config).await,
        "ls" => list(&store, &config),
        "rm" => remove(&a, &store),
        "login" => login(&a, &store, &config).await,
        _ => logout(&a, &store, &config),
    }
}

/// Prints a result. A closed pipe is no reason to fail.
fn out(line: &str) {
    let _ = writeln!(std::io::stdout(), "{line}");
}

fn help(about: Option<&str>) -> Result<ExitCode, Stop> {
    match about {
        None => out(HELP.trim_end()),
        Some("settings") => {
            let path = Store::open().map_or_else(|_| "config.json".into(), |s| s.config_path().display().to_string());
            out(&format!("Settings live in {path}, under \"settings\". Times are in seconds.\n"));
            let defaults = serde_json::to_value(Settings { remember: Some(false), ..Settings::default() }).unwrap_or_default();
            for (key, what) in Settings::KEYS {
                out(&format!("  {key:<16} {:<5} {what}", defaults[key].to_string()));
            }
            out("\nExample: { \"settings\": { \"retry_for\": 60 } }");
        }
        Some(name) => match COMMANDS.iter().find(|c| c.name == name) {
            Some(c) => out(c.help.trim_end()),
            None => return Err(unknown_command(name)),
        },
    }
    Ok(ExitCode::SUCCESS)
}

fn unknown_command(given: &str) -> Stop {
    let near = nearest(given, COMMANDS.iter().map(|c| c.name)).map_or(String::new(), |n| format!(" Did you mean `{n}`?"));
    Stop::Usage(format!("{given:?} is neither a command nor a saved address.{near}\n  See: kild-tcp help, or: kild-tcp ls"))
}

// ---- commands ----

/// What a word names: a saved address, else an address as such.
fn target(config: &Config, given: &str) -> Result<(Address, Option<Saved>), Stop> {
    if let Some(s) = config.find(given) {
        return Ok((Address::parse(&s.address)?, Some(s.clone())));
    }
    if !given.contains(['.', ':', '/']) {
        return Err(unknown_command(given));
    }
    Ok((Address::parse(given)?, None))
}

fn warn_unencrypted(address: &Address) {
    if store::unencrypted(address) {
        eprintln!("{address} is not encrypted: anyone on the way can read what it carries, a sign-in included. Use https:// if it has it.");
    }
}

fn absolute(ca: &Option<PathBuf>) -> Option<PathBuf> {
    ca.as_ref().map(|p| std::path::absolute(p).unwrap_or_else(|_| p.clone()))
}

async fn open(a: &Args, store: Store, config: &Config) -> Result<ExitCode, Stop> {
    let (address, saved) = target(config, &a.words[0])?;
    let ca = a.ca.clone().or_else(|| saved.as_ref()?.ca.clone());
    let (net, info) = reach(&address, ca.as_deref(), &config.settings).await?;
    let address = net.address;
    warn_unencrypted(&address);
    let saved = saved.or_else(|| config.addresses.iter().find(|s| s.address == address.to_string()).cloned()); // typed as http, saved as https
    let entry = Saved {
        address: address.to_string(),
        name: saved.as_ref().map_or(info.name, |s| s.name.clone()),
        udp: info.udp,
        port: a.port.or(saved.as_ref().map(|s| s.port)).unwrap_or(info.port),
        bind: a.bind.or(saved.as_ref().map(|s| s.bind)).unwrap_or_else(store::localhost),
        ca,
        on: false,
        asked: false,
        brief: false,
        rest: Default::default(),
    };
    serve(vec![(address, entry)], store, &config.settings, !a.no_browser, true).await
}

async fn up(a: &Args, store: Store, config: &Config) -> Result<ExitCode, Stop> {
    let mut chosen: Vec<&Saved> = Vec::new();
    if a.words.is_empty() {
        chosen.extend(&config.addresses);
    }
    for w in &a.words {
        let s = config.find(w).ok_or_else(|| config.unknown(w))?;
        if !chosen.iter().any(|c| c.address == s.address) {
            chosen.push(s);
        }
    }
    if chosen.is_empty() {
        return Err(Fault::new("There is nothing to open", "No address is saved yet.", "Save one with: kild-tcp add <address>").into());
    }
    let (mut entries, total) = (Vec::new(), chosen.len());
    for s in chosen {
        match Address::parse(&s.address) {
            Ok(a) => {
                warn_unencrypted(&a);
                entries.push((a, s.clone()));
            }
            Err(f) => eprintln!("{}: {f}", s.name), // edited by hand
        }
    }
    if entries.is_empty() {
        return Ok(ExitCode::FAILURE);
    }
    serve(entries, store, &config.settings, !a.no_browser, total == 1).await
}

async fn add(a: &Args, store: &Store, config: &Config) -> Result<ExitCode, Stop> {
    let mut address = Address::parse(&a.words[0])?;
    let old = config.addresses.iter().find(|s| s.address == address.to_string());
    let ca = absolute(&a.ca).or_else(|| old?.ca.clone());
    let info = match reach(&address, ca.as_deref(), &config.settings).await {
        Ok((net, i)) => {
            address = net.address;
            Some(i)
        }
        Err(f) if f.kind == Kind::Retry && (a.port.is_some() || old.is_some()) => {
            eprintln!("Saved without a look at it, since it can't be reached now.\n{f}");
            None
        }
        Err(mut f) => {
            if f.kind == Kind::Retry {
                f.fix += &format!(" To save it anyway, name the port: kild-tcp add {address} --port <port>");
            }
            return Err(f.into());
        }
    };
    warn_unencrypted(&address);
    let (port, taken) = store.update(|c| {
        let old = c.addresses.iter().find(|s| s.address == address.to_string()).cloned();
        let bind = a.bind.or(old.as_ref().map(|s| s.bind)).unwrap_or_else(store::localhost);
        let own = info.as_ref().map(|i| i.port);
        let udp = info.as_ref().map(|i| i.udp).or(old.as_ref().map(|s| s.udp)).unwrap_or_default();
        let (port, taken) = match a.port.or(old.as_ref().map(|s| s.port)) {
            Some(p) => (p, None),
            None => {
                let own = own.unwrap_or(1024);
                let p = c.next_port(bind, udp, own);
                (p, (p != own).then_some(own))
            }
        };
        let name = a.name.clone().or(old.as_ref().map(|s| s.name.clone())).or(info.as_ref().map(|i| i.name.clone())).unwrap_or_default();
        let s = c.add(Saved {
            address: address.to_string(),
            name,
            port,
            udp,
            bind,
            ca,
            on: old.is_some_and(|o| o.on),
            asked: true,
            brief: false,
            rest: Default::default(),
        })?;
        Ok((s.clone(), taken))
    })?;
    if let Some(own) = taken {
        eprintln!("Its own port {own} is taken by another address in your list, so it gets {}. --port changes it.", port.port);
    }
    out(&format!(
        "Saved as {}, on {}{}. Open it with: kild-tcp up {}",
        port.name,
        shown(SocketAddr::new(port.bind, port.port)),
        kind(port.udp),
        quoted(&port.name)
    ));
    Ok(ExitCode::SUCCESS)
}

fn quoted(name: &str) -> String {
    if name.bytes().all(|b| b.is_ascii_alphanumeric() || b"-_.".contains(&b)) { name.to_owned() } else { format!("{name:?}") }
}

fn list(store: &Store, config: &Config) -> Result<ExitCode, Stop> {
    let tty = std::io::stdout().is_terminal();
    let mut rows = Vec::new();
    for s in &config.addresses {
        let session = Address::parse(&s.address).ok().and_then(|a| store.session(&a).transpose()).transpose()?;
        let account = match session {
            None => "-".to_owned(),
            Some(s) if s.expired() => "sign-in ended".to_owned(),
            Some(s) if s.account.is_empty() => "signed in".to_owned(),
            Some(s) => s.account,
        };
        rows.push([s.name.clone(), shown(SocketAddr::new(s.bind, s.port)) + if tty { kind(s.udp) } else { "" }, account, s.address.clone()]);
    }
    if !tty {
        rows.iter().for_each(|r| out(&r.join("\t")));
        return Ok(ExitCode::SUCCESS);
    }
    if rows.is_empty() {
        eprintln!("Nothing is saved yet. Save an address with: kild-tcp add <address>");
        return Ok(ExitCode::SUCCESS);
    }
    rows.insert(0, ["NAME", "LOCAL", "ACCOUNT", "ADDRESS"].map(str::to_owned));
    let width = |i: usize| rows.iter().map(|r| r[i].chars().count()).max().unwrap_or_default();
    let (a, b, c) = (width(0), width(1), width(2));
    rows.iter().for_each(|r| out(&format!("{:a$}  {:b$}  {:c$}  {}", r[0], r[1], r[2], r[3])));
    Ok(ExitCode::SUCCESS)
}

fn remove(a: &Args, store: &Store) -> Result<ExitCode, Stop> {
    let s = store.update(|c| c.remove(&a.words[0]))?;
    if let Ok(address) = Address::parse(&s.address) {
        store.forget_session(&address)?;
    }
    out(&format!("Removed {}. To have it back: kild-tcp add {} --name {} --port {}", s.name, s.address, quoted(&s.name), s.port));
    Ok(ExitCode::SUCCESS)
}

async fn login(a: &Args, store: &Store, config: &Config) -> Result<ExitCode, Stop> {
    let (address, saved) = target(config, &a.words[0])?;
    let ca = a.ca.clone().or_else(|| saved?.ca);
    let (net, info) = reach(&address, ca.as_deref(), &config.settings).await?;
    warn_unencrypted(&net.address);
    let show = prompt(None, !a.no_browser);
    let done = tokio::select! {
        r = sign_in(&net, &info, show) => r?,
        () = interrupted() => {
            eprintln!("Cancelled.");
            return Ok(ExitCode::FAILURE);
        }
    };
    match done {
        Some(s) => {
            store.save_session(&net.address, s.clone())?;
            out(&format!("Signed in{}. It lasts {}.", by(&s), lasts(&s)));
        }
        None => out("It is public: there is no need to sign in."),
    }
    if store::machine_token()?.is_some() {
        eprintln!("{} is set, and is used before this sign-in.", store::TOKEN_VAR);
    }
    Ok(ExitCode::SUCCESS)
}

fn by(s: &Session) -> String {
    if s.account.is_empty() { String::new() } else { format!(" as {}", s.account) }
}

fn lasts(s: &Session) -> String {
    let now = std::time::SystemTime::now().duration_since(std::time::UNIX_EPOCH).map_or(0, |d| d.as_secs());
    let left = s.expires.saturating_sub(now);
    match left {
        172_800.. => format!("{} days", left / 86_400),
        7_200.. => format!("{} hours", left / 3_600),
        _ => format!("{} minutes", left.div_ceil(60)),
    }
}

fn logout(a: &Args, store: &Store, config: &Config) -> Result<ExitCode, Stop> {
    let (address, _) = target(config, &a.words[0])?;
    out(if store.forget_session(&address)? { "Signed out on this machine." } else { "There was no sign-in for it." });
    Ok(ExitCode::SUCCESS)
}

// ---- signing in ----

/// Signs in. None: the service is public.
async fn sign_in(net: &Net, info: &Info, show: impl FnOnce(&signin::Prompt)) -> Result<Option<Session>, Fault> {
    if !info.sign_in {
        return Ok(None);
    }
    signin::sign_in(net, info, show).await.map(Some)
}

fn prompt(name: Option<String>, browser: bool) -> impl FnOnce(&signin::Prompt) {
    move |p| {
        let to = name.map_or(String::new(), |n| format!(" to {n}"));
        let opened = browser && signin::open_browser(&p.url);
        let how = if opened {
            "Your browser opens this page; press Allow if it shows the same code"
        } else {
            "Open this page in a browser, on any machine, and press Allow if it shows the same code"
        };
        eprintln!(
            "Sign in{to}. {how}:\n\n  {}\n  Code: {}\n\nWaiting for up to {} minutes. Ctrl-C cancels.",
            p.url,
            p.code,
            p.expires_in.as_secs().div_ceil(60)
        );
    }
}

// ---- open ports ----

/// Ctrl-C, or being told to end.
async fn interrupted() {
    #[cfg(unix)]
    {
        use tokio::signal::unix::{SignalKind, signal};
        if let Ok(mut term) = signal(SignalKind::terminate()) {
            tokio::select! {
                _ = tokio::signal::ctrl_c() => {}
                _ = term.recv() => {}
            }
            return;
        }
    }
    let _ = tokio::signal::ctrl_c().await;
}

fn shown(at: SocketAddr) -> String {
    if at.ip() == store::localhost() { format!("localhost:{}", at.port()) } else { at.to_string() }
}

/// Said after where it is: TCP needs no word.
fn kind(udp: bool) -> &'static str {
    if udp { " (UDP)" } else { "" }
}

/// The terminal's last line shows the traffic and is rewritten in place;
/// everything else scrolls above it.
struct Screen {
    live: String,
    tty: bool,
}

impl Screen {
    fn clear(&mut self) {
        if !self.live.is_empty() {
            // Spaces, not an escape sequence: old Windows consoles print those.
            eprint!("\r{}\r", " ".repeat(self.live.chars().count()));
            self.live.clear();
        }
    }

    fn say(&mut self, text: &str) {
        self.clear();
        eprintln!("{text}");
    }

    fn live(&mut self, text: String) {
        if self.live != text {
            self.clear();
            eprint!("{text}");
            self.live = text;
            let _ = std::io::stderr().flush();
        }
    }
}

/// The sign-in and whether it is on disk. None: the service is public.
type SignedIn = Result<Option<(Session, bool)>, Fault>;

struct Port {
    entry: Saved,
    address: Address,
    tunnel: Tunnel,
    last: State,
    note: Option<Fault>,
    announced: bool,
    asked: bool,
}

/// Opens the ports and tells what becomes of them until Ctrl-C. Alone: a port
/// that fails, or a sign-in that is denied, ends it.
async fn serve(entries: Vec<(Address, Saved)>, store: Store, settings: &Settings, browser: bool, alone: bool) -> Result<ExitCode, Stop> {
    let several = entries.len() > 1;
    if store::machine_token()?.is_some() && several {
        eprintln!("{} is for one service, so it is left out here. Use it with one address at a time.", store::TOKEN_VAR);
    }
    let mut screen = Screen { live: String::new(), tty: std::io::stderr().is_terminal() };
    let (tx, mut news) = mpsc::unbounded_channel::<(usize, Status)>();
    let mut ports = Vec::new();
    for (i, (address, entry)) in entries.into_iter().enumerate() {
        if !entry.bind.is_loopback() {
            screen.say(&format!("{}: --bind {} lets other machines on your network use this port, with your sign-in.", entry.name, entry.bind));
        }
        let (s, a) = (store.clone(), address.clone());
        let tunnel = Tunnel::start(
            &tokio::runtime::Handle::current(),
            Options {
                address: address.clone(),
                port: entry.port,
                udp: entry.udp,
                bind: entry.bind,
                ca: entry.ca.clone(),
                settings: settings.clone(),
                token: Arc::new(move || if several { s.saved_token(&a) } else { s.token(&a) }),
            },
        );
        let (mut status, tx) = (tunnel.subscribe(), tx.clone());
        tokio::spawn(async move {
            loop {
                let s = status.borrow_and_update().clone();
                if tx.send((i, s)).is_err() || status.changed().await.is_err() {
                    break;
                }
            }
        });
        ports.push(Port { entry, address, tunnel, last: State::Opening, note: None, announced: false, asked: false });
    }
    let mut failed = 0;
    let mut waiting = VecDeque::new();
    let mut signing: JoinSet<(usize, SignedIn)> = JoinSet::new();
    let newer = {
        let settings = settings.clone();
        let store = store.clone();
        async move { update::check(&store, &settings).await }
    };
    tokio::pin!(newer);
    let mut looked = false;
    let end = interrupted();
    tokio::pin!(end);
    let mut tick = tokio::time::interval(Duration::from_secs(1));

    let done = loop {
        if signing.is_empty()
            && let Some(i) = waiting.pop_front()
        {
            // One at a time: two pages and two codes at once are easy to mix up.
            let (p, store, settings) = (&ports[i] as &Port, store.clone(), settings.clone());
            let (address, ca, show) = (p.address.clone(), p.entry.ca.clone(), prompt(Some(p.entry.name.clone()), browser));
            signing.spawn(async move {
                let r = async {
                    let (net, info) = reach(&address, ca.as_deref(), &settings).await?;
                    let Some(s) = sign_in(&net, &info, show).await? else { return Ok(None) };
                    let kept = store.keep_session(&net.address, s.clone())?;
                    Ok(Some((s, kept)))
                };
                (i, r.await)
            });
        }
        tokio::select! {
            () = &mut end => break Ok(()),
            Some((i, s)) = news.recv() => {
                let p = &mut ports[i];
                if let State::Failed(f) = &s.state {
                    if alone {
                        break Err(f.clone());
                    }
                    if p.last != s.state {
                        failed += 1;
                        screen.say(&format!("{}: {f}", p.entry.name));
                        p.last = s.state;
                    }
                    if failed == ports.len() {
                        break Ok(());
                    }
                    continue;
                }
                if s.udp && !p.entry.udp {
                    // Saved while Kild could not be reached. That it is not written down costs a moment at the next start, no more.
                    p.entry.udp = true;
                    let key = p.entry.address.as_str();
                    if store.load().is_ok_and(|c| c.addresses.iter().any(|a| a.address == key)) {
                        let _ = store.update(|c| {
                            c.addresses.iter_mut().filter(|a| a.address == key).for_each(|a| a.udp = true);
                            Ok(())
                        });
                    }
                }
                if tell(p, &s, &mut screen) {
                    waiting.push_back(i);
                }
            }
            Some(r) = signing.join_next() => {
                let Ok((i, r)) = r else { continue };
                let p = &ports[i];
                match r {
                    Ok(s) => {
                        screen.say(&match s {
                            None => "It is public after all.".into(),
                            Some((s, true)) => format!("Signed in{}. It lasts {}.", by(&s), lasts(&s)),
                            Some((s, false)) => format!("Signed in{} until kild-tcp ends. To keep it longer: kild-tcp login {}", by(&s), p.address),
                        });
                        p.tunnel.recheck();
                    }
                    Err(f) if alone => break Err(f),
                    Err(f) => screen.say(&format!("{}: {f}\n  To try again: kild-tcp login {}", p.entry.name, p.address)),
                }
            }
            v = &mut newer, if !looked => {
                looked = true;
                if let Some(v) = v {
                    screen.say(&format!("kild-tcp {v} is out; this is {}. Download it from the address's popover in Kild.", version()));
                }
            }
            _ = tick.tick(), if screen.tty => {
                let (mut open, mut sent, mut received, mut dropped) = (0, 0, 0, 0);
                for p in &ports {
                    let (s, r) = p.tunnel.traffic();
                    open += p.tunnel.status().open;
                    sent += s;
                    received += r;
                    dropped += p.tunnel.dropped();
                }
                if open > 0 || sent + received + dropped > 0 {
                    let lost = if dropped > 0 { format!(" · {dropped} dropped") } else { String::new() };
                    screen.live(format!("  {open} open · {} sent · {} received{lost}", human(sent), human(received)));
                }
            }
        }
    };
    screen.clear();
    for p in ports {
        p.tunnel.stop().await;
    }
    done?;
    Ok(if failed > 0 { ExitCode::FAILURE } else { ExitCode::SUCCESS })
}

/// Says what changed about a port. True: it wants a sign-in now.
fn tell(p: &mut Port, s: &Status, screen: &mut Screen) -> bool {
    let name = &p.entry.name;
    if s.note != p.note {
        p.note.clone_from(&s.note);
        if let Some(f) = &s.note {
            screen.say(&format!("{name}: {f}"));
        }
    }
    if s.state == p.last {
        return false;
    }
    let before = std::mem::replace(&mut p.last, s.state.clone());
    let mut ask = false;
    if let State::SignInNeeded(_) = s.state {
        ask = !std::mem::replace(&mut p.asked, true);
    }
    if !p.announced
        && !ask
        && let Some(at) = s.local
        && s.state != State::Opening
    {
        p.announced = true;
        screen.clear();
        out(&if std::io::stdout().is_terminal() {
            format!("{name} is on {}{}", shown(at), kind(s.udp))
        } else {
            format!("{name}\t{}\t{}", shown(at), p.address)
        });
    } else if s.state == State::Listening
        && let State::Down(f) = before
    {
        screen.say(&format!("{name} {}.", if f.service.is_some_and(Service::coming) { "is up" } else { "works again" }));
    }
    match &s.state {
        State::Down(f) => screen.say(&format!("{name}: {f}")),
        State::SignInNeeded(f) if !ask => screen.say(&format!("{name}: {f}")),
        _ => {}
    }
    ask
}

#[cfg(test)]
mod tests {
    use super::*;

    fn args(a: &[&str]) -> Result<Args, Stop> {
        parse(lexopt::Parser::from_args(a))
    }

    fn usage(a: &[&str]) -> String {
        match args(a) {
            Err(Stop::Usage(m)) => m,
            _ => panic!("{a:?} was taken"),
        }
    }

    #[test]
    fn arguments() {
        let a = args(&["https://a.example.com", "--port=5433", "--bind", "[::1]", "--no-browser"]).ok().unwrap();
        assert_eq!((a.words.len(), a.port, a.bind.unwrap().is_ipv6(), a.no_browser), (1, Some(5433), true, true));
        assert!(usage(&["a", "--prot", "1"]).contains("Did you mean --port?"));
        assert!(usage(&["a", "--port", "0"]).contains("not a port"));
        assert!(usage(&["a", "--port", "70000"]).contains("not a port"));
        assert!(usage(&["a", "--bind", "0.0.0.0:80"]).contains("--port"));
        let m = usage(&["a", "--token", "kat_secret"]);
        assert!(m.contains("KILD_TCP_TOKEN") && !m.contains("kat_secret"));
        assert_eq!(nearest("lgoin", COMMANDS.iter().map(|c| c.name)), Some("login"));
        assert_eq!(nearest("production", COMMANDS.iter().map(|c| c.name)), None);
    }

    #[test]
    fn help_is_complete() {
        for c in &COMMANDS {
            for f in c.flags {
                assert!(c.help.contains(&format!("--{f}")), "{} --{f}", c.name);
            }
        }
    }
}
