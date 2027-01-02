//! kild-tcp.v1: one WebSocket per TCP connection. Every message is binary, a
//! type byte and then the payload. core/tcphttp/wire.go is the other side;
//! both are tested against testdata/protocol.json. kild-udp.v1 is the same with
//! one WebSocket per program's socket, a whole datagram a message, and no END.

use crate::net::Up;
use crate::{Fault, Kind, Service, clean};

pub const SUBPROTOCOL: &str = "kild-tcp.v1";
pub const SUBPROTOCOL_UDP: &str = "kild-udp.v1";

/// The payload is the stream's next bytes.
pub const DATA: u8 = 0x00;
/// No more bytes this way (TCP half-close). No payload.
pub const END: u8 = 0x01;

/// The largest message either side must accept.
pub const MAX_MESSAGE: usize = (1 << 20) + 1;

/// How many bytes one message sent here carries.
pub const CHUNK: usize = 64 << 10;

pub mod close {
    pub const DONE: u16 = 1000;
    pub const PROTOCOL: u16 = 1002;
    pub const RESTARTING: u16 = 1012;
    pub const ACCESS: u16 = 4001;
    pub const TARGET: u16 = 4002;
    pub const DISABLED: u16 = 4003;
    pub const IDLE: u16 = 4004;
}

#[derive(Debug, PartialEq, Eq)]
pub enum Frame<'a> {
    Data(&'a [u8]),
    End,
}

/// Reads a message; None: not one of this protocol's.
pub fn decode(m: &[u8]) -> Option<Frame<'_>> {
    match m {
        [DATA, rest @ ..] => Some(Frame::Data(rest)),
        [END] => Some(Frame::End),
        _ => None,
    }
}

/// The longest text of an answer that is shown.
const SHOWN: usize = 400;

/// What a close code means to the person using it. None: the connection
/// simply ended.
pub fn closed(code: u16, reason: &str) -> Option<Fault> {
    let reason = clean(reason, SHOWN);
    let or = |s: &str| if reason.is_empty() { s.to_owned() } else { reason.clone() };
    Some(match code {
        close::DONE => return None,
        close::RESTARTING => Fault::new("Kild restarted", or("Its open connections ended."), "Connect again.").kind(Kind::Retry),
        close::ACCESS => Fault::new("Your access ended", or("The service's access policy no longer lets you in."), "Sign in again.").kind(Kind::SignIn),
        close::TARGET => {
            Fault::new("The service does not answer", or("Nothing answers on its port."), "Ask its owner to check that it runs.").kind(Kind::Target)
        }
        close::DISABLED => {
            Fault::new("The address was closed", or("It was switched off or revoked."), "Ask whoever gave it to you for a new one.").kind(Kind::Gone)
        }
        close::IDLE => Fault::new("Closed after being idle", or("Nothing moved on the connection for a long time."), "Connect again.").kind(Kind::Once),
        close::PROTOCOL => Fault::new("Kild did not understand kild-tcp", or("They speak different versions."), "Update kild-tcp."),
        _ => Fault::new("The connection was closed", or(&format!("The other side closed it with code {code}.")), "Connect again.").kind(Kind::Retry),
    })
}

/// What the info document says about the service. Its words are Kild's; ours
/// stand in when it sent none.
pub fn service(state: &str, title: &str, detail: &str) -> Up {
    let s = match state {
        "" => return Up::Unknown,
        "running" | "asleep" => return Up::Yes,
        "starting" => Service::Starting,
        "not_listening" => Service::Silent,
        "waking" => Service::Waking,
        "deploying" => Service::Deploying,
        "no_replica" => Service::NoReplica,
        "paused" => Service::Paused,
        "failed" => Service::Failed,
        "crashed" => Service::Crashed,
        "stopped" => Service::Stopped,
        _ => Service::Other,
    };
    Up::No(down(s, title, detail))
}

