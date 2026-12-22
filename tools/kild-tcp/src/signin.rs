//! Signing in through the browser: the device grant (RFC 8628) on the
//! address itself.

use crate::net::{Info, Net, own_path};
use crate::store::{Session, TOKEN_VAR};
use crate::{Fault, Kind, Secret, clean, unix_now};
use serde::Deserialize;
use std::process::{Command, Stdio};
use std::time::Duration;
use tokio::time::{Instant, sleep, timeout_at};

/// What to show while a sign-in waits.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Prompt {
    /// The page to open, on the address's own origin.
    pub url: String,
    /// The code the page shows too (RFC 8628 §3.3.1: always display it).
    pub code: String,
    pub expires_in: Duration,
}

#[derive(Deserialize)]
struct Device {
    device_code: String,
    user_code: String,
    verification_uri_complete: String,
    expires_in: u64,
    #[serde(default = "five")]
    interval: u64,
}

fn five() -> u64 {
    5 // RFC 8628 §3.2, when the server names none
}

#[derive(Deserialize, Default)]
#[serde(default)]
struct Refusal {
    error: String,
    error_description: String,
}

/// Signs in: asks for a code, hands it to `show`, and waits until someone
/// allowed or denied it. Dropping the future cancels; the code then expires
/// by itself. The caller saves the session.
pub async fn sign_in(net: &Net, info: &Info, show: impl FnOnce(&Prompt)) -> Result<Session, Fault> {
    let Some(grant) = &info.grant else {
        return Err(Fault::new(
            format!("{} has no sign-in for kild-tcp", info.name),
            "Its access policy lets in machine tokens only.",
            format!("Ask its owner for a machine token and set {TOKEN_VAR}=kat_…"),
        ));
    };
    let name = machine_name();
    let os = match std::env::consts::OS {
        "windows" => "Windows",
        "macos" => "macOS",
        "linux" => "Linux",
        o => o,
    };
    let r = net.post(&grant.device, &[("client_id", "kild-tcp"), ("name", &name), ("os", os)]).await?;
    if r.status != 200 {
        return Err(start_refused(&info.name, r.status, &r.body));
    }
    let strange = || Fault::new("The sign-in could not start", "Kild's answer makes no sense to kild-tcp.", "Update kild-tcp and try again.");
    let d: Device = serde_json::from_slice(&r.body).map_err(|_| strange())?;
    let url = own_page(&net.address.origin(), &d.verification_uri_complete).ok_or_else(strange)?;
    let life = Duration::from_secs(d.expires_in.clamp(1, 3600));
    let end = Instant::now() + life;
    show(&Prompt { url, code: clean(&d.user_code, 20), expires_in: life });

    let mut wait = Duration::from_secs(d.interval.clamp(1, 60));
    let form = [("grant_type", "urn:ietf:params:oauth:grant-type:device_code"), ("device_code", d.device_code.as_str())];
    let poll = async {
        loop {
            sleep(wait).await;
            match net.post(&grant.token, &form).await {
                Ok(r) => match read_token(r.status, &r.body, unix_now()) {
                    Poll::Done(s) => return Ok(s),
                    Poll::Fail(f) => return Err(f),
                    Poll::Wait => {}
                    Poll::Slower => wait += Duration::from_secs(5),
                },
                // RFC 8628 §3.5: back off when the network fails.
                Err(f) if f.kind == Kind::Retry => wait = (wait * 2).min(Duration::from_secs(60)),
                Err(f) => return Err(f),
            }
        }
    };
    timeout_at(end, poll).await.unwrap_or_else(|_| Err(too_late()))
}

fn too_late() -> Fault {
    Fault::new("Nobody allowed the sign-in in time", "The code expired.", "Start again, and press Allow in the browser before it does.")
}

fn start_refused(service: &str, status: u16, body: &[u8]) -> Fault {
    let r: Refusal = serde_json::from_slice(body).unwrap_or_default();
    let why = |own: &str| Some(clean(&r.error_description, 400)).filter(|d| !d.is_empty()).unwrap_or_else(|| own.to_owned());
    match r.error.as_str() {
        "not_needed" => Fault::new(format!("{service} needs no sign-in"), why("It is public."), "Connect without signing in."),
        "unauthorized_client" => Fault::new(
            format!("{service} has no sign-in for kild-tcp"),
            why("Its access policy lets in machine tokens only."),
            format!("Set {TOKEN_VAR} to a machine token."),
        ),
        "temporarily_unavailable" => {
            Fault::new("The sign-in could not start", why("Too many sign-ins are waiting."), "Try again in a minute.").kind(Kind::Retry)
        }
        "" if matches!(status, 401 | 403 | 404 | 410 | 429 | 500..=599) => crate::wire::refused(status, body),
        _ => Fault::new("The sign-in could not start", why(&format!("Kild answered {status}.")), "Try again, or ask the service's owner."),
    }
}

enum Poll {
    Done(Session),
    Fail(Fault),
    Wait,
    Slower,
}

