//! The protocol against the real program, run as a test server on a unix socket (`--serve`).
#![cfg(target_os = "linux")]

use std::fs;
use std::io::{Read, Write};
use std::net::{TcpListener, TcpStream};
use std::os::unix::net::UnixStream;
use std::path::PathBuf;
use std::process::{Child, Command, Stdio};
use std::sync::atomic::{AtomicU32, Ordering::Relaxed};
use std::time::{Duration, Instant};

use kild_init::frame::{CHUNK, MAX_FRAME, encode, read};
use kild_init::proto::files::{ListOp, ReadFileRequest, StatOp, WriteStart};
use kild_init::proto::from_guest::Msg;
use kild_init::proto::to_guest::Msg as To;
use kild_init::proto::{
    Configure, Control, Dial, End, Exec, File, FileData, FromGuest, Open, Output, Ping, Prepare, Quiesce, ReloadFile,
    Renew, Resize, Signal, Start, Stats, ToGuest, WarmUp, WarmedUp, What,
};

struct Guest {
    process: Child,
    dir: PathBuf,
}

impl Drop for Guest {
    fn drop(&mut self) {
        let _ = self.process.kill();
        let _ = self.process.wait();
        let _ = fs::remove_dir_all(&self.dir);
    }
}

struct Conn(UnixStream);

impl Conn {
    fn send(&mut self, m: impl Into<To>) {
        self.0.write_all(&encode(&ToGuest { msg: Some(m.into()) })).unwrap();
    }

    fn data(&mut self, d: &[u8]) {
        self.send(To::Data(d.to_vec()));
    }

    /// None when the guest closed the connection.
    fn next(&mut self) -> Option<Msg> {
        read::<FromGuest>(&mut self.0).ok().map(|m| m.msg.expect("an empty message"))
    }

    fn failure(&mut self) -> (u32, String) {
        match self.next() {
            Some(Msg::Failure(f)) => (f.code, f.message),
            other => panic!("{other:?} and not a failure"),
        }
    }

    fn exited(&mut self) -> i32 {
        match self.next() {
            Some(Msg::Exited(e)) => e.code,
            other => panic!("{other:?} and not an exit"),
        }
    }

    /// Reads the workload's output to its end and hangs up, as the host does: the VM waits for that.
    fn drain(mut self) {
        while !matches!(self.next(), Some(Msg::End(_)) | None) {}
    }

    /// Whether the guest still keeps the connection, some time after its last message.
    fn kept(&mut self) -> bool {
        std::thread::sleep(Duration::from_millis(300));
        self.0.write_all(&encode(&ToGuest { msg: Some(End {}.into()) })).is_ok()
    }

    /// Everything until the exit code of an exec: its output, its errors, the code.
    fn exec_result(&mut self) -> (String, String, i32) {
        let (mut out, mut err) = (Vec::new(), Vec::new());
        loop {
            match self.next() {
                Some(Msg::Stdout(d)) => out.extend(d),
                Some(Msg::Stderr(d)) => err.extend(d),
                Some(Msg::ExecExit(e)) => {
                    assert!(self.next().is_none(), "something came after the exit code");
                    return (String::from_utf8(out).unwrap(), String::from_utf8(err).unwrap(), e.code);
                }
                other => panic!("{other:?} in an exec"),
            }
        }
    }
}

impl Guest {
    fn new() -> Self {
        static N: AtomicU32 = AtomicU32::new(0);
        let dir = std::env::temp_dir().join(format!("kild-init-{}-{}", std::process::id(), N.fetch_add(1, Relaxed)));
        fs::create_dir_all(dir.join("root")).unwrap();
        let mut c = Command::new(env!("CARGO_BIN_EXE_kild-init"));
        c.arg("--serve").arg(dir.join("sock")).arg("--root").arg(dir.join("root")).stdin(Stdio::null());
        Self { process: c.spawn().unwrap(), dir }
    }

