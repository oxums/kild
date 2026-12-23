//! The channel to the Go component: one JSON object per line, commands on
//! stdin and events on stdout. The end of stdin ends the process.

use crate::config::{Access, FunctionSpec, Node, Token};
use crate::limits::Project;
use serde::{Deserialize, Serialize};
use std::collections::HashMap;
use std::io::Write;
use std::net::SocketAddr;
use std::sync::Arc;
use std::sync::atomic::{AtomicU64, Ordering};
use tokio::sync::{mpsc, oneshot};

#[derive(Debug, Deserialize)]
pub struct Command {
    pub id: u64,
    #[serde(flatten)]
    pub op: Op,
}

#[derive(Debug, Deserialize)]
#[serde(tag = "op", rename_all = "lowercase")]
pub enum Op {
    Deploy {
        function: Box<FunctionSpec>,
    },
    Remove {
        function: String,
    },
    /// Replaces the node's network rules.
    Node {
        node: Node,
    },
    /// Replaces the way to Kild's data API for the functions it names.
    Api {
        address: SocketAddr,
        key: Token,
        functions: HashMap<String, Access>,
    },
    /// Stop listening, let running calls finish, exit.
    Drain,
}

#[derive(Debug, Serialize)]
#[serde(tag = "event", rename_all = "lowercase")]
pub enum Event {
    #[serde(rename_all = "camelCase")]
    Ready {
        network: String,
        address: String,
        version: &'static str,
        warnings: Vec<String>,
        /// What compiled code must be for to load here (cache.rs): of
        /// functions without and with a fuel limit.
        targets: [String; 2],
    },
    Fatal {
        error: String,
    },
    Reply {
        id: u64,
        #[serde(skip_serializing_if = "String::is_empty")]
        error: String,
        /// What a deployed function answers: "http", "schedule", "queue".
        #[serde(skip_serializing_if = "Vec::is_empty")]
        exports: Vec<&'static str>,
        /// Why the compiled code it was given was not used.
        #[serde(skip_serializing_if = "String::is_empty")]
        unused: String,
    },
    Log(LogLine),
    /// Lines this function printed that were lost, because more was printed
    /// than the other side read.
    Dropped {
        function: Arc<str>,
        lines: u64,
    },
    /// Never written: tells that everything before it was.
    #[serde(skip)]
    Flush(oneshot::Sender<()>),
}

/// What a deploy has to say.
#[derive(Debug, Default)]
pub struct Loaded {
    pub exports: Vec<&'static str>,
    pub unused: String,
}

#[derive(Debug, Serialize)]
pub struct LogLine {
    pub function: Arc<str>,
    pub level: &'static str,
    pub text: String,
    pub time: u64,
    pub invocation: Arc<str>,
    #[serde(skip_serializing_if = "str::is_empty")]
    pub trace: Arc<str>,
    #[serde(skip_serializing_if = "str::is_empty")]
    pub span: Arc<str>,
    #[serde(skip)]
    pub project: Arc<Project>,
    /// How many lines of this function were lost since that was last told.
    #[serde(skip)]
    pub lost: Arc<AtomicU64>,
}

/// The other side ends a process that writes longer lines than it can take,
/// and a component names what it imports and exports as it likes.
const MAX_ERROR: usize = 4096;

impl Event {
    pub fn reply(id: u64, done: Result<Loaded, String>) -> Event {
        let (Loaded { exports, unused }, error) = match done {
            Ok(loaded) => (loaded, String::new()),
            Err(e) => (Loaded::default(), crate::cut(&e, MAX_ERROR).into()),
        };
        Event::Reply { id, error, exports, unused }
    }

    pub fn fatal(error: &str) -> Event {
        Event::Fatal { error: crate::cut(error, MAX_ERROR).into() }
    }

    fn write(&self, out: &mut Vec<u8>) {
        serde_json::to_writer(&mut *out, self).expect("events serialize");
        out.push(b'\n');
    }
}

/// Where events go. Logs never wait: a guest that prints without end loses
/// lines, and nobody else waits for it. A project may have only its share of
/// the lines that wait, so that others keep theirs.
#[derive(Clone)]
pub struct Events {
    tx: mpsc::Sender<Event>,
}

/// How many events may wait for the writer.
pub const QUEUE: usize = 4096;
/// Losses are told once this many lines are lost, or when the writer caught up.
const TELL: u64 = 500;

impl Events {
    /// Starts the thread that writes events to `out`.
    pub fn start(mut out: impl Write + Send + 'static) -> Events {
        let (tx, mut rx) = mpsc::channel(QUEUE);
        std::thread::spawn(move || {
            while let Some(event) = rx.blocking_recv() {
                if let Event::Flush(done) = event {
                    _ = done.send(());
                    continue;
                }
                let mut lines = Vec::new();
                event.write(&mut lines);
                if let Event::Log(line) = event {
                    let waiting = line.project.lines.fetch_sub(1, Ordering::Relaxed) - 1;
                    let lost = line.lost.load(Ordering::Relaxed);
                    if lost >= TELL || lost > 0 && waiting == 0 {
                        line.lost.fetch_sub(lost, Ordering::Relaxed);
                        Event::Dropped { function: line.function, lines: lost }.write(&mut lines);
                    }
                }
                if out.write_all(&lines).and_then(|()| out.flush()).is_err() {
                    std::process::exit(0); // the component is gone
                }
            }
        });
        Events { tx }
    }

