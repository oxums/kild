//! A call's output: stdout and stderr as log lines, bounded per call.

use crate::control::{Events, LogLine};
use crate::limits::Project;
use crate::unix_ms;
use bytes::Bytes;
use std::pin::Pin;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex};
use std::task::{Context, Poll};
use wasmtime_wasi::cli::{IsTerminal, StdoutStream};
use wasmtime_wasi::p2::{OutputStream, Pollable, StreamResult};

pub struct CallLog {
    pub events: Events,
    pub function: Arc<str>,
    pub invocation: Arc<str>,
    pub trace: Arc<str>,
    pub span: Arc<str>,
    pub max_lines: u64,
    pub max_line: usize,
    pub lines: AtomicU64,
    pub project: Arc<Project>,
    pub lost: Arc<AtomicU64>,
}

impl CallLog {
    /// How many lines went out.
    pub fn count(&self) -> u32 {
        self.lines.load(Ordering::Relaxed).min(self.max_lines + 1) as u32
    }

    pub fn line(&self, level: &'static str, text: String) {
        let n = self.lines.fetch_add(1, Ordering::Relaxed);
        let (level, text) = match n.cmp(&self.max_lines) {
            std::cmp::Ordering::Less => (level, text),
            std::cmp::Ordering::Equal => (
                "warn",
                format!(
                    "This call printed more than {} lines: the rest is not kept. Print less, or raise logLinesPerCall in the runner's settings.",
                    self.max_lines
                ),
            ),
            std::cmp::Ordering::Greater => return,
        };
        self.events.log(LogLine {
            function: self.function.clone(),
            invocation: self.invocation.clone(),
            level,
            text,
            time: unix_ms(),
            trace: self.trace.clone(),
            span: self.span.clone(),
            project: self.project.clone(),
            lost: self.lost.clone(),
        });
    }
}

/// One of the two output streams. Lines are cut at `max_line` bytes; the last
/// one is written when the call ends.
#[derive(Clone)]
pub struct Output(Arc<Lines>);

struct Lines {
    level: &'static str,
    /// The running call's; the guest may keep its handle from call to call.
    to: Mutex<(Arc<CallLog>, Vec<u8>)>,
}

impl Output {
    pub fn new(level: &'static str, log: Arc<CallLog>) -> Output {
        Output(Arc::new(Lines { level, to: Mutex::new((log, Vec::new())) }))
    }

    /// Ends a call's output: a last line without its end goes out.
    pub fn finish(&self) {
        self.0.finish();
    }

    /// What is printed from now on belongs to another call.
    pub fn next(&self, log: Arc<CallLog>) {
        self.finish();
        self.0.to.lock().unwrap().0 = log;
    }
}

impl Lines {
    fn push(&self, mut bytes: &[u8]) {
        let (log, buf) = &mut *self.to.lock().unwrap();
        while !bytes.is_empty() {
            let room = log.max_line.saturating_sub(buf.len()).max(1).min(bytes.len());
            let (part, ends) = match bytes[..room].iter().position(|b| *b == b'\n') {
                Some(i) => (&bytes[..i], true),
                None => (&bytes[..room], buf.len() + room >= log.max_line),
            };
            buf.extend_from_slice(part);
            let newline = part.len() < bytes.len() && bytes[part.len()] == b'\n';
            bytes = &bytes[part.len() + usize::from(newline)..];
            if ends || newline {
                // The core takes tokens out of whole lines: one that would be cut goes to the next.
                let end = if newline { buf.len() } else { token_at_the_end(buf) };
                let rest = buf.split_off(end);
                self.emit(log, buf);
                *buf = rest;
            }
        }
    }

    fn finish(&self) {
        let (log, buf) = &mut *self.to.lock().unwrap();
        if !buf.is_empty() {
            self.emit(log, buf);
        }
    }

    fn emit(&self, log: &CallLog, buf: &mut Vec<u8>) {
        let line = buf.strip_suffix(b"\r").unwrap_or(buf);
        log.line(self.level, String::from_utf8_lossy(line).into_owned());
        buf.clear();
    }
}

