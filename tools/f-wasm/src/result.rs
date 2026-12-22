//! How a call ended, and its wire form: the InvokeResponse message of
//! function.proto without headers and body (field numbers below).

use crate::limits::Stats;
use base64::Engine as _;
use std::sync::atomic::Ordering::Relaxed;

/// The words of x-kild-fn-error.
pub const UNAUTHORIZED: &str = "unauthorized";
pub const NOT_FOUND: &str = "not_found";
pub const BUSY: &str = "busy";
pub const TIMEOUT: &str = "timeout";
pub const FAILED: &str = "failed";

#[derive(Debug, Default)]
pub struct Outcome {
    /// Empty: the function answered.
    pub word: &'static str,
    pub error: String,
    pub duration_ms: u64,
    pub peak: u64,
    pub requests: u32,
    pub tx: u64,
    pub rx: u64,
    pub fuel: u64,
    pub log_lines: u32,
}

/// An error travels in a header: long ones are cut here.
const MAX_ERROR: usize = 2048;

impl Outcome {
    pub fn failed(word: &'static str, error: impl Into<String>) -> Outcome {
        Outcome { word, error: error.into(), ..Outcome::default() }
    }

    pub fn with_usage(mut self, stats: &Stats) -> Outcome {
        self.peak = stats.peak.load(Relaxed);
        self.requests = stats.requests.load(Relaxed);
        self.tx = stats.tx.load(Relaxed);
        self.rx = stats.rx.load(Relaxed);
        self.fuel = stats.fuel.load(Relaxed);
        self
    }

    pub fn encode(&self, status: u16) -> String {
        let mut usage = Vec::new();
        number(&mut usage, 1, self.peak);
        number(&mut usage, 2, self.requests.into());
        number(&mut usage, 3, self.tx);
        number(&mut usage, 4, self.rx);
        number(&mut usage, 5, self.log_lines.into());
        number(&mut usage, 6, self.fuel);
        let mut out = Vec::new();
        number(&mut out, 1, status.into());
        number(&mut out, 4, self.duration_ms.min(u32::MAX.into()));
        text(&mut out, 6, crate::cut(&self.error, MAX_ERROR).as_bytes());
        text(&mut out, 7, &usage);
        base64::engine::general_purpose::STANDARD.encode(out)
    }
}

fn varint(out: &mut Vec<u8>, mut v: u64) {
    while v >= 0x80 {
        out.push(v as u8 | 0x80);
        v >>= 7;
    }
    out.push(v as u8);
}

fn number(out: &mut Vec<u8>, field: u64, v: u64) {
    if v != 0 {
        varint(out, field << 3);
        varint(out, v);
    }
}

fn text(out: &mut Vec<u8>, field: u64, v: &[u8]) {
    if !v.is_empty() {
        varint(out, field << 3 | 2);
        varint(out, v.len() as u64);
        out.extend_from_slice(v);
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn encodes_the_message_go_decodes() {
        // The Go side decodes the same text (plugins/function/wasm, TestResultTrailer).
        let o = Outcome {
            error: "no".into(),
            duration_ms: 300,
            peak: 65536,
            requests: 2,
            tx: 5,
            rx: 0,
            fuel: 0,
            log_lines: 3,
            word: FAILED,
        };
        assert_eq!(o.encode(502), "CPYDIKwCMgJubzoKCICABBACGAUoAw==");
        let long = Outcome::failed(FAILED, "é".repeat(3000));
        assert!(long.encode(200).len() < 3000);
    }
}
