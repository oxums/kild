#[cfg(not(target_family = "wasm"))]
use std::io::Write;
#[cfg(not(target_family = "wasm"))]
use std::time::{SystemTime, UNIX_EPOCH};

use serde_json::Value;

/// Writes one JSON object per line on standard error, which the host shows as the component's log.
///
/// ```no_run
/// # fn f(env: kild_component::Env) {
/// use serde_json::json;
/// env.log.info("listening", json!({"port": 3128}));
/// env.log.warn("the backend is slow", None);
/// # }
/// ```
#[derive(Clone, Copy)]
pub struct Logger(u8);

impl Logger {
    pub(crate) fn new(level: &str) -> Self {
        Self(match level.to_ascii_lowercase().as_str() {
            "debug" => 0,
            "warn" => 2,
            "error" => 3,
            _ => 1,
        })
    }

    pub fn debug(&self, msg: &str, attrs: impl Into<Option<Value>>) {
        self.write(0, "DEBUG", msg, attrs.into());
    }

    pub fn info(&self, msg: &str, attrs: impl Into<Option<Value>>) {
        self.write(1, "INFO", msg, attrs.into());
    }

    pub fn warn(&self, msg: &str, attrs: impl Into<Option<Value>>) {
        self.write(2, "WARN", msg, attrs.into());
    }

    pub fn error(&self, msg: &str, attrs: impl Into<Option<Value>>) {
        self.write(3, "ERROR", msg, attrs.into());
    }

    #[cfg(target_family = "wasm")]
    fn write(&self, level: u8, _: &str, msg: &str, attrs: Option<Value>) {
        if level >= self.0 {
            crate::wasm::log(level, msg, attrs);
        }
    }

    #[cfg(not(target_family = "wasm"))]
    fn write(&self, level: u8, name: &str, msg: &str, attrs: Option<Value>) {
        if level < self.0 {
            return;
        }
        let now = SystemTime::now().duration_since(UNIX_EPOCH).unwrap_or_default();
        let mut line = format!(r#"{{"time":"{}","level":"{name}","msg":{}"#, rfc3339(now.as_secs(), now.subsec_millis()), Value::from(msg));
        for (k, v) in attrs.as_ref().and_then(Value::as_object).into_iter().flatten() {
            line += &format!(",{}:{v}", Value::from(k.as_str()));
        }
        line += "}\n";
        // When the host has died this is a broken pipe, where eprintln! would panic.
        let _ = std::io::stderr().write_all(line.as_bytes());
    }
}

#[cfg(not(target_family = "wasm"))]
/// Days to a date: Howard Hinnant's civil_from_days, https://howardhinnant.github.io/date_algorithms.html
fn rfc3339(secs: u64, millis: u32) -> String {
    let (days, s) = (secs / 86400 + 719_468, secs % 86400);
    let (era, doe) = (days / 146_097, days % 146_097);
    let yoe = (doe - doe / 1460 + doe / 36_524 - doe / 146_096) / 365;
    let doy = doe - (365 * yoe + yoe / 4 - yoe / 100);
    let mp = (5 * doy + 2) / 153;
    let (day, month) = (doy - (153 * mp + 2) / 5 + 1, if mp < 10 { mp + 3 } else { mp - 9 });
    let year = yoe + era * 400 + u64::from(month <= 2);
    format!("{year:04}-{month:02}-{day:02}T{:02}:{:02}:{:02}.{millis:03}Z", s / 3600, s / 60 % 60, s % 60)
}

#[cfg(test)]
mod tests {
    #[test]
    fn dates() {
        for (secs, want) in [
            (0, "1970-01-01T00:00:00.007Z"),
            (951_782_399, "2000-02-28T23:59:59.007Z"),
            (951_782_400, "2000-02-29T00:00:00.007Z"),
            (1_798_761_599, "2026-12-31T23:59:59.007Z"),
            (4_107_542_400, "2100-03-01T00:00:00.007Z"),
        ] {
            assert_eq!(super::rfc3339(secs, 7), want);
        }
    }
}