    fn dial(&self) -> UnixStream {
        let end = Instant::now() + Duration::from_secs(10);
        loop {
            match UnixStream::connect(self.dir.join("sock")) {
                Ok(s) => {
                    s.set_read_timeout(Some(Duration::from_secs(20))).unwrap();
                    return s;
                }
                Err(e) if Instant::now() > end => panic!("no server: {e}"),
                Err(_) => std::thread::sleep(Duration::from_millis(10)),
            }
        }
    }

    fn open(&self, what: impl Into<What>) -> Conn {
        let mut s = self.dial();
        s.write_all(&encode(&Open { version: 1, oldest: 1, what: Some(what.into()) })).unwrap();
        Conn(s)
    }

    fn opened(&self, what: impl Into<What>) -> Conn {
        let mut c = self.open(what);
        match c.next() {
            Some(Msg::Opened(o)) => assert!(o.version == 1 && !o.kernel.is_empty()),
            other => panic!("{other:?} and not opened"),
        }
        c
    }

    /// Runs `script` as the workload and returns the control connection.
    fn run(&self, script: &str) -> Conn {
        self.run_with(Configure { args: args(&["sh", "-c", script]), ..Default::default() }, &[])
    }

    fn run_with(&self, mut c: Configure, files: &[&str]) -> Conn {
        c.env.extend([format!("PATH={}", std::env::var("PATH").unwrap()), "WHO=workload".into()]);
        c.stop_timeout_ms = 5000;
        let mut control = self.opened(Control {});
        control.send(c);
        for (i, f) in files.iter().enumerate() {
            control.send(FileData { index: i as u32, data: f.as_bytes().to_vec() });
        }
        control.send(Prepare {});
        assert!(matches!(control.next(), Some(Msg::Prepared(_))));
        control.send(Start {});
        assert!(matches!(control.next(), Some(Msg::Started(_))));
        control
    }

    fn exec(&self, script: &str) -> Conn {
        self.opened(Exec { args: args(&["sh", "-c", script]), ..Default::default() })
    }

    fn ends(mut self) {
        let end = Instant::now() + Duration::from_secs(10);
        while self.process.try_wait().unwrap().is_none() {
            assert!(Instant::now() < end, "the server did not end with its workload");
            std::thread::sleep(Duration::from_millis(10));
        }
    }
}

fn args(a: &[&str]) -> Vec<String> {
    a.iter().map(|s| (*s).to_owned()).collect()
}

#[test]
fn prints_and_exits() {
    let g = Guest::new();
    let mut output = g.opened(Output {});
    let mut control = g.run("echo hello $WHO; echo oops >&2; exit 3");
    let (mut out, mut err) = (Vec::new(), Vec::new());
    loop {
        match output.next() {
            Some(Msg::Stdout(d)) => out.extend(d),
            Some(Msg::Stderr(d)) => err.extend(d),
            Some(Msg::End(_)) => break,
            other => panic!("{other:?}"),
        }
    }
    assert_eq!((out.as_slice(), err.as_slice()), (&b"hello workload\n"[..], &b"oops\n"[..]));
    drop(output);
    assert_eq!(control.exited(), 3);
    drop(control);
    g.ends();
}

#[test]
fn signals_and_the_end_on_a_second_control_connection() {
    let g = Guest::new();
    let mut output = g.opened(Output {});
    let mut first = g.run("trap 'exit 7' TERM; echo ready; while :; do sleep 0.05; done");
    // Started comes before the shell has set its trap: a signal sent then would just end it.
    assert!(matches!(output.next(), Some(Msg::Stdout(d)) if d == b"ready\n"));
    let mut second = g.opened(Control {});
    assert!(first.next().is_none(), "the first control connection is still open");
    second.send(Ping { id: 42 });
    assert!(matches!(second.next(), Some(Msg::Pong(p)) if p.id == 42));
    second.send(Prepare {}); // asked again: the same answers
    assert!(matches!(second.next(), Some(Msg::Prepared(_))));
    second.send(Start {});
    assert!(matches!(second.next(), Some(Msg::Started(_))));
    second.send(Signal { number: 15, all: false });
    output.drain();
    assert_eq!(second.exited(), 7);
    let mut third = g.opened(Control {});
    assert_eq!(third.exited(), 7);
    let (code, _) = g.open(Exec { args: args(&["true"]), ..Default::default() }).failure();
    assert_eq!(code, 9);
    drop((second, third));
    g.ends();
}

