//! Which HTTP proxy leads out: HTTPS_PROXY and NO_PROXY, then the system's
//! own setting (Windows' Internet Settings, macOS' network settings).
//! shortcut: no PAC scripts, which need a JavaScript engine; set HTTPS_PROXY where one is used.

use crate::address::split_port;
use crate::{Fault, Secret};
use data_encoding::BASE64;

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Proxy {
    pub host: String,
    pub port: u16,
    /// Proxy-Authorization, from the URL's user and password.
    pub auth: Option<Secret>,
}

/// The proxy setting of this machine.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Settings {
    pub proxy: Option<Proxy>,
    /// Hosts reached directly: example.com (and its subdomains), .example.com, *.example.com, *.
    pub direct: Vec<String>,
}

fn unescape(s: &str) -> String {
    let b = s.as_bytes();
    let mut out = Vec::with_capacity(b.len());
    let mut i = 0;
    while i < b.len() {
        match (b[i], b.get(i + 1..i + 3).and_then(|h| std::str::from_utf8(h).ok()).and_then(|h| u8::from_str_radix(h, 16).ok())) {
            (b'%', Some(v)) => {
                out.push(v);
                i += 3;
            }
            (c, _) => {
                out.push(c);
                i += 1;
            }
        }
    }
    String::from_utf8_lossy(&out).into_owned()
}

/// Reads http://user:password@proxy:3128, or proxy:3128.
pub fn parse(url: &str) -> Result<Proxy, Fault> {
    let shown = url.rsplit_once('@').map_or(url, |(_, h)| h); // never the password
    let bad = |why: &str| {
        Fault::new(
            format!("The proxy {shown:?} can't be used"),
            why,
            "Set HTTPS_PROXY to an HTTP proxy, e.g. HTTPS_PROXY=http://proxy.example.com:3128, or name this host in NO_PROXY.",
        )
    };
    let rest = match url.split_once("://") {
        Some(("http", r)) => r,
        Some((s, _)) => return Err(bad(&format!("kild-tcp goes through HTTP proxies only, not {s}."))),
        None => url,
    };
    let rest = rest.split('/').next().unwrap_or_default();
    let (user, authority) = rest.rsplit_once('@').map_or((None, rest), |(u, h)| (Some(u), h));
    let (host, port) = split_port(authority, 80).filter(|(h, _)| !h.is_empty()).ok_or_else(|| bad("It is not host:port."))?;
    let auth = user.map(|u| {
        let (name, pass) = u.split_once(':').unwrap_or((u, ""));
        Secret::new(format!("Basic {}", BASE64.encode(format!("{}:{}", unescape(name), unescape(pass)).as_bytes())))
    });
    Ok(Proxy { host: host.to_owned(), port, auth })
}

fn list(s: &str) -> Vec<String> {
    s.split([',', ';']).map(|h| h.trim().to_ascii_lowercase()).filter(|h| !h.is_empty()).collect()
}

/// Reads the environment (var: std::env::var). None: it says nothing.
pub fn from_env(var: impl Fn(&str) -> Option<String>, secure: bool) -> Result<Option<Settings>, Fault> {
    let get = |names: &[&str]| names.iter().filter_map(|n| var(n)).find(|v| !v.trim().is_empty());
    let direct = list(&get(&["NO_PROXY", "no_proxy"]).unwrap_or_default());
    let names: &[&str] =
        if secure { &["HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"] } else { &["http_proxy", "HTTP_PROXY", "ALL_PROXY", "all_proxy"] };
    match get(names) {
        Some(url) => Ok(Some(Settings { proxy: Some(parse(url.trim())?), direct })),
        None if !direct.is_empty() => Ok(Some(Settings { proxy: None, direct })),
        None => Ok(None),
    }
}

impl Settings {
    /// The proxy for a host; None: straight there.
    pub fn for_host(&self, host: &str) -> Option<&Proxy> {
        let p = self.proxy.as_ref()?;
        if crate::address::loopback(host) {
            return None;
        }
        let direct = self.direct.iter().any(|d| {
            if d == "*" {
                return true;
            }
            if d == "<local>" {
                return !host.contains('.');
            }
            let d = split_port(d, 0).map_or(d.as_str(), |(h, _)| h);
            let d = d.trim_start_matches('*').trim_start_matches('.');
            !d.is_empty() && (host == d || host.strip_suffix(d).is_some_and(|h| h.ends_with('.')))
        });
        if direct { None } else { Some(p) }
    }
}

/// Reads `reg query` of Windows' Internet Settings.
pub fn parse_windows(out: &str, secure: bool) -> Settings {
    let value = |name: &str| {
        out.lines().find_map(|l| {
            let mut w = l.split_whitespace();
            (w.next()? == name).then(|| w.next().map(|_| w.collect::<Vec<_>>().join(" ")))?
        })
    };
    if value("ProxyEnable").as_deref() != Some("0x1") {
        return Settings::default();
    }
    let server = value("ProxyServer").unwrap_or_default();
    let want = if secure { "https=" } else { "http=" };
    let one = if server.contains('=') { server.split(';').find_map(|p| p.trim().strip_prefix(want)).unwrap_or_default() } else { server.as_str() };
    Settings { proxy: parse(one).ok(), direct: list(&value("ProxyOverride").unwrap_or_default()) }
}

