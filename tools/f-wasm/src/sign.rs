//! Signed invocation headers: who may run a function, once, for a short time
//! (the format is in function.proto, StreamEndpoint).

use http::request::Parts;
use ring::hmac;
use std::collections::HashSet;
use std::sync::Mutex;
use std::time::Duration;

pub const ID: &str = "x-kild-fn-id";
pub const INVOCATION: &str = "x-kild-fn-invocation";
pub const TRIGGER: &str = "x-kild-fn-trigger";
pub const TIMEOUT: &str = "x-kild-fn-timeout";
pub const TIME: &str = "x-kild-fn-time";
pub const SIGNATURE: &str = "x-kild-fn-signature";

pub struct Call {
    pub id: String,
    pub invocation: String,
    pub trigger: String,
    pub timeout: Duration,
}

pub struct Verifier {
    key: hmac::Key,
    max_age: u64,
    /// How long a call may wait between `verify` and `first`.
    wait: u64,
    seen: Mutex<Seen>,
}

/// The invocations already run, in two generations: an id is remembered for at
/// least one whole generation, which outlives every signature that names it.
#[derive(Default)]
struct Seen {
    turned: u64,
    now: HashSet<String>,
    before: HashSet<String>,
}

impl Verifier {
    pub fn new(key_hex: &str, max_age_ms: u64, wait_ms: u64) -> Result<Verifier, String> {
        let key =
            unhex(key_hex).filter(|k| k.len() >= 32).ok_or("the signing key must be at least 64 hex characters")?;
        Ok(Verifier {
            key: hmac::Key::new(hmac::HMAC_SHA256, &key),
            max_age: max_age_ms,
            wait: wait_ms,
            seen: Mutex::default(),
        })
    }

    /// Checks a request. Its invocation id is used up by `first`, only once the
    /// call is let in: one refused as busy may be sent again.
    pub fn verify(&self, req: &Parts, now: u64) -> Result<Call, String> {
        let get = |name: &str| -> Result<&str, String> {
            let mut values = req.headers.get_all(name).iter();
            match (values.next(), values.next()) {
                (Some(v), None) => v.to_str().map_err(|_| format!("{name} is not plain text")),
                (None, _) => Err(format!("{name} is missing")),
                _ => Err(format!("{name} is there twice")),
            }
        };
        let (id, invocation, trigger) = (get(ID)?, get(INVOCATION)?, get(TRIGGER)?);
        let (timeout, time) = (get(TIMEOUT)?, get(TIME)?);
        let signature = unhex(get(SIGNATURE)?).ok_or_else(|| format!("{SIGNATURE} is not hex"))?;
        let traceparent = match req.headers.contains_key("traceparent") {
            true => get("traceparent")?,
            false => "",
        };
        let path = req.uri.path_and_query().map_or("/", |p| p.as_str());
        let text = ["v1", id, invocation, trigger, timeout, time, req.method.as_str(), path, traceparent].join("\n");
        hmac::verify(&self.key, text.as_bytes(), &signature).map_err(|_| "the signature does not match".to_string())?;

        let time: u64 = time.parse().map_err(|_| format!("{TIME} is not a number"))?;
        if now.abs_diff(time) > self.max_age {
            return Err(format!("signed {} ms from now, the limit is {} ms", now.abs_diff(time), self.max_age));
        }
        let timeout: u64 = timeout.parse().map_err(|_| format!("{TIMEOUT} is not a number"))?;
        if invocation.is_empty() {
            return Err(format!("{INVOCATION} is empty"));
        }
        Ok(Call {
            id: id.into(),
            invocation: invocation.into(),
            trigger: trigger.into(),
            timeout: Duration::from_millis(timeout),
        })
    }

    /// Whether `call`, verified at `now`, did not run before; it has from now on.
    pub fn first(&self, call: &Call, now: u64) -> Result<(), String> {
        if !self.seen.lock().unwrap().first(&call.invocation, now, 2 * (self.max_age + self.wait)) {
            return Err(format!("invocation {} already ran", call.invocation));
        }
        Ok(())
    }
}

impl Seen {
    fn first(&mut self, id: &str, now: u64, keep: u64) -> bool {
        // A signature is good from max_age before its time to max_age after, and
        // its call may wait for a place after that; `now` is from before it did.
        if now.abs_diff(self.turned) > keep {
            self.before = std::mem::take(&mut self.now);
            self.turned = now;
        }
        !self.before.contains(id) && self.now.insert(id.to_string())
    }
}

pub fn unhex(s: &str) -> Option<Vec<u8>> {
    let digits = s.as_bytes();
    if !digits.len().is_multiple_of(2) {
        return None;
    }
    digits.chunks(2).map(|p| Some(((p[0] as char).to_digit(16)? * 16 + (p[1] as char).to_digit(16)?) as u8)).collect()
}

pub fn hex(bytes: &[u8]) -> String {
    bytes.iter().map(|b| format!("{b:02x}")).collect()
}