#[test]
fn killed_is_137() {
    let g = Guest::new();
    let output = g.opened(Output {});
    let mut control = g.run("sleep 100");
    control.send(Signal { number: 9, all: true });
    output.drain();
    assert_eq!(control.exited(), 137);
}

#[test]
fn a_command_that_cannot_run() {
    for (command, text) in [("no-such-command", "executable file not found"), ("/etc/passwd", "permission denied")] {
        let g = Guest::new();
        let mut control = g.opened(Control {});
        control.send(Configure { args: args(&[command]), env: args(&["PATH=/bin"]), ..Default::default() });
        control.send(Prepare {});
        assert!(matches!(control.next(), Some(Msg::Prepared(_))));
        control.send(Start {});
        let (code, message) = control.failure();
        assert!(code == 9 && message.contains(text) && message.contains("exec"), "{message}");
        assert!(control.next().is_none());
    }
}

#[test]
fn execs() {
    let g = Guest::new();
    let _control = g.run("sleep 100");
    let mut e = g.exec("cat; echo $WHO; echo err >&2; exit 5");
    e.data(b"from ");
    e.data(b"stdin\n");
    e.send(End {});
    assert_eq!(e.exec_result(), ("from stdin\nworkload\n".into(), "err\n".into(), 5));

    // More than the pipes hold, in both directions at once.
    let mut e = g.exec("cat");
    let mut writer = Conn(e.0.try_clone().unwrap());
    let big = vec![b'x'; CHUNK];
    let t = std::thread::spawn(move || {
        for _ in 0..64 {
            writer.data(&big);
        }
        writer.send(End {});
    });
    assert_eq!(e.exec_result().0.len(), 64 * CHUNK);
    t.join().unwrap();

    // What stays in the background does not hold the exec.
    assert_eq!(g.exec("sleep 100 & echo done").exec_result().0, "done\n");
    assert_eq!(g.exec("kill -9 $$").exec_result().2, 137);

    let env = [("WHO".to_owned(), "exec".to_owned())].into_iter().collect();
    let mut e = g.opened(Exec { args: args(&["sh", "-c", "echo $WHO"]), env, ..Default::default() });
    assert_eq!(e.exec_result().0, "exec\n");
    let (code, message) = g.open(Exec { args: args(&["nope"]), ..Default::default() }).failure();
    assert!(code == 9 && message.contains("is it installed in the image?"), "{message}");

    // Files that are there. A shell writes them: a file this process still had open could not be run.
    let dir = g.dir.to_string_lossy();
    let write = format!("cd {dir}; echo x >plain; echo '#!/nope' >script; echo x >text; chmod 755 script text");
    assert_eq!(g.exec(&write).exec_result().2, 0);
    for (file, why) in [("plain", "chmod 755"), ("script", "The file is there"), ("text", "exec format error. It is")] {
        let (code, message) = g.open(Exec { args: args(&[&format!("{dir}/{file}")]), ..Default::default() }).failure();
        assert!(code == 9 && message.contains(why) && !message.contains("installed in the image"), "{message}");
    }
}