    pub async fn send(&self, event: Event) {
        let _ = self.tx.send(event).await;
    }

    /// Waits until everything sent so far is written.
    pub async fn flush(&self) {
        let (done, written) = oneshot::channel();
        self.send(Event::Flush(done)).await;
        _ = written.await;
    }

    pub fn log(&self, line: LogLine) {
        let (project, lost) = (line.project.clone(), line.lost.clone());
        let waiting = project.lines.fetch_add(1, Ordering::Relaxed);
        if waiting >= project.max_lines || self.tx.try_send(Event::Log(line)).is_err() {
            project.lines.fetch_sub(1, Ordering::Relaxed);
            lost.fetch_add(1, Ordering::Relaxed);
        }
    }

    /// Events into a channel instead of stdout, for tests.
    pub fn channel() -> (Events, mpsc::Receiver<Event>) {
        let (tx, rx) = mpsc::channel(QUEUE);
        (Events { tx }, rx)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::Mutex;
    use std::sync::mpsc::{Receiver, channel};
    use std::time::Duration;

    #[test]
    fn errors_are_cut_between_characters() {
        let Event::Reply { error, .. } = Event::reply(1, Err("é".repeat(5000) + "x")) else { panic!() };
        assert_eq!(error, "é".repeat(MAX_ERROR / 2));
        let Event::Fatal { error } = Event::fatal(&("x".to_string() + &"é".repeat(5000))) else { panic!() };
        assert_eq!(error.len(), MAX_ERROR - 1);
    }

    #[test]
    fn a_command_does_not_print_its_tokens() {
        let line = r#"{"id":5,"op":"api","address":"127.0.0.1:40123","key":"door-secret","functions":{"res_1":{"token":"kdt_secret.mac","ends":1766000000000,"origin":"https://kild.example.com"}}}"#;
        let command: Command = serde_json::from_str(line).unwrap();
        let Op::Api { functions, .. } = &command.op else { panic!() };
        assert_eq!(functions["res_1"].token.0, "kdt_secret.mac");
        let printed = format!("{command:?} {command:#?}");
        assert!(
            printed.contains("***") && printed.contains("kild.example.com") && !printed.contains("secret"),
            "{printed}"
        );
    }

    /// Writes nothing until it is let go.
    struct Slow(Receiver<()>, Arc<Mutex<Vec<u8>>>);
    impl Write for Slow {
        fn write(&mut self, bytes: &[u8]) -> std::io::Result<usize> {
            _ = self.0.recv();
            self.1.lock().unwrap().extend_from_slice(bytes);
            Ok(bytes.len())
        }
        fn flush(&mut self) -> std::io::Result<()> {
            Ok(())
        }
    }

    #[test]
    fn a_project_that_floods_the_log_loses_its_own_lines_only() {
        let (go, wait) = channel();
        let written: Arc<Mutex<Vec<u8>>> = Arc::default();
        let events = Events::start(Slow(wait, written.clone()));
        let line = |function: &str, project: &Arc<Project>, lost: &Arc<AtomicU64>| LogLine {
            function: function.into(),
            level: "info",
            text: "x".into(),
            time: 1,
            invocation: "i".into(),
            trace: "".into(),
            span: "".into(),
            project: project.clone(),
            lost: lost.clone(),
        };
        let (loud, quiet) = (Arc::new(Project::new(75, 1, 1, 1)), Arc::new(Project::new(75, 1, 1, 1)));
        let (loud_lost, quiet_lost) = (Arc::default(), Arc::default());
        // The writer takes one line and is stuck with it.
        events.log(line("loud", &loud, &loud_lost));
        while loud.lines.load(Ordering::Relaxed) > 0 {
            std::thread::yield_now();
        }
        (0..10_000).for_each(|_| events.log(line("loud", &loud, &loud_lost)));
        (0..900).for_each(|_| events.log(line("quiet", &quiet, &quiet_lost)));
        assert_eq!((loud.lines.load(Ordering::Relaxed), quiet_lost.load(Ordering::Relaxed)), (3072, 0));
        drop(go); // from now on it writes
        let until = std::time::Instant::now() + Duration::from_secs(20);
        while quiet.lines.load(Ordering::Relaxed) > 0 && std::time::Instant::now() < until {
            std::thread::sleep(Duration::from_millis(5));
        }
        std::thread::sleep(Duration::from_millis(50));
        let all = String::from_utf8(written.lock().unwrap().clone()).unwrap();
        let count = |what: &str| all.lines().filter(|l| l.contains(what)).count();
        assert_eq!(
            (count(r#""event":"log","function":"loud""#), count(r#""event":"log","function":"quiet""#)),
            (3073, 900)
        );
        assert!(all.contains(r#"{"event":"dropped","function":"loud","lines":6928}"#));
        assert_eq!(count("dropped"), 1);
    }
}