/// Compares without telling how much of a secret matched.
pub fn same(a: &[u8], b: &[u8]) -> bool {
    a.len() == b.len() && a.iter().zip(b).fold(0, |d, (x, y)| d | (x ^ y)) == 0
}

#[cfg(test)]
mod tests {
    use super::*;

    const KEY: &str = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f";

    fn signed(uri: &str, invocation: &str, time: u64) -> Parts {
        let key = hmac::Key::new(hmac::HMAC_SHA256, &unhex(KEY).unwrap());
        let text = format!("v1\nfn_1\n{invocation}\nhttp\n5000\n{time}\nGET\n{uri}\n");
        let sig = hex(hmac::sign(&key, text.as_bytes()).as_ref());
        http::Request::get(uri)
            .header(ID, "fn_1")
            .header(INVOCATION, invocation)
            .header(TRIGGER, "http")
            .header(TIMEOUT, "5000")
            .header(TIME, time.to_string())
            .header(SIGNATURE, sig)
            .body(())
            .unwrap()
            .into_parts()
            .0
    }

    fn once(v: &Verifier, req: &Parts, now: u64) -> Result<Call, String> {
        let call = v.verify(req, now)?;
        v.first(&call, now)?;
        Ok(call)
    }

    #[test]
    fn accepts_once_within_the_age() {
        let v = Verifier::new(KEY, 1000, 0).unwrap();
        assert!(v.verify(&signed("/a?b=1", "i1", 10_000), 10_900).is_ok(), "looking at it does not use it up");
        assert_eq!(once(&v, &signed("/a?b=1", "i1", 10_000), 10_900).ok().unwrap().timeout.as_millis(), 5000);
        assert!(once(&v, &signed("/a?b=1", "i1", 10_000), 10_900).err().unwrap().contains("already ran"));
        assert!(once(&v, &signed("/", "", 10_000), 10_000).err().unwrap().contains("empty"));
        assert!(v.verify(&signed("/", "i2", 10_000), 11_001).err().unwrap().contains("limit is 1000 ms"));
        assert!(v.verify(&signed("/", "i3", 10_000), 8_999).is_err(), "from the future");
        assert!(v.verify(&signed("/", "i4", 10_000), 9_000).is_ok(), "clocks may differ a little");
    }

    #[test]
    fn reads_what_go_signs() {
        // The same call as TestSignVector in sdk/go/fnstream.
        let trace = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01";
        let req = http::Request::post("/a%20b?c=1")
            .header(ID, "fn_1")
            .header(INVOCATION, "inv_1")
            .header(TRIGGER, "http")
            .header(TIMEOUT, "5000")
            .header(TIME, "1766000000000")
            .header("traceparent", trace)
            .header(SIGNATURE, "17fa00c6bef7143ab66009f5544d7f97672d80b58d31b55f96f63193b59d7798")
            .body(())
            .unwrap();
        assert!(Verifier::new(KEY, 1000, 0).unwrap().verify(&req.into_parts().0, 1_766_000_000_000).is_ok());
    }

    #[test]
    fn a_replay_is_refused_for_as_long_as_its_signature_is_good() {
        let v = Verifier::new(KEY, 1000, 0).unwrap();
        // Used as early as possible, replayed as late as possible, with
        // other calls turning the generations in between.
        assert!(once(&v, &signed("/", "i", 10_000), 9_000).is_ok());
        for (i, now) in (9_100..11_000).step_by(100).enumerate() {
            assert!(once(&v, &signed("/", &format!("o{i}"), now), now).is_ok());
            assert!(once(&v, &signed("/", "i", 10_000), now).is_err(), "at {now}");
        }
    }

    #[test]
    fn any_changed_part_breaks_the_signature() {
        let v = Verifier::new(KEY, 1000, 0).unwrap();
        let change = |f: &dyn Fn(&mut Parts)| {
            let mut p = signed("/a", "i", 10_000);
            f(&mut p);
            v.verify(&p, 10_000).err().expect("refused")
        };
        for h in [ID, INVOCATION, TRIGGER, TIMEOUT, TIME] {
            assert!(change(&|p| _ = p.headers.insert(h, "9999".parse().unwrap())).contains("match"), "{h}");
            assert!(change(&|p| _ = p.headers.remove(h)).contains("missing"), "{h}");
        }
        assert!(change(&|p| p.uri = "/b".parse().unwrap()).contains("match"));
        assert!(change(&|p| p.method = http::Method::POST).contains("match"));
        assert!(change(&|p| _ = p.headers.insert("traceparent", "00-x".parse().unwrap())).contains("match"));
        assert!(change(&|p| _ = p.headers.append(ID, "fn_2".parse().unwrap())).contains("twice"));
        assert!(change(&|p| _ = p.headers.insert(SIGNATURE, "zz".parse().unwrap())).contains("hex"));
        assert!(Verifier::new("abcd", 1, 0).is_err(), "short key");
    }
}