#[test]
fn an_exec_with_a_terminal() {
    let g = Guest::new();
    let _control = g.run("sleep 100");
    let script = args(&["sh", "-c", "stty size; read x; stty size; echo got $x"]);
    let mut e = g.opened(Exec { args: script, tty: true, cols: 100, rows: 40, ..Default::default() });
    let mut seen = String::new();
    while !seen.contains("40 100") {
        let Some(Msg::Stdout(d)) = e.next() else { panic!("no output: {seen}") };
        seen += &String::from_utf8_lossy(&d);
    }
    e.send(Resize { cols: 80, rows: 24 });
    e.data(b"word\n");
    let (out, _, code) = e.exec_result();
    assert!(out.contains("24 80") && out.contains("got word") && code == 0, "{out:?}");
}

#[test]
fn a_client_that_leaves_ends_its_exec() {
    let g = Guest::new();
    let _control = g.run("sleep 100");
    let mut e = g.exec("echo $$; sleep 100");
    let Some(Msg::Stdout(pid)) = e.next() else { panic!("no pid") };
    let proc = format!("/proc/{}", String::from_utf8(pid).unwrap().trim());
    assert!(fs::exists(&proc).unwrap());
    drop(e);
    let end = Instant::now() + Duration::from_secs(5);
    while fs::exists(&proc).unwrap() {
        assert!(Instant::now() < end, "the command still runs");
        std::thread::sleep(Duration::from_millis(10));
    }
}

#[test]
fn files() {
    let g = Guest::new();
    let c = Configure {
        args: args(&["sleep", "100"]),
        files: vec![File { path: "/etc/app.conf".into(), ..Default::default() }],
        ..Default::default()
    };
    let _control = g.run_with(c, &["one"]);
    let mut w = g.opened(WriteStart { path: "/etc/new".into(), truncate: true, mode: 0o600, ..Default::default() });
    w.data(&vec![7; CHUNK]);
    w.data(b"end");
    w.send(End {});
    let Some(Msg::WriteFile(r)) = w.next() else { panic!("not written") };
    assert_eq!((r.info.size, r.info.mode, r.info.name.as_str()), (CHUNK as u64 + 3, 0o600, "new"));

    let mut r = g.open(ReadFileRequest { path: "/etc/new".into(), offset: 1, ..Default::default() });
    let (mut data, mut infos) = (Vec::new(), 0);
    loop {
        match r.next() {
            Some(Msg::ReadFile(m)) => {
                infos += i32::from(m.info.is_set());
                data.extend(m.data);
            }
            Some(Msg::Done(_)) => break,
            other => panic!("{other:?}"),
        }
    }
    assert_eq!((data.len(), infos), (CHUNK + 2, 1));

    let exclusive = WriteStart { path: "/etc/new".into(), exclusive: true, ..Default::default() };
    assert_eq!(g.open(exclusive).failure().0, 6);
    let list = kild_init::proto::files::FilesRequest {
        op: ListOp { path: "/etc".into(), ..Default::default() }.into(),
        ..Default::default()
    };
    let Some(Msg::Files(l)) = g.open(list).next() else { panic!("no list") };
    assert_eq!(l.entries.iter().map(|e| e.name.as_str()).collect::<Vec<_>>(), ["app.conf", "new"]);
    let stat = kild_init::proto::files::FilesRequest {
        op: StatOp { path: "/none".into(), ..Default::default() }.into(),
        ..Default::default()
    };
    assert_eq!(g.open(stat).failure().0, 5);

    let conf = g.dir.join("root/etc/app.conf");
    assert_eq!(fs::read(&conf).unwrap(), b"one");
    let before = std::os::unix::fs::MetadataExt::ino(&fs::metadata(&conf).unwrap());
    let mut r = g.opened(ReloadFile { path: "/etc/app.conf".into(), ..Default::default() });
    r.data(b"two!");
    r.send(End {});
    assert!(matches!(r.next(), Some(Msg::Done(_))));
    assert_eq!(fs::read(&conf).unwrap(), b"two!");
    assert_eq!(std::os::unix::fs::MetadataExt::ino(&fs::metadata(&conf).unwrap()), before);
    assert_eq!(g.open(ReloadFile { path: "/etc/new".into(), ..Default::default() }).failure().0, 3);
    let Some(Msg::Stats(s)) = g.open(Stats {}).next() else { panic!("no stats") };
    assert!(s.disk_total_bytes > 0);
}

