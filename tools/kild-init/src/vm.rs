//! The VM's life: Configure, Prepare, Start, the workload's end, and the control connection that drives it.

use std::collections::HashMap;
use std::fs::{self, File};
use std::io::{Seek, Write};
use std::net::TcpListener;
use std::os::fd::{AsFd, OwnedFd};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering::Relaxed};
use std::sync::{Arc, Condvar, Mutex, PoisonError};
use std::thread;
use std::time::{Duration, Instant};

use crate::boot::{CGROUP, log};
use crate::conn::{Conn, broken};
use crate::fail::{Fail, Res, Why};
use crate::frame::ReadError;
use crate::mounts::{DISK, FILES};
use crate::output::Output;
use crate::proto::from_guest::Msg;
use crate::proto::to_guest::Msg as To;
use crate::proto::{
    Configure, Exited, Grown, Network, OomKill, Opened, Pong, Prepared, Quiesced, Renew, Renewed, StatsReply, ToGuest,
    VolumeInit, WarmUp, WarmedUp,
};
use crate::rules::exit_code;
use crate::spawn::{Children, Launch, null};
use crate::users::{self, User};
use crate::{cgroup, paths, renew, setup, sys};

/// All file mounts together. They are kept in memory, so there has to be a bound.
pub const MAX_FILES_BYTES: usize = 64 << 20;

/// How long the end waits, when the host gave no stop timeout.
const DEFAULT_STOP: Duration = Duration::from_secs(10);

/// After Exited the host hangs up, then the VM ends: this long is waited for a host that does not, and longer
/// for one that is not there (its process is being replaced) and would never learn the exit code. The last
/// messages of a VM have no setting: the host can always kill it.
const HANG_UP: Duration = Duration::from_secs(2);
const RETURN: Duration = Duration::from_secs(30);

pub struct Vm {
    /// Set outside a VM (--serve): the workload is a plain child process, in this directory.
    pub plain: Option<PathBuf>,
    pub exe: File,
    pub children: Children,
    pub output: Output,
    state: Mutex<State>,
    control: Mutex<Option<Arc<Conn>>>,
    control_changed: Condvar,
    /// The running requests, and whether the workload's end cuts them off. An exec is not cut off: its process
    /// ends with the workload, and its exit code is still sent.
    calls: Mutex<HashMap<u64, (bool, Arc<Conn>)>>,
    next_call: AtomicU64,
    /// How often this VM was made to stand still. A command whose connection ended since then goes on.
    pauses: AtomicU64,
    /// The ports of Dial.listen.
    pub listeners: Mutex<HashMap<u16, Arc<TcpListener>>>,
}

#[derive(Default)]
struct State {
    phase: Phase,
    config: Arc<Configure>,
    files_bytes: usize,
    user: User,
    prepared: Option<Prepared>,
    /// The size of each volume's disk when it was last looked at.
    disks: Vec<u64>,
    run: Option<Arc<Run>>,
    exited: Option<Exited>,
    /// The network this VM has now.
    network: Option<Network>,
    still: Still,
    warm: Warm,
    /// It was a template: its disks are mounted, and its network is set up over the old one.
    again: bool,
}

/// Where the VM is around a snapshot of it.
#[derive(Default, Clone, Copy, PartialEq)]
enum Still {
    #[default]
    No,
    Yes,
    Renewing,
}

/// The command of WarmUp.
#[derive(Default)]
enum Warm {
    #[default]
    No,
    Running,
    Done(WarmedUp),
}

#[derive(Default, Clone, PartialEq)]
enum Phase {
    #[default]
    New,
    Configured,
    Preparing,
    Prepared,
    Starting,
    Running,
    Ended,
    Failed(Fail),
}

/// The running workload.
pub struct Run {
    pub pid: i32,
    pub pidfd: OwnedFd,
    /// Its configuration, with the user resolved: an exec runs with it too.
    pub config: Configure,
    /// The variables an exec gets instead, since the workload was resumed as another one.
    pub env: Mutex<Option<Vec<String>>>,
}

impl Vm {
    pub fn new(exe: File, plain: Option<PathBuf>) -> Arc<Self> {
        Arc::new(Self {
            plain,
            exe,
            children: Children::default(),
            output: Output::default(),
            state: Mutex::default(),
            control: Mutex::default(),
            control_changed: Condvar::new(),
            calls: Mutex::default(),
            next_call: AtomicU64::new(0),
            pauses: AtomicU64::new(0),
            listeners: Mutex::default(),
        })
    }

