//! A notice that a newer kild-tcp is out. It never installs anything, never
//! holds anything up, and says nothing when it can't find out.

use crate::address::{Address, split_port};
use crate::net::Net;
use crate::proxy;
use crate::store::{Settings, Store};
use crate::{unix_now, version};
use semver::Version;
use serde::{Deserialize, Serialize};

const FILE: &str = "update.json";
const DAY: u64 = 86_400;

/// Where the releases are, baked in by the release build; none: no check.
const DOWNLOADS: Option<&str> = option_env!("KILD_DOWNLOAD_URL");

#[derive(Default, Serialize, Deserialize)]
#[serde(default)]
struct Last {
    checked: u64,
    newest: String,
}

/// The newer version to tell about, if there is one. The network is asked at
/// most once a day; in between it remembers. Run it beside other work.
pub async fn check(store: &Store, settings: &Settings) -> Option<String> {
    let off = std::env::var("KILD_TCP_NO_UPDATE_CHECK").is_ok_and(|v| !v.is_empty() && v != "0");
    if off || !settings.update_check {
        return None;
    }
    check_at(DOWNLOADS?, version(), store, settings).await
}

/// Where to download a version for this machine; none in a build that does not
/// know where the releases are. The names are scripts/package-kild-tcp.sh's.
pub fn download(version: &str) -> Option<String> {
    download_at(DOWNLOADS?, version, std::env::consts::OS, std::env::consts::ARCH)
}

fn download_at(base: &str, version: &str, os: &str, arch: &str) -> Option<String> {
    let (os, ext) = match os {
        "windows" => ("windows", "zip"),
        "macos" => ("darwin", "tar.gz"),
        "linux" => ("linux", "tar.gz"),
        _ => return None,
    };
    let arch = match arch {
        "x86_64" => "amd64",
        "aarch64" => "arm64",
        _ => return None,
    };
    Some(format!("{}/v{version}/kild-tcp_{version}_{os}_{arch}.{ext}", base.trim_end_matches('/')))
}

async fn check_at(base: &str, current: &str, store: &Store, settings: &Settings) -> Option<String> {
    let current = Version::parse(current.trim_start_matches('v')).ok()?; // dev is none
    let last: Last = store.read(FILE).unwrap_or_default();
    let now = unix_now();
    // A time in the future is a clock that was set back since.
    if last.checked <= now && now - last.checked < DAY {
        return newer(&current, &last.newest);
    }
    // Written first, so a machine that is offline asks once a day too.
    store
        .modify(FILE, |l: &mut Last| {
            l.checked = now;
            Ok(())
        })
        .ok()?;
    let (net, path) = {
        let (base, channel, settings) = (base.to_owned(), channel(&current), settings.clone());
        tokio::task::spawn_blocking(move || way(&base, channel, &settings)).await.ok()??
    };
    let r = net.get(&path).await.ok().filter(|r| r.status == 200)?;
    let newest = Version::parse(std::str::from_utf8(&r.body).ok()?.trim().trim_start_matches('v')).ok()?.to_string();
    let _ = store.modify(FILE, |l: &mut Last| {
        l.newest.clone_from(&newest);
        Ok(())
    });
    newer(&current, &newest)
}

fn way(base: &str, channel: &str, settings: &Settings) -> Option<(Net, String)> {
    let (secure, rest) = match base.split_once("://")? {
        ("https", r) => (true, r),
        ("http", r) => (false, r),
        _ => return None,
    };
    let (authority, path) = rest.split_once('/').unwrap_or((rest, ""));
    let (host, port) = split_port(authority, if secure { 443 } else { 80 })?;
    let at = Address { secure, host: host.to_owned(), port, base: String::new() };
    let path = format!("/{path}").trim_end_matches('/').to_owned() + "/" + channel + ".txt";
    let short = Settings { connect_timeout: 5, request_timeout: 5, ..settings.clone() };
    Some((Net::with(&at, None, proxy::detect(secure).ok()?, &short).ok()?, path))
}

/// The channel a version is from, as core/update has it (Version.Channel).
fn channel(v: &Version) -> &'static str {
    match v.pre.as_str() {
        "" => "stable",
        p if p.starts_with("nightly") => "nightly",
        _ => "beta",
    }
}

fn newer(current: &Version, newest: &str) -> Option<String> {
    let n = Version::parse(newest).ok()?;
    n.cmp_precedence(current).is_gt().then(|| n.to_string())
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::store::tests::Temp;
    use tokio::io::{AsyncReadExt, AsyncWriteExt};

    #[test]
    fn channels_and_versions() {
        for (v, want) in [("1.2.3", "stable"), ("1.2.3-nightly.20261213", "nightly"), ("1.2.3-beta.1", "beta"), ("1.2.3-rc.1", "beta")] {
            assert_eq!(channel(&Version::parse(v).unwrap()), want);
        }
        let v = Version::parse("0.2.0-beta.2").unwrap();
        for (other, is) in [("0.2.0-beta.11", true), ("0.2.0", true), ("0.2.0-beta.2", false), ("0.2.0-beta.2+x", false), ("0.1.9", false), ("<html>", false)] {
            assert_eq!(newer(&v, other).is_some(), is, "{other}");
        }
    }

    #[test]
    fn downloads() {
        let at = |os, arch| download_at("https://dl.example.com/", "0.9.0", os, arch);
        assert_eq!(at("macos", "aarch64").unwrap(), "https://dl.example.com/v0.9.0/kild-tcp_0.9.0_darwin_arm64.tar.gz");
        assert_eq!(at("windows", "x86_64").unwrap(), "https://dl.example.com/v0.9.0/kild-tcp_0.9.0_windows_amd64.zip");
        assert_eq!((at("freebsd", "x86_64"), at("linux", "riscv64")), (None, None));
    }

    #[tokio::test]
    async fn asks_once_a_day() {
        let t = Temp::new();
        let store = Store::at(&t.0);
        let l = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let base = format!("http://{}/kild", l.local_addr().unwrap());
        let server = tokio::spawn(async move {
            let (mut c, _) = l.accept().await.unwrap();
            let mut buf = vec![0; 4096];
            let n = c.read(&mut buf).await.unwrap();
            c.write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 6\r\n\r\n0.9.0\n").await.unwrap();
            String::from_utf8_lossy(&buf[..n]).into_owned()
        });
        let s = Settings::default();
        assert_eq!(check_at(&base, "dev", &store, &s).await, None);
        assert_eq!(check_at(&base, "0.8.0", &store, &s).await.as_deref(), Some("0.9.0"));
        assert!(server.await.unwrap().starts_with("GET /kild/stable.txt HTTP/1.1\r\n"));
        // The server is gone: these come from what was remembered.
        assert_eq!(check_at(&base, "0.8.0", &store, &s).await.as_deref(), Some("0.9.0"));
        assert_eq!(check_at(&base, "0.9.0", &store, &s).await, None);
        store
            .modify(FILE, |l: &mut Last| {
                l.checked = u64::MAX;
                Ok(())
            })
            .unwrap();
        assert_eq!(check_at(&base, "0.8.0", &store, &s).await, None, "asked again, nobody there");
    }
}