fn read_token(status: u16, body: &[u8], now: u64) -> Poll {
    #[derive(Deserialize)]
    struct Grant {
        access_token: Secret,
        expires_in: u64,
        #[serde(default)]
        account: String,
    }
    if status == 200 {
        return match serde_json::from_slice::<Grant>(body) {
            Ok(g) if g.access_token.fits_header() => {
                Poll::Done(Session { token: g.access_token, account: clean(&g.account, 100), expires: now.saturating_add(g.expires_in) })
            }
            _ => Poll::Fail(Fault::new("The sign-in failed", "Kild's answer makes no sense to kild-tcp.", "Update kild-tcp and try again.")),
        };
    }
    let r: Refusal = serde_json::from_slice(body).unwrap_or_default();
    match r.error.as_str() {
        "authorization_pending" => Poll::Wait,
        "slow_down" => Poll::Slower,
        "access_denied" => Poll::Fail(Fault::new("The sign-in was denied", "Someone pressed Deny in the browser.", "Start again if that was a mistake.")),
        "expired_token" => Poll::Fail(too_late()),
        // A router's rate limit, or Kild restarting: the code may still be good.
        "" if status == 429 || status >= 500 => Poll::Slower,
        _ => {
            let why = Some(clean(&r.error_description, 400)).filter(|d| !d.is_empty()).unwrap_or_else(|| format!("Kild answered {status}."));
            Poll::Fail(Fault::new("The sign-in failed", why, "Start again."))
        }
    }
}

/// The sign-in page on the address's own origin: only the path and query of
/// what the server named, so an answer can't send people elsewhere.
fn own_page(origin: &str, uri: &str) -> Option<String> {
    let (scheme, rest) = uri.split_once("://")?;
    if !scheme.eq_ignore_ascii_case("https") && !scheme.eq_ignore_ascii_case("http") {
        return None;
    }
    let path = &rest[rest.find('/')?..];
    own_path(path).then(|| format!("{origin}{path}"))
}

/// What the sign-in page calls this machine.
fn machine_name() -> String {
    let run = || Some(String::from_utf8_lossy(&Command::new("hostname").stdin(Stdio::null()).output().ok()?.stdout).into_owned());
    let name = std::env::var("COMPUTERNAME")
        .ok()
        .or_else(|| std::fs::read_to_string("/proc/sys/kernel/hostname").ok())
        .or_else(|| if cfg!(unix) { run() } else { None });
    clean(&name.unwrap_or_default(), 60)
}

/// Opens a page in the person's browser, without a shell. False: there is
/// none to open here (a server, an SSH session).
pub fn open_browser(url: &str) -> bool {
    #[cfg(windows)]
    let mut cmd = {
        use std::os::windows::process::CommandExt;
        let mut c = Command::new(crate::system32("rundll32.exe"));
        c.arg("url.dll,FileProtocolHandler").creation_flags(0x0800_0000); // CREATE_NO_WINDOW
        c
    };
    #[cfg(target_os = "macos")]
    let mut cmd = Command::new("/usr/bin/open");
    #[cfg(not(any(windows, target_os = "macos")))]
    let mut cmd = {
        // Without a display xdg-open would start a text browser in this terminal.
        if std::env::var_os("DISPLAY").is_none() && std::env::var_os("WAYLAND_DISPLAY").is_none() {
            return false;
        }
        Command::new("xdg-open")
    };
    let child = cmd.arg(url).stdin(Stdio::null()).stdout(Stdio::null()).stderr(Stdio::null()).spawn();
    child.is_ok_and(|mut c| {
        std::thread::spawn(move || c.wait()); // no zombie while kild-tcp runs on
        true
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn the_page_stays_on_the_address() {
        let own = |uri: &str| own_page("https://pg.example.com", uri);
        assert_eq!(own("http://evil.example.org/.kild/authorize?code=AB-CD").unwrap(), "https://pg.example.com/.kild/authorize?code=AB-CD");
        for bad in [
            "javascript://x/%0aalert(1)",
            "file:///etc/passwd",
            "https://pg.example.com",
            "https://a//evil.example.org",
            "https://a/x\r\ny",
            "https://a/x\u{1b}[2J",
            "https://a/x\" & calc",
            "/x",
            "",
        ] {
            assert_eq!(own(bad), None, "{bad:?}");
        }
    }

    #[test]
    fn answers_to_a_poll() {
        let Poll::Done(s) = read_token(200, br#"{"access_token":"abc","token_type":"Bearer","expires_in":60,"account":"ana\u001b[2J"}"#, 100) else { panic!() };
        assert_eq!((s.expires, s.account.as_str(), s.token.expose()), (160, "ana[2J", "abc"));
        assert!(matches!(read_token(200, br#"{"access_token":"a\r\nX: y","expires_in":60}"#, 0), Poll::Fail(_)));
        assert!(matches!(read_token(200, br#"{"access_token":"a","expires_in":18446744073709551615}"#, 9), Poll::Done(s) if s.expires == u64::MAX));
        assert!(matches!(read_token(400, br#"{"error":"authorization_pending"}"#, 0), Poll::Wait));
        assert!(matches!(read_token(400, br#"{"error":"slow_down"}"#, 0), Poll::Slower));
        assert!(matches!(read_token(502, b"<html>", 0), Poll::Slower));
        for (code, says) in [("access_denied", "denied"), ("expired_token", "in time"), ("invalid_request", "failed")] {
            assert!(matches!(read_token(400, format!(r#"{{"error":"{code}"}}"#).as_bytes(), 0), Poll::Fail(f) if f.what.contains(says)), "{code}");
        }
        assert!(start_refused("pg", 400, br#"{"error":"not_needed"}"#).what.contains("needs no sign-in"));
        assert!(start_refused("pg", 400, br#"{"error":"unauthorized_client"}"#).fix.contains(TOKEN_VAR));
        assert_eq!(start_refused("pg", 502, b"").kind, Kind::Retry);
    }
}