#[test]
fn dials() {
    let g = Guest::new();
    let _control = g.run("sleep 100");
    let l = TcpListener::bind("127.0.0.1:0").unwrap();
    let port = u32::from(l.local_addr().unwrap().port());
    let echo = std::thread::spawn(move || {
        let (mut s, _): (TcpStream, _) = l.accept().unwrap();
        let mut all = Vec::new();
        s.read_to_end(&mut all).unwrap(); // up to the client's half-close
        s.write_all(&all).unwrap();
    });
    let mut d = g.opened(Dial { host: "localhost".into(), port, timeout_ms: 5000, ..Default::default() });
    d.data(b"ping");
    d.send(End {});
    assert!(matches!(d.next(), Some(Msg::Data(d)) if d == b"ping"));
    assert!(matches!(d.next(), Some(Msg::End(_))));
    assert!(d.next().is_none());
    echo.join().unwrap();

    let fails =
        |host: &str, port| g.open(Dial { host: host.into(), port, timeout_ms: 2000, ..Default::default() }).failure();
    let (code, message) = fails("127.0.0.1", port);
    assert!(
        code == 14 && message.contains(&format!("nothing answers on 127.0.0.1:{port} inside the workload")),
        "{message}"
    );
    for host in ["169.254.169.254", "::ffff:169.254.169.254", "2852039166"] {
        assert_eq!(fails(host, 80).0, 7, "{host}");
    }
    assert_eq!(fails("", 0).0, 3);
    assert_eq!(fails("", 70000).0, 3);
}

#[test]
fn dials_a_socket_and_waits_for_a_connection() {
    let g = Guest::new();
    let _control = g.run("sleep 100");
    fs::create_dir(g.dir.join("root/run")).unwrap();
    let l = std::os::unix::net::UnixListener::bind(g.dir.join("root/run/x.sock")).unwrap();
    std::os::unix::fs::symlink("/run/x.sock", g.dir.join("root/link.sock")).unwrap();
    let mut d = g.opened(Dial { host: "/link.sock".into(), ..Default::default() });
    let (mut s, _) = l.accept().unwrap();
    s.write_all(b"hello").unwrap();
    assert!(matches!(d.next(), Some(Msg::Data(d)) if d == b"hello"));
    let (code, message) = g.open(Dial { host: "/run/none.sock".into(), ..Default::default() }).failure();
    assert!(code == 14 && message.contains("nothing answers on /run/none.sock"), "{message}");

    // The other way round: two wait on one port, one of them leaves, and each connection finds one that waits.
    let port = TcpListener::bind("127.0.0.1:0").unwrap().local_addr().unwrap().port();
    let wait = || g.open(Dial { port: port.into(), listen: true, ..Default::default() });
    let (mut a, b, c) = (wait(), wait(), wait());
    let connect = || {
        let end = Instant::now() + Duration::from_secs(10);
        loop {
            match TcpStream::connect(("127.0.0.1", port)) {
                Ok(s) => return s,
                Err(e) if Instant::now() > end => panic!("nobody listens: {e}"),
                Err(_) => std::thread::sleep(Duration::from_millis(10)),
            }
        }
    };
    drop((b, c));
    std::thread::sleep(Duration::from_millis(100));
    let mut inside = connect();
    assert!(matches!(a.next(), Some(Msg::Opened(_))));
    inside.write_all(b"push").unwrap();
    assert!(matches!(a.next(), Some(Msg::Data(d)) if d == b"push"));
    a.data(b"ok");
    let mut two = [0; 2];
    inside.read_exact(&mut two).unwrap();
    assert_eq!(&two, b"ok");
}