    /// Refuses whoever is not the control connection while the VM stands still: a copy is reached by nobody
    /// before it is a machine of its own.
    pub fn awake(&self) -> Res<()> {
        if sys::lock(&self.state).still == Still::No {
            return Ok(());
        }
        Err(Fail::unavailable("the workload is being paused, saved or resumed right now: try again in a moment"))
    }

    pub fn pauses(&self) -> u64 {
        self.pauses.load(Relaxed)
    }

    /// Cuts every connection but the control one. The commands go on, their clients are told.
    pub fn hang_up_all(&self) {
        for (_, c) in sys::lock(&self.calls).values() {
            c.hang_up();
        }
        self.output.hang_up();
    }

    pub fn running(&self) -> Res<Arc<Run>> {
        let s = sys::lock(&self.state);
        let run = s.run.as_ref().filter(|_| s.phase == Phase::Running);
        run.cloned().ok_or_else(|| Fail::precondition("the workload is not running"))
    }

    /// Runs a request, up to `most` of them at once.
    pub fn call(&self, conn: &Arc<Conn>, cut_off: bool, most: usize, f: impl FnOnce() -> Res<()>) -> Res<()> {
        struct Done<'a>(&'a Vm, u64);
        impl Drop for Done<'_> {
            fn drop(&mut self) {
                sys::lock(&self.0.calls).remove(&self.1);
            }
        }
        let id = self.next_call.fetch_add(1, Relaxed);
        let mut calls = sys::lock(&self.calls);
        if calls.len() >= most {
            return Err(busy(most));
        }
        calls.insert(id, (cut_off, Arc::clone(conn)));
        drop(calls);
        let _done = Done(self, id);
        f()
    }

    pub fn opened(version: u32) -> Opened {
        Opened {
            version,
            init_version: env!("CARGO_PKG_VERSION").to_owned(),
            kernel: sys::kernel_release(),
            ..Default::default()
        }
    }

    /// Says something on the control connection of the moment. Without one it is lost, which is fine: a new one
    /// asks again (Prepare and Start are answered again) and gets Exited.
    fn tell(&self, m: impl Into<Msg>) {
        let conn = sys::lock(&self.control).clone();
        if let Some(c) = conn {
            let _ = c.send(m);
        }
    }

    pub fn serve_control(self: &Arc<Self>, conn: &Arc<Conn>, version: u32) -> Res<()> {
        // A host that stops reading must not stop the VM from ending.
        conn.send_timeout(Duration::from_secs(10));
        if conn.send(Self::opened(version)).is_err() {
            return Ok(());
        }
        if let Some(old) = sys::lock(&self.control).replace(Arc::clone(conn)) {
            old.hang_up();
        }
        self.control_changed.notify_all();
        log("the host is connected");
        let exited = sys::lock(&self.state).exited.clone();
        if let Some(e) = exited {
            conn.send_exited(&e);
        }
        let r = self.read_control(conn);
        if let Err(f) = &r {
            conn.fail(f);
        }
        let mut control = sys::lock(&self.control);
        if control.as_ref().is_some_and(|c| Arc::ptr_eq(c, conn)) {
            *control = None;
        }
        drop(control);
        self.control_changed.notify_all();
        Ok(())
    }

    fn read_control(self: &Arc<Self>, conn: &Arc<Conn>) -> Res<()> {
        loop {
            let m = match conn.receive::<ToGuest>() {
                Ok(m) => m.msg,
                Err(ReadError::Closed) => return Ok(()),
                Err(e) => return Err(broken(&e)),
            };
            match m {
                Some(To::Configure(c)) => self.configure(*c)?,
                Some(To::FileData(d)) => self.file_data(d.index, &d.data)?,
                Some(To::Prepare(_)) => self.prepare()?,
                Some(To::Start(_)) => self.start()?,
                Some(To::Signal(s)) => self.signal(s.number, s.all),
                Some(To::SetClock(t)) => {
                    if let Err(e) = sys::set_clock(t.unix_ns) {
                        log(&format!("the clock was not set: {}", crate::fail::text(&e)));
                    }
                }
                Some(To::GrowVolume(g)) => {
                    let vm = Arc::clone(self);
                    background("grow", move || vm.grow(g.index))?;
                }
                Some(To::Ping(p)) => drop(conn.send(Pong { id: p.id })),
                Some(To::WarmUp(w)) => self.warm_up(*w)?,
                Some(To::Quiesce(_)) => self.quiesce()?,
                Some(To::Renew(r)) => self.renew(*r)?,
                _ => return Err(Fail::invalid("this message does not belong on a control connection")),
            }
        }
    }

    fn configure(&self, c: Configure) -> Res<()> {
        let mut s = sys::lock(&self.state);
        if s.phase != Phase::New {
            return Err(Fail::precondition(
                "this VM has its configuration already: a VM runs one workload. Start a new VM for another one",
            ));
        }
        if c.args.is_empty() {
            return Err(Fail::invalid(
                "the image has no entrypoint or command and the spec gives none: set a start command",
            ));
        }
        let targets = c.volumes.iter().map(|v| &v.path).chain(c.files.iter().map(|f| &f.path));
        for path in targets {
            if !path.starts_with('/') || paths::clean(path)? == "/" {
                return Err(Fail::invalid(format!("the mount path {path:?} is not an absolute path below /")));
            }
        }
        s.config = Arc::new(c);
        for i in 0..s.config.files.len() {
            let p = self.file_path(&s.config, i);
            if self.plain.is_some() {
                let _ = p.parent().map(fs::create_dir_all);
            }
            File::create(&p).why(format!("make room for {}", s.config.files[i].path))?;
        }
        s.phase = Phase::Configured;
        Ok(())
    }

    /// Where the content of a file mount is.
    fn file_path(&self, c: &Configure, i: usize) -> PathBuf {
        match &self.plain {
            None => Path::new(FILES).join(i.to_string()),
            Some(root) => root.join(c.files[i].path.trim_start_matches('/')),
        }
    }

    fn file_data(&self, index: u32, data: &[u8]) -> Res<()> {
        let mut s = sys::lock(&self.state);
        if s.phase != Phase::Configured {
            return Err(Fail::precondition("the content of files comes after configure and before prepare"));
        }
        let i = index as usize;
        let name = s
            .config
            .files
            .get(i)
            .ok_or_else(|| Fail::invalid(format!("there is no file number {index}")))?
            .path
            .clone();
        s.files_bytes += data.len();
        if s.files_bytes > MAX_FILES_BYTES {
            return Err(Fail::exhausted(format!(
                "the service's mounted files are over {} together. Put large files in a volume or in the image",
                crate::rules::ibytes(MAX_FILES_BYTES as u64)
            )));
        }
        let open = File::options().append(true).open(self.file_path(&s.config, i));
        open.and_then(|mut f| f.write_all(data)).why(format!("write {name}"))
    }

    /// Ends a step: the next phase, or the failure, which every later step then gets as its answer.
    fn failed(&self, f: Fail) {
        log(&f.message);
        sys::lock(&self.state).phase = Phase::Failed(f.clone());
        let conn = sys::lock(&self.control).clone();
        if let Some(c) = conn {
            c.fail(&f);
            c.hang_up();
        }
    }

    /// In the background, so that pings are answered while a large image is copied into a volume.
    fn prepare(self: &Arc<Self>) -> Res<()> {
        let mut s = sys::lock(&self.state);
        match (&s.phase, &s.prepared) {
            (Phase::Configured, _) => s.phase = Phase::Preparing,
            (Phase::New, _) => return Err(Fail::precondition("configure comes before prepare")),
            (Phase::Failed(f), _) => return Err(f.clone()),
            // Asked again by a new control connection.
            (_, Some(p)) => {
                let p = p.clone();
                drop(s);
                self.tell(p);
                return Ok(());
            }
            (_, None) => return Ok(()), // still at it: the answer goes to whoever is connected then
        }
        let config = Arc::clone(&s.config);
        let (old, again) = (s.network.clone(), s.again);
        s.network = config.network.as_option().cloned();
        drop(s);
        let vm = Arc::clone(self);
        background("prepare", move || {
            let prepare = || {
                if vm.plain.is_some() {
                    Ok(plain_prepared(&config))
                } else {
                    setup::prepare(&config, again, old.as_ref())
                }
            };
            let caught = std::panic::catch_unwind(std::panic::AssertUnwindSafe(prepare));
            match caught
                .unwrap_or_else(|_| Err(Fail::internal("a bug in kild-init: it panicked while it prepared the VM")))
            {
                Err(f) => vm.failed(f),
                Ok((prepared, user)) => {
                    let mut s = sys::lock(&vm.state);
                    s.disks = if vm.plain.is_some() {
                        Vec::new()
                    } else {
                        (0..config.volumes.len()).map(setup::device_size).collect()
                    };
                    (s.phase, s.user, s.prepared) = (Phase::Prepared, user, Some(prepared.clone()));
                    drop(s);
                    log("the network, the volumes and the files are ready");
                    vm.tell(prepared);
                }
            }
        })
    }

    fn start(self: &Arc<Self>) -> Res<()> {
        let mut s = sys::lock(&self.state);
        match &s.phase {
            Phase::Prepared => s.phase = Phase::Starting,
            Phase::Failed(f) => return Err(f.clone()),
            Phase::Running | Phase::Ended => {
                drop(s);
                self.tell(crate::proto::Started {});
                return Ok(());
            }
            Phase::Starting => return Ok(()),
            _ => return Err(Fail::precondition("prepare comes before start, and has to be answered first")),
        }
        let mut config = Configure::clone(&s.config);
        config.user = users::pack(&s.user);
        drop(s);
        match self.start_workload(config) {
            Ok(()) => {
                log("the workload runs");
                self.tell(crate::proto::Started {});
            }
            Err(f) => self.failed(f),
        }
        Ok(())
    }

    /// Runs a command before the workload, in the background as prepare does.
    fn warm_up(self: &Arc<Self>, w: WarmUp) -> Res<()> {
        let mut s = sys::lock(&self.state);
        if let Warm::Done(done) = &s.warm {
            let done = done.clone(); // asked again by a new control connection
            drop(s);
            self.tell(done);
            return Ok(());
        }
        if s.phase != Phase::Prepared {
            return Err(Fail::precondition("a warm-up comes after prepared and before start"));
        }
        if matches!(s.warm, Warm::Running) {
            return Ok(());
        }
        s.warm = Warm::Running;
        let mut config = Configure::clone(&s.config);
        config.user = users::pack(&s.user);
        drop(s);
        let vm = Arc::clone(self);
        background("warm-up", move || {
            let done = renew::warm_up(&vm, &config, &w.args, w.timeout_ms);
            log(&format!("the command before the workload ended with {}", done.code));
            sys::lock(&vm.state).warm = Warm::Done(done.clone());
            vm.tell(done);
        })
    }

    /// Makes everything stand still. Asked again, it does it again: nothing moves meanwhile.
    fn quiesce(self: &Arc<Self>) -> Res<()> {
        let mut s = sys::lock(&self.state);
        if s.still == Still::Renewing || !matches!(s.phase, Phase::Prepared | Phase::Running) {
            return Err(Fail::precondition("only a VM that is ready to start its workload or runs it can be saved"));
        }
        let (run, network, again) = (s.run.clone(), s.network.clone(), s.still == Still::Yes);
        s.still = Still::Yes;
        drop(s);
        let vm = Arc::clone(self);
        background("quiesce", move || {
            vm.pauses.fetch_add(1, Relaxed);
            // Turned off already, when this is the second time.
            let r = renew::stop(&vm, run.as_deref(), network.as_ref().filter(|_| !again));
            if r.is_err() {
                sys::lock(&vm.state).still = Still::No;
            }
            vm.tell(Quiesced { error: r.err().map_or(String::new(), |f| f.message), ..Default::default() });
        })
    }

    fn renew(self: &Arc<Self>, r: Renew) -> Res<()> {
        let mut s = sys::lock(&self.state);
        match s.still {
            Still::Yes => s.still = Still::Renewing,
            Still::Renewing => return Ok(()), // the answer goes to whoever is connected then
            Still::No => {
                drop(s);
                self.tell(Renewed {});
                return Ok(());
            }
        }
        let (run, old) = (s.run.clone(), s.network.clone());
        drop(s);
        let vm = Arc::clone(self);
        background("renew", move || {
            if let Err(f) = renew::renew(&vm, &r, run.as_deref(), old.as_ref()) {
                return vm.failed(f);
            }
            let mut s = sys::lock(&vm.state);
            if r.template && !r.same_vm {
                // Everything but the disks is told again, by the one that starts from it.
                (s.phase, s.prepared, s.warm, s.files_bytes, s.again) = (Phase::New, None, Warm::No, 0, true);
            } else if !r.same_vm && !r.template {
                s.network = r.network.as_option().cloned();
            }
            s.still = Still::No;
            drop(s);
            log("the VM goes on after a snapshot");
            vm.tell(Renewed {});
        })
    }

    fn start_workload(self: &Arc<Self>, mut config: Configure) -> Res<()> {
        let (out, out_w) = sys::pipe().why("make a pipe")?;
        let (err, err_w) = sys::pipe().why("make a pipe")?;
        if let Some(root) = &self.plain {
            config.cwd = root.join(config.cwd.trim_start_matches('/')).to_string_lossy().into_owned();
        }
        let vm = self.plain.is_none();
        let started = self.children.launch(
            &self.exe,
            Launch {
                kind: if vm { c"workload" } else { c"plain" },
                config: &config,
                stdio: if config.tty { [null()?, null()?, null()?] } else { [null()?, out_w, err_w] },
                flags: if vm { libc::CLONE_NEWPID as u64 } else { 0 },
                cgroup: vm.then(|| File::open(CGROUP).why("open the workload's cgroup")).transpose()?,
                join: None,
            },
        )?;
        self.output.start(if config.tty { [started.tty, None] } else { [Some(out), Some(err)] });
        let run = Arc::new(Run { pid: started.pid, pidfd: started.pidfd, config, env: Mutex::default() });
        let mut s = sys::lock(&self.state);
        s.run = Some(Arc::clone(&run));
        s.phase = Phase::Running;
        drop(s);
        if vm {
            let vm = Arc::clone(self);
            background("oom", move || vm.watch_memory())?;
        }
        let vm = Arc::clone(self);
        background("end", move || vm.end(&run))
    }

    fn signal(&self, number: u32, all: bool) {
        let Ok(run) = self.running() else { return }; // it ended meanwhile
        let Some(n) = i32::try_from(number).ok().filter(|n| (1..=64).contains(n)) else {
            return log(&format!("signal {number} does not exist"));
        };
        let sent = match (all, &self.plain) {
            (false, _) => sys::pidfd_signal(&run.pidfd, n),
            (true, Some(_)) => {
                sys::kill_group(run.pid, n);
                Ok(())
            }
            (true, None) if n == libc::SIGKILL => fs::write(format!("{CGROUP}/cgroup.kill"), "1"),
            (true, None) => fs::read_to_string(format!("{CGROUP}/cgroup.procs")).map(|pids| {
                for p in pids.lines().filter_map(|l| l.parse().ok()).filter_map(|p: i32| sys::pidfd_open(p).ok()) {
                    let _ = sys::pidfd_signal(&p, n);
                }
            }),
        };
        if let Err(e) = sent {
            log(&format!("signal {n} was not sent: {}", crate::fail::text(&e)));
        }
    }

    fn grow(&self, index: u32) {
        let i = index as usize;
        let old = sys::lock(&self.state).disks.get(i).copied();
        let r = match old {
            None => Err(Fail::invalid(format!("the VM has no volume number {index}"))),
            Some(old) => {
                let size = setup::new_device_size(i, old);
                if let Some(d) = sys::lock(&self.state).disks.get_mut(i) {
                    *d = size;
                }
                setup::grow(i)
            }
        };
        let (size_bytes, error) = r.map_or_else(|f| (0, f.message), |size| (size, String::new()));
        self.tell(Grown { index, size_bytes, error });
    }

    pub fn stats(&self) -> Res<StatsReply> {
        self.running()?;
        let cgroup = if self.plain.is_some() { "/nonexistent" } else { CGROUP };
        let mut r = cgroup::stats(|f| fs::read_to_string(format!("{cgroup}/{f}")).unwrap_or_default());
        let disk = self.plain.as_deref().unwrap_or(Path::new(DISK));
        (r.disk_total_bytes, r.disk_used_bytes) =
            sys::cstr(disk).and_then(|d| sys::disk_usage(&d)).why("read the size of the writable disk")?;
        Ok(r)
    }

    /// Gives a file mount new content in place: the same inode, owner and mode, so that the mount shows it.
    pub fn reload_file(&self, path: &str, content: &[u8]) -> Res<()> {
        let p = self.mounted_file(path)?;
        let write = File::options().write(true).truncate(true).open(p).and_then(|mut f| {
            f.rewind()?;
            f.write_all(content)
        });
        write.why(format!("rewrite {path}"))
    }

    pub fn mounted_file(&self, path: &str) -> Res<PathBuf> {
        let wanted = paths::clean(path)?;
        let config = Arc::clone(&sys::lock(&self.state).config);
        let found = config.files.iter().position(|f| paths::clean(&f.path).is_ok_and(|p| p == wanted));
        found.map(|i| self.file_path(&config, i)).ok_or_else(|| {
            Fail::invalid(format!(
                "{path} is not mounted in this workload; adding or moving a file mount needs a redeploy"
            ))
        })
    }

    /// Reports each process the kernel killed because the workload's memory ran out.
    fn watch_memory(&self) {
        let path = format!("{CGROUP}/memory.events");
        let Ok(f) = File::open(&path) else { return };
        let mut told = 0;
        while sys::lock(&self.state).exited.is_none() {
            // Reading arms the next notification of the open file.
            let text = std::io::read_to_string(&f).unwrap_or_default();
            let count = cgroup::keyed(&text, "oom_kill");
            if count > told {
                told = count;
                self.tell(OomKill { count });
            }
            if sys::poll([(Some(f.as_fd()), libc::POLLPRI)], -1).is_err() || (&f).rewind().is_err() {
                return;
            }
        }
    }

    /// Waits for the workload's end, then ends the VM: exec sessions, volumes, the output, Exited, power.
    fn end(self: &Arc<Self>, run: &Run) {
        let code = exit_code(self.children.wait(run.pid));
        log(&format!("the workload ended with {code}"));
        let mut s = sys::lock(&self.state);
        s.phase = Phase::Ended;
        let config = Arc::clone(&s.config);
        drop(s);

        let ms = config.stop_timeout_ms;
        let end = Instant::now() + if ms == 0 { DEFAULT_STOP } else { Duration::from_millis(ms.into()) };
        self.children.kill_all();
        for (_, c) in sys::lock(&self.calls).values().filter(|(cut_off, _)| *cut_off) {
            c.hang_up();
        }
        let soon = Instant::now() + Duration::from_secs(1);
        while !sys::lock(&self.calls).is_empty() && Instant::now() < soon {
            thread::sleep(Duration::from_millis(5));
        }
        let mut last = Exited { code, ..Default::default() };
        if self.plain.is_some() {
            sys::kill_group(run.pid, libc::SIGKILL); // what is left of it: a VM has a pid namespace for this
        } else {
            let events = fs::read_to_string(format!("{CGROUP}/memory.events")).unwrap_or_default();
            last.oom_killed = cgroup::keyed(&events, "oom_kill") > 0;
            last.error = setup::unmount(config.volumes.iter().map(|v| v.name.clone()).collect(), end);
        }
        // The output was read all along; what is left gets a second even when unmounting took all the time.
        if !self.output.wait_drained(end.max(Instant::now() + Duration::from_secs(1))) {
            log("the last of the workload's output was not read in time");
        }
        self.say_goodbye(last);
        if self.plain.is_some() {
            std::process::exit(0);
        }
        sys::power_off()
    }

    fn say_goodbye(&self, last: Exited) {
        sys::lock(&self.state).exited = Some(last.clone());
        // Either this finds the control connection, or a new one finds the Exited.
        let conn = sys::lock(&self.control).clone();
        if let Some(c) = &conn {
            c.send_exited(&last);
        }
        let mut met = conn.is_some();
        let mut end = Instant::now() + if met { HANG_UP } else { RETURN };
        let mut control = sys::lock(&self.control);
        while !met || control.is_some() {
            if !met && control.is_some() {
                (met, end) = (true, Instant::now() + HANG_UP);
            }
            let left = end.saturating_duration_since(Instant::now());
            if left.is_zero() {
                return;
            }
            control = self.control_changed.wait_timeout(control, left).unwrap_or_else(PoisonError::into_inner).0;
        }
    }
}

/// What Prepare finds outside a VM: the user is whoever runs this, and the volumes are not mounted.
fn plain_prepared(c: &Configure) -> (Prepared, User) {
    let (uid, gid) = sys::ids();
    let init = |i: usize| VolumeInit {
        index: u32::try_from(i).unwrap_or(u32::MAX),
        outcome: "owned".into(),
        owner: format!("{uid}:{gid}"),
        ..Default::default()
    };
    let volumes = c.volumes.iter().enumerate().filter(|(_, v)| v.init).map(|(i, _)| init(i)).collect();
    (Prepared { uid, gid, volumes, ..Default::default() }, User { uid, gid, groups: Vec::new() })
}

pub fn busy(most: usize) -> Fail {
    Fail::exhausted(format!(
        "{most} requests run in this VM already (commands, port forwards, file transfers): end some of them, or try again shortly"
    ))
}

fn background(name: &str, f: impl FnOnce() + Send + 'static) -> Res<()> {
    thread::Builder::new().name(name.to_owned()).spawn(f).map(drop).why("start a thread")
}