/// A service that takes no connections now, in Kild's words.
pub fn down(s: Service, title: &str, detail: &str) -> Fault {
    let or = |given: &str, own: &str| Some(clean(given, SHOWN)).filter(|g| !g.is_empty()).unwrap_or_else(|| own.to_owned());
    Fault::new(or(title, "The service does not answer"), or(detail, "Its page in Kild says why."), "").kind(Kind::Target).service(s)
}

/// The address carries UDP, and its Kild does not know that.
pub fn older() -> Fault {
    Fault::new(
        "This Kild is older than the address",
        "The address carries UDP, and the Kild that runs there now carries only TCP.",
        "Ask its owner to update Kild.",
    )
}

/// What a refusal before the upgrade means: Kild's problem documents, or an
/// answer from a router or proxy in between, which has only its status.
pub fn refused(status: u16, body: &[u8]) -> Fault {
    #[derive(serde::Deserialize, Default)]
    #[serde(default)]
    struct Problem {
        title: String,
        detail: String,
        code: String,
    }
    let p: Problem = serde_json::from_slice(body).unwrap_or_default();
    let ours = !p.code.is_empty();
    let say = |what: &str, why: &str, fix: &str| {
        let or = |given: &str, own: &str| Some(clean(given, SHOWN)).filter(|g| ours && !g.is_empty()).unwrap_or_else(|| own.to_owned());
        // Kild's own detail already says how to fix it.
        Fault::new(or(&p.title, what), or(&p.detail, why), if ours && !p.detail.is_empty() { "" } else { fix })
    };
    match status {
        401 => say("Sign in first", "This service lets in only people its access policy names.", "").kind(Kind::SignIn),
        403 => say("Not allowed", "A firewall rule or the service's access policy refused this machine.", "Ask the service's owner."),
        404 => say("No Kild address here", "Nothing answers at this address.", "Check it for typos, or ask for a new one.").kind(Kind::Gone),
        410 => say("This address is switched off", "Its owner switched it off.", "Ask them to switch it on again, or for a new one.").kind(Kind::Gone),
        429 => say("Too many connections in a short time", "The service's rate limit refused this one.", "Wait a little and connect again.")
            .kind(if p.code == "address_full" { Kind::Full } else { Kind::Once }),
        500..=599 => say(
            "Kild is not answering",
            &format!("It, or a proxy in front of it, answered {status}."),
            "Try again in a moment. If it stays, ask the service's owner.",
        )
        .kind(if p.code == "target_down" { Kind::Target } else { Kind::Retry }),
        // Anything else is an answer to a plain request: the upgrade was lost on the way.
        _ => Fault::new(
            "WebSockets do not get through",
            format!("The address answered {status} to a WebSocket upgrade. A proxy between you and Kild probably removes the Upgrade header."),
            "Ask whoever runs the proxy to allow WebSockets to this host, or try from another network.",
        ),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use data_encoding::HEXLOWER;
    use serde_json::Value;

    #[test]
    fn fixtures() {
        let fx: Value = serde_json::from_str(include_str!("../testdata/protocol.json")).unwrap();
        assert_eq!(fx["subprotocol"], SUBPROTOCOL);
        assert_eq!(fx["maxMessage"], MAX_MESSAGE);
        let hex = |v: &Value| HEXLOWER.decode(v.as_str().unwrap().as_bytes()).unwrap();
        for m in fx["messages"].as_array().unwrap() {
            let (raw, payload) = (hex(&m["hex"]), hex(&m["payload"]));
            let want = if m["type"] == "end" { Frame::End } else { Frame::Data(&payload) };
            assert_eq!(decode(&raw), Some(want), "{}", m["name"]);
        }
        for m in fx["invalid"].as_array().unwrap() {
            assert_eq!(decode(&hex(&m["hex"])), None, "{}", m["name"]);
        }
        let udp = &fx["udp"];
        assert_eq!(udp["subprotocol"], SUBPROTOCOL_UDP);
        assert_eq!(udp["maxMessage"], 1 + crate::udp::MAX_DATAGRAM);
        for m in udp["messages"].as_array().unwrap() {
            assert_eq!(decode(&hex(&m["hex"])), Some(Frame::Data(&hex(&m["payload"]))), "{}", m["name"]);
        }
        for m in udp["invalid"].as_array().unwrap() {
            assert!(!matches!(decode(&hex(&m["hex"])), Some(Frame::Data(_))), "{}", m["name"]);
        }
        let codes = fx["closeCodes"].as_object().unwrap();
        for (name, code) in [
            ("done", close::DONE),
            ("restarting", close::RESTARTING),
            ("access_denied", close::ACCESS),
            ("target_down", close::TARGET),
            ("address_disabled", close::DISABLED),
            ("idle_timeout", close::IDLE),
        ] {
            assert_eq!(codes[name], code, "{name}");
        }
        assert_eq!(codes.len(), 6);
        for (code, status) in fx["refusals"].as_object().unwrap() {
            let f = refused(status.as_u64().unwrap() as u16, format!(r#"{{"title":"T","detail":"D","code":"{code}"}}"#).as_bytes());
            let want = match code.as_str() {
                "sign_in_required" => Kind::SignIn,
                "not_found" | "address_disabled" => Kind::Gone,
                "target_down" => Kind::Target,
                "too_many_connections" => Kind::Once,
                "address_full" => Kind::Full,
                _ => Kind::Stop,
            };
            assert_eq!(f.kind, want, "{code}");
            if code == "upgrade_required" {
                assert!(f.why.contains("proxy"), "{f}");
            } else {
                assert_eq!((f.what.as_str(), f.why.as_str()), ("T", "D"), "{code}");
            }
        }
    }

    #[test]
    fn service_states() {
        let fx: Value = serde_json::from_str(include_str!("../testdata/protocol.json")).unwrap();
        let mut seen = Vec::new();
        for (state, up) in fx["states"].as_object().unwrap() {
            match service(state, "T", "D") {
                Up::Yes => assert_eq!(up, true, "{state}"),
                Up::No(f) => {
                    assert_eq!((up, f.kind, f.what.as_str(), f.why.as_str()), (&Value::Bool(false), Kind::Target, "T", "D"), "{state}");
                    assert!(f.service != Some(Service::Other) && !seen.contains(&f.service), "{state} has no word of its own");
                    seen.push(f.service);
                }
                Up::Unknown => panic!("{state}"),
            }
        }
        assert_eq!(service("", "", ""), Up::Unknown, "an older Kild says nothing");
        // A newer one says something new.
        let Up::No(f) = service("on_fire", "It burns", "Call\u{1b}[2J someone.") else { panic!() };
        assert_eq!((f.service, f.what.as_str(), f.why.as_str()), (Some(Service::Other), "It burns", "Call[2J someone."));
        let Up::No(f) = service("on_fire", "", "") else { panic!() };
        assert!(!f.what.is_empty() && !f.why.is_empty());
    }

    #[test]
    fn answers_that_are_not_kilds() {
        assert_eq!(refused(401, b"<html>").kind, Kind::SignIn);
        assert!(refused(200, b"<html>").what.contains("WebSockets"));
        assert_eq!(refused(502, b"").kind, Kind::Retry);
        let busy = refused(503, br#"{"title":"T","detail":"D\u001b[2J","code":"unavailable"}"#);
        assert_eq!((busy.kind, busy.why.as_str()), (Kind::Retry, "D[2J"));
        assert!(refused(429, br#"{"error":"rate_limited"}"#).what.contains("short time"));
        assert_eq!(closed(1000, ""), None);
        assert_eq!(closed(4002, "asleep").unwrap().why, "asleep");
        assert_eq!(closed(4999, "").unwrap().kind, Kind::Retry);
    }
}