/// Quiesce, and what only the control connection may do until renew.
fn stand_still(g: &Guest, control: &mut Conn) {
    control.send(Quiesce {});
    assert!(matches!(control.next(), Some(Msg::Quiesced(q)) if q.error.is_empty()));
    let (code, message) = g.open(Exec { args: args(&["true"]), ..Default::default() }).failure();
    assert!(code == 14 && message.contains("try again in a moment"), "{message}");
    assert_eq!(g.open(Output {}).failure().0, 14);
}

fn renewed(control: &mut Conn, r: Renew) {
    control.send(r);
    let m = control.next();
    assert!(matches!(m, Some(Msg::Renewed(_))), "{m:?}");
}

#[test]
fn a_command_goes_on_after_a_snapshot() {
    let g = Guest::new();
    let mut control = g.run("while :; do echo tick; sleep 0.05; done");
    let mut e = g.exec("echo go; sleep 1; echo lost; echo done > after");
    assert!(matches!(e.next(), Some(Msg::Stdout(_))));
    let ended = g.dir.join("root/after");
    stand_still(&g, &mut control);
    assert!(e.next().is_none(), "the client still has its connection");
    stand_still(&g, &mut control); // asked again, by a host that did not hear the answer
    let env = vec!["WHO=somebody else".to_owned(), format!("PATH={}", std::env::var("PATH").unwrap())];
    // On a new connection, as after a resume.
    let mut control = g.opened(Control {});
    renewed(&mut control, Renew { env, ..Default::default() });
    renewed(&mut control, Renew::default()); // it has been renewed: nothing happens
    let end = Instant::now() + Duration::from_secs(10);
    while !fs::exists(&ended).unwrap() {
        assert!(Instant::now() < end, "the command did not go on");
        std::thread::sleep(Duration::from_millis(10));
    }
    assert_eq!(g.exec("echo $WHO").exec_result().0, "somebody else\n");
    // A client that leaves now ends its command as before.
    let mut e = g.exec("echo $$; sleep 100");
    let Some(Msg::Stdout(pid)) = e.next() else { panic!("no pid") };
    drop(e);
    let end = Instant::now() + Duration::from_secs(5);
    while fs::exists(format!("/proc/{}", String::from_utf8_lossy(&pid).trim())).unwrap() {
        assert!(Instant::now() < end, "the command still runs");
        std::thread::sleep(Duration::from_millis(10));
    }
}

#[test]
fn a_hook_that_fails_fails_the_resume() {
    for (script, limit, text) in
        [("echo no key; exit 4", 0, "ended with 4; it wrote: no key"), ("sleep 100", 200, "did not end within 200 ms")]
    {
        let g = Guest::new();
        let mut control = g.run("sleep 100");
        stand_still(&g, &mut control);
        control.send(Renew { hook: args(&["sh", "-c", script]), hook_timeout_ms: limit, ..Default::default() });
        let (code, message) = control.failure();
        assert!(code == 9 && message.contains(text), "{message}");
        assert!(g.open(Exec { args: args(&["true"]), ..Default::default() }).failure().0 == 14, "it is reachable");
    }
}