/// Reads `scutil --proxy` (macOS).
pub fn parse_macos(out: &str, secure: bool) -> Settings {
    let value = |name: String| out.lines().find_map(|l| l.trim().strip_prefix(name.as_str())?.strip_prefix(" : ").map(str::to_owned));
    let k = if secure { "HTTPS" } else { "HTTP" };
    if value(format!("{k}Enable")).as_deref() != Some("1") {
        return Settings::default();
    }
    let proxy = value(format!("{k}Proxy")).and_then(|h| parse(&format!("{h}:{}", value(format!("{k}Port")).unwrap_or_else(|| "80".into()))).ok());
    let direct = out
        .split_once("ExceptionsList")
        .and_then(|(_, r)| r.split_once('}'))
        .map(|(l, _)| {
            l.lines().filter_map(|l| l.split_once(" : ")).filter(|(i, _)| i.trim().parse::<u32>().is_ok()).map(|(_, v)| v.trim().to_ascii_lowercase()).collect()
        })
        .unwrap_or_default();
    Settings { proxy, direct }
}

#[cfg(windows)]
fn system(secure: bool) -> Settings {
    use std::os::windows::process::CommandExt;
    let out = std::process::Command::new(crate::system32("reg.exe"))
        .args(["query", r"HKCU\Software\Microsoft\Windows\CurrentVersion\Internet Settings"])
        .creation_flags(0x0800_0000) // CREATE_NO_WINDOW: the window must not flash a console
        .output();
    out.map(|o| parse_windows(&String::from_utf8_lossy(&o.stdout), secure)).unwrap_or_default()
}

#[cfg(target_os = "macos")]
fn system(secure: bool) -> Settings {
    let out = std::process::Command::new("/usr/sbin/scutil").arg("--proxy").output();
    out.map(|o| parse_macos(&String::from_utf8_lossy(&o.stdout), secure)).unwrap_or_default()
}

#[cfg(not(any(windows, target_os = "macos")))]
fn system(_secure: bool) -> Settings {
    Settings::default() // desktops there hand the setting to programs as HTTPS_PROXY
}

/// This machine's setting for addresses that are (not) https.
pub fn detect(secure: bool) -> Result<Settings, Fault> {
    let env = from_env(|n| std::env::var(n).ok(), secure)?.unwrap_or_default();
    if env.proxy.is_some() {
        return Ok(env);
    }
    let mut out = system(secure);
    out.direct.extend(env.direct); // NO_PROXY alone narrows the system's setting
    Ok(out)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn urls() {
        let p = parse("http://ana:p%40ss@proxy.example.com:3128/").unwrap();
        assert_eq!((p.host.as_str(), p.port), ("proxy.example.com", 3128));
        assert_eq!(p.auth.unwrap().expose(), format!("Basic {}", BASE64.encode(b"ana:p@ss")));
        assert_eq!(parse("proxy:8080").unwrap(), Proxy { host: "proxy".into(), port: 8080, auth: None });
        for bad in ["socks5://ana:secret@proxy:1080", "http://", "http://ana:secret@proxy:x"] {
            let e = parse(bad).unwrap_err().to_string();
            assert!(e.contains("HTTPS_PROXY") && !e.contains("secret"), "{e}");
        }
    }

    #[test]
    fn environment() {
        let env = |vars: &'static [(&'static str, &'static str)]| move |n: &str| vars.iter().find(|(k, _)| *k == n).map(|(_, v)| (*v).to_owned());
        assert_eq!(from_env(env(&[("HTTPS_PROXY", " ")]), true).unwrap(), None);
        let s = from_env(env(&[("https_proxy", "http://proxy:3128"), ("NO_PROXY", "internal.example.com, .corp,10.0.0.1:80")]), true).unwrap().unwrap();
        for (host, through) in [
            ("kild.example.com", true),
            ("internal.example.com", false),
            ("a.internal.example.com", false),
            ("notinternal.example.com", true),
            ("x.corp", false),
            ("10.0.0.1", false),
            ("localhost", false),
            ("127.0.0.1", false),
        ] {
            assert_eq!(s.for_host(host).is_some(), through, "{host}");
        }
        assert!(from_env(env(&[("HTTPS_PROXY", "http://proxy:3128")]), false).unwrap().is_none(), "http addresses have their own variable");
        assert!(from_env(env(&[("NO_PROXY", "*"), ("ALL_PROXY", "proxy:1")]), true).unwrap().unwrap().for_host("a.example.com").is_none());
    }

    #[test]
    fn windows_settings() {
        let out = "\r\nHKEY_CURRENT_USER\\Software\\...\r\n    ProxyEnable    REG_DWORD    0x1\r\n    ProxyServer    REG_SZ    http=web:80;https=secure:3128\r\n    ProxyOverride    REG_SZ    *.corp.example;<local>\r\n";
        let s = parse_windows(out, true);
        assert_eq!(s.for_host("kild.example.com").unwrap().host, "secure");
        assert!(s.for_host("intranet").is_none() && s.for_host("a.corp.example").is_none());
        assert_eq!(parse_windows(&out.replace("http=web:80;https=secure:3128", "one:8080"), true).proxy.unwrap().port, 8080);
        assert_eq!(parse_windows(&out.replace("0x1", "0x0"), true), Settings::default());
    }

    #[test]
    fn macos_settings() {
        let out = "<dictionary> {\n  ExceptionsList : <array> {\n    0 : *.local\n    1 : 169.254/16\n  }\n  HTTPSEnable : 1\n  HTTPSPort : 3128\n  HTTPSProxy : proxy.example.com\n}\n";
        let s = parse_macos(out, true);
        assert_eq!(s.for_host("kild.example.com").unwrap(), &Proxy { host: "proxy.example.com".into(), port: 3128, auth: None });
        assert!(s.for_host("printer.local").is_none());
        assert_eq!(parse_macos(out, false), Settings::default());
    }
}