/// Where the token that `line` ends in the middle of begins, or its end. A
/// token is shorter than the shortest line there is (256 bytes), so what fills
/// a whole line is none, or has all of it.
fn token_at_the_end(line: &[u8]) -> usize {
    const START: &[u8] = b"kdt_";
    let word = line.iter().rposition(|b| !(b.is_ascii_alphanumeric() || b"_-.".contains(b))).map_or(0, |i| i + 1);
    let found = line[word..].windows(START.len()).position(|w| w == START);
    let cut = found.map(|i| word + i).or_else(|| {
        (1..START.len()).rev().map(|n| line.len().saturating_sub(n)).find(|i| START.starts_with(&line[*i..]))
    });
    cut.filter(|i| *i > 0).unwrap_or(line.len())
}

impl Drop for Lines {
    fn drop(&mut self) {
        self.finish();
    }
}

impl IsTerminal for Output {
    fn is_terminal(&self) -> bool {
        false
    }
}

impl StdoutStream for Output {
    fn async_stream(&self) -> Box<dyn tokio::io::AsyncWrite + Send + Sync> {
        Box::new(self.clone())
    }
    fn p2_stream(&self) -> Box<dyn OutputStream> {
        Box::new(self.clone())
    }
}

#[wasmtime_wasi::async_trait]
impl Pollable for Output {
    async fn ready(&mut self) {}
}

impl OutputStream for Output {
    fn write(&mut self, bytes: Bytes) -> StreamResult<()> {
        self.0.push(&bytes);
        Ok(())
    }
    fn flush(&mut self) -> StreamResult<()> {
        Ok(())
    }
    fn check_write(&mut self) -> StreamResult<usize> {
        Ok(64 * 1024)
    }
}

impl tokio::io::AsyncWrite for Output {
    fn poll_write(self: Pin<&mut Self>, _: &mut Context<'_>, buf: &[u8]) -> Poll<std::io::Result<usize>> {
        self.0.push(buf);
        Poll::Ready(Ok(buf.len()))
    }
    fn poll_flush(self: Pin<&mut Self>, _: &mut Context<'_>) -> Poll<std::io::Result<()>> {
        Poll::Ready(Ok(()))
    }
    fn poll_shutdown(self: Pin<&mut Self>, _: &mut Context<'_>) -> Poll<std::io::Result<()>> {
        Poll::Ready(Ok(()))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::control::Event;

    fn lines(max_lines: u64, max_line: usize, writes: &[&str]) -> Vec<String> {
        let (events, mut rx) = Events::channel();
        let log = Arc::new(CallLog {
            events,
            function: "f".into(),
            invocation: "i".into(),
            trace: "".into(),
            span: "".into(),
            max_lines,
            max_line,
            lines: AtomicU64::new(0),
            project: Arc::new(Project::new(100, 1, 1, 1)),
            lost: Arc::default(),
        });
        let out = Output::new("info", log);
        writes.iter().for_each(|w| out.0.push(w.as_bytes()));
        drop(out);
        let mut got = Vec::new();
        while let Ok(Event::Log(l)) = rx.try_recv() {
            got.push(l.text);
        }
        got
    }

    #[test]
    fn a_token_is_never_cut_in_two() {
        let token = "kdt_djJ8azF8Zm58MQ.c2ln-_";
        for before in 0..=100 {
            let text = format!("{}{token} {}", " ".repeat(before), "y".repeat(60));
            let got = lines(10, 80, &[&text]);
            assert_eq!(got.concat(), text);
            assert!(got.iter().any(|l| l.contains(token)), "{before}: {got:?}");
            assert!(
                got.iter().all(|l| l.contains(token) || !l.contains("kdt") && !l.contains("c2ln")),
                "{before}: {got:?}"
            );
        }
        // No token is that long, and a line has to end.
        let long = "kdt_".to_string() + &"a".repeat(200);
        assert_eq!(lines(10, 80, &[&long]).concat(), long);
    }

    #[test]
    fn splits_writes_into_lines() {
        assert_eq!(lines(10, 100, &["a", "b\nc\r\n", "\n", "tail"]), ["ab", "c", "", "tail"]);
    }

    #[test]
    fn cuts_long_lines_and_too_many() {
        assert_eq!(lines(10, 4, &["abcdefgh\nij\n"]), ["abcd", "efgh", "ij"]);
        let got = lines(2, 100, &["1\n2\n3\n4\n"]);
        assert_eq!(got.len(), 3);
        assert!(got[2].contains("logLinesPerCall"));
    }
}