#[test]
fn a_template() {
    let g = Guest::new();
    let mut control = g.opened(Control {});
    let path = format!("PATH={}", std::env::var("PATH").unwrap());
    let spec = |script: &str, who: &str| Configure {
        args: args(&["sh", "-c", script]),
        env: vec![path.clone(), format!("WHO={who}")],
        files: vec![File { path: "/secret".into(), ..Default::default() }],
        ..Default::default()
    };
    control.send(Configure { files: Vec::new(), ..spec("exit 9", "template") });
    control.send(Prepare {});
    assert!(matches!(control.next(), Some(Msg::Prepared(_))));
    let warm = |control: &mut Conn, script: &str, timeout_ms| -> WarmedUp {
        control.send(WarmUp { args: args(&["sh", "-c", script]), timeout_ms, ..Default::default() });
        match control.next() {
            Some(Msg::WarmedUp(w)) => *w,
            other => panic!("{other:?}"),
        }
    };
    let w = warm(&mut control, "echo warm > cache; echo $WHO; exit 3", 0);
    assert_eq!((w.code, w.timed_out, w.output.as_str()), (3, false, "template"));
    assert_eq!(warm(&mut control, "never again", 0).code, 3, "it ran twice");
    stand_still(&g, &mut control);
    renewed(&mut control, Renew { template: true, ..Default::default() });
    assert_eq!(g.open(Exec { args: args(&["true"]), ..Default::default() }).failure().0, 9);

    control.send(spec("cat cache secret; echo $WHO", "copy"));
    control.send(FileData { index: 0, data: b"key\n".to_vec() });
    control.send(Prepare {});
    assert!(matches!(control.next(), Some(Msg::Prepared(_))));
    let w = warm(&mut control, "sleep 100", 200); // its hook, this time
    assert!(w.timed_out && w.code == 137, "{w:?}");
    let mut output = g.opened(Output {});
    control.send(Start {});
    assert!(matches!(control.next(), Some(Msg::Started(_))));
    let mut out = Vec::new();
    while let Some(Msg::Stdout(d)) = output.next() {
        out.extend(d);
    }
    assert_eq!(String::from_utf8(out).unwrap(), "warm\nkey\ncopy\n");
    assert_eq!(control.exited(), 0);
}

#[test]
fn output_nobody_reads_stops_the_workload() {
    let memory = |pid: u32| {
        let status = fs::read_to_string(format!("/proc/{pid}/status")).unwrap();
        let line = status.lines().find_map(|l| l.strip_prefix("VmRSS:")).unwrap();
        line.trim().trim_end_matches(" kB").parse::<u64>().unwrap()
    };
    let g = Guest::new();
    let mut control = g.run("while :; do echo 0123456789012345678901234567890123456789; done");
    let mut output = g.opened(Output {});
    std::thread::sleep(Duration::from_millis(1500));
    let before = memory(g.process.id());
    std::thread::sleep(Duration::from_millis(1500));
    let after = memory(g.process.id());
    assert!(after < 64 << 10 && after <= before + 1024, "{before} kB, then {after} kB");

    // A connection that breaks loses nothing: the next one goes on at a message's edge.
    let mut read = Vec::new();
    let Some(Msg::Stdout(d)) = output.next() else { panic!("no output") };
    read.extend(d);
    drop(output);
    let mut output = g.opened(Output {});
    let mut more = 0;
    while more < 4 * CHUNK {
        let Some(Msg::Stdout(d)) = output.next() else { panic!("no output") };
        assert!(d.len() <= CHUNK);
        more += d.len();
    }
    control.send(Signal { number: 9, all: true });
    output.drain();
    assert_eq!(control.exited(), 137);
}

/// What a workload wrote last is on its way when it ends, and lost if the VM ends before the host has read it.
#[test]
fn the_end_waits_for_a_slow_log() {
    let g = Guest::new();
    let output = g.opened(Output {});
    let mut control = g.run("echo last words");
    let begun = Instant::now();
    let slow = std::thread::spawn(move || {
        std::thread::sleep(Duration::from_millis(1500));
        output.drain();
    });
    assert_eq!(control.exited(), 0);
    let took = begun.elapsed();
    assert!(
        took > Duration::from_millis(1200) && took < Duration::from_secs(4),
        "the workload's end came after {took:?}"
    );
    slow.join().unwrap();
}

/// Firecracker drops what a host has not read within 2 s of the guest hanging up: the host hangs up first.
#[test]
fn a_slow_client_is_waited_for() {
    let g = Guest::new();
    let _control = g.run("sleep 100");
    let mut e = g.exec("echo out");
    assert_eq!(e.exec_result().0, "out\n");
    assert!(e.kept(), "the exec hung up before its client did");

    fs::write(g.dir.join("root/f"), "x").unwrap();
    let mut r = g.open(ReadFileRequest { path: "/f".into(), ..Default::default() });
    while !matches!(r.next().expect("the download ended early"), Msg::Done(_)) {}
    assert!(r.kept(), "the download hung up before its client did");

    let l = TcpListener::bind("127.0.0.1:0").unwrap();
    let port = u32::from(l.local_addr().unwrap().port());
    let mut d = g.opened(Dial { host: "127.0.0.1".into(), port, timeout_ms: 5000, ..Default::default() });
    d.send(End {});
    drop(l.accept().unwrap());
    assert!(matches!(d.next(), Some(Msg::End(_))));
    assert!(d.kept(), "the forward hung up before its client did");
}

/// Over vsock a guest that reads nothing never hears that the host hung up. It asks: an empty message fails then.
#[test]
fn a_blocked_write_asks_for_the_client() {
    let g = Guest::new();
    let _control = g.run("sleep 100");
    let l = TcpListener::bind("127.0.0.1:0").unwrap();
    let port = u32::from(l.local_addr().unwrap().port());
    let exec = g.exec("sleep 100");
    let dial = g.opened(Dial { host: "127.0.0.1".into(), port, timeout_ms: 5000, ..Default::default() });
    let _app = l.accept().unwrap(); // which never reads
    for mut c in [exec, dial] {
        let mut flood = c.0.try_clone().unwrap();
        let t = std::thread::spawn(move || {
            let data = encode(&ToGuest { msg: Some(To::Data(vec![b'x'; CHUNK])) });
            while flood.write_all(&data).is_ok() {}
        });
        match c.next() {
            Some(Msg::Stdout(d) | Msg::Data(d)) => assert!(d.is_empty()),
            other => panic!("{other:?} and no question"),
        }
        c.0.shutdown(std::net::Shutdown::Both).unwrap();
        t.join().unwrap();
    }
}

#[test]
fn bad_beginnings() {
    let g = Guest::new();
    let first = |bytes: &[u8]| {
        let mut s = g.dial();
        s.write_all(bytes).unwrap();
        let mut c = Conn(s);
        let f = c.failure();
        assert!(c.next().is_none(), "the connection is still open");
        f
    };
    let large = (MAX_FRAME as u32 + 1).to_le_bytes();
    let (code, message) = first(&large);
    assert!(code == 3 && message.contains("over the limit"), "{message}");
    assert_eq!(first(&[2, 0, 0, 0, 0xff, 0xff]).0, 3);
    assert_eq!(first(&encode(&Open { version: 1, oldest: 1, what: None })).0, 3);
    let (code, message) = first(&encode(&Open { version: 9, oldest: 8, what: Control {}.into() }));
    assert!(
        code == 9 && message.contains("kild-init is older") && message.contains("Start the service again"),
        "{message}"
    );
    let (code, message) = first(&encode(&Open { version: 0, oldest: 0, what: Control {}.into() }));
    assert!(code == 9 && message.contains("component is older"), "{message}");

    // The steps in the wrong order, and an oversized message in the middle of a conversation.
    let mut c = g.opened(Control {});
    c.send(Prepare {});
    assert_eq!(c.failure().0, 9);
    let mut c = g.opened(Control {});
    c.0.write_all(&large).unwrap();
    assert_eq!(c.failure().0, 3);
    let mut c = g.opened(Control {});
    c.send(Configure { args: args(&["true"]), ..Default::default() });
    c.send(Configure { args: args(&["true"]), ..Default::default() });
    assert_eq!(c.failure().0, 9);
    assert_eq!(g.open(Stats {}).failure().0, 9);
}
