//! The start of kild-init, as a VM's first process and as a test server.

use std::fs::{self, File};
use std::io::Write;
use std::os::unix::net::UnixListener;
use std::sync::{Arc, OnceLock};
use std::thread;

use crate::fail::{Fail, Res, Why};
use crate::mounts::{DISK, FILES, IMAGE, NODEV, NOEXEC, NOSUID, RDONLY, ROOT, VOLUMES};
use crate::proto::Limits;
use crate::server::{self, Listener};
use crate::sys;
use crate::vm::Vm;

/// The workload's cgroup. kild-init lives in another one beside it.
pub const CGROUP: &str = "/sys/fs/cgroup/workload";
const OWN_CGROUP: &str = "/sys/fs/cgroup/init";

/// Memory the workload cannot take from kild-init, however hard it presses.
const OWN_MEMORY: &str = "16777216";

/// Descriptors kild-init may have open: its requests, and the directories below one that is being removed.
const OWN_FILES: u64 = 4096;

static KMSG: OnceLock<File> = OnceLock::new();

/// A short message for whoever reads the VM's console. Never what the workload's variables or files hold.
pub fn log(text: &str) {
    say(6, text);
}

/// One that has to be seen: the kernel shows its quiet console only what is as serious as an error, and the host
/// shows the console's last lines when a VM ends without a word.
fn alarm(text: &str) {
    say(2, text);
}

fn say(level: u8, text: &str) {
    let line = text.replace(['\n', '\r'], " ");
    match KMSG.get() {
        Some(k) => drop({ k }.write_all(format!("<{level}>kild-init: {line}\n").as_bytes())),
        None => drop(writeln!(std::io::stderr(), "kild-init: {line}")),
    }
}

/// A panic's own text may hold data: only where it happened is written.
fn quiet_panics() {
    std::panic::set_hook(Box::new(|p| {
        let at = p.location().map_or("an unknown place".to_owned(), |l| format!("{}:{}", l.file(), l.line()));
        alarm(&format!("a bug: it panicked at {at}"));
    }));
}

/// The life of a VM's first process.
pub fn init() -> ! {
    match boot() {
        Ok((vm, listener)) => server::serve(&vm, &listener),
        Err(f) => {
            alarm(&format!("the VM cannot start: {}", f.message));
            sys::power_off()
        }
    }
}

fn boot() -> Res<(Arc<Vm>, Listener)> {
    sys::ignore_sigpipe();
    sys::umask(0o022);
    new_root()?;
    standard_descriptors()?;
    if let Ok(k) = File::options().write(true).open("/dev/kmsg") {
        let _ = KMSG.set(k);
    }
    quiet_panics();
    let exe = File::open("/proc/self/exe").why("open kild-init's own program")?;
    // Before anything else: the host waits for this port.
    let listener = sys::vsock_listen(Limits::LIMITS_VSOCK_PORT as u32)
        .why("listen on the vsock port (does the VM have a vsock device?)")?;
    if let Err(f) = own_cgroup() {
        // Without it no workload starts, and the host is told so then, with the reason.
        log(&f.message);
    }
    let _ = sys::set_no_file(OWN_FILES);
    let vm = Vm::new(exe, None);
    reaper(&vm)?;
    log(&format!("version {} is ready", env!("CARGO_PKG_VERSION")));
    Ok((vm, Listener::Vsock(listener)))
}

/// Leaves the initramfs for a tmpfs, as switch_root(8) does: pivot_root(2), which the workload's process needs,
/// refuses to work while "/" is the kernel's first filesystem.
fn new_root() -> Res<()> {
    const NEW: &str = "/new";
    let dir = |p: &str| fs::create_dir_all(format!("{NEW}{p}")).why(format!("create {p}"));
    let mount = |kind: &str, at: &str, flags, data: &str| {
        dir(at)?;
        sys::mount(kind, &format!("{NEW}{at}"), kind, flags, data).why(format!("mount {at}"))
    };
    fs::create_dir_all(NEW).why("create the new root")?;
    sys::mount("tmpfs", NEW, "tmpfs", NOSUID, "mode=755").why("mount the new root")?;
    mount("proc", "/proc", NOSUID | NODEV | NOEXEC, "")?;
    mount("sysfs", "/sys", NOSUID | NODEV | NOEXEC, "")?;
    mount("devtmpfs", "/dev", NOSUID, "mode=755")?;
    mount("cgroup2", "/sys/fs/cgroup", NOSUID | NODEV | NOEXEC, "")?;
    mount("tmpfs", "/run", NOSUID | NODEV, "mode=755")?;
    for p in ["/etc", IMAGE, DISK, ROOT, VOLUMES, FILES] {
        dir(p)?;
    }
    // Read-only, so that a workload that is root cannot write to kild-init's program through /proc/<pid>/exe.
    let _ = sys::mount("", "/", "", RDONLY | libc::MS_REMOUNT, "");
    std::env::set_current_dir(NEW).why("enter the new root")?;
    sys::mount(".", "/", "", libc::MS_MOVE, "").why("move the new root into place")?;
    std::os::unix::fs::chroot(".").and_then(|()| std::env::set_current_dir("/")).why("enter the new root")
}

/// 0, 1 and 2 are the console when the kernel found one. Closed, the next files would get their numbers.
fn standard_descriptors() -> Res<()> {
    let console = File::options().read(true).write(true).open("/dev/console");
    let f = console.or_else(|_| File::options().read(true).write(true).open("/dev/null")).why("open /dev/null")?;
    // It may have one of the three numbers itself: a high one takes its place before they are set.
    let high = sys::duplicate_high(&f).why("open the console")?;
    drop(f);
    for fd in 0..3 {
        sys::duplicate_to(&high, fd).why("open the console")?;
    }
    Ok(())
}

fn own_cgroup() -> Res<()> {
    let write = |file: String, value: &str| fs::write(&file, value).why(format!("write {value} to {file}"));
    fs::create_dir_all(OWN_CGROUP).why("make kild-init's cgroup")?;
    write(format!("{OWN_CGROUP}/cgroup.procs"), "0")?;
    for controller in ["+memory", "+pids"] {
        write("/sys/fs/cgroup/cgroup.subtree_control".to_owned(), controller)?;
    }
    write(format!("{OWN_CGROUP}/memory.min"), OWN_MEMORY)?;
    write("/proc/self/oom_score_adj".to_owned(), "-1000")
}

fn reaper(vm: &Arc<Vm>) -> Res<()> {
    let vm = Arc::clone(vm);
    let reap = move || vm.children.reap();
    thread::Builder::new().name("reaper".to_owned()).spawn(reap).map(drop).why("start a thread")
}

/// The same server on a unix socket, with the workload as a child process: for tests, never in a VM (lib.rs).
pub fn serve(socket: &str, root: Option<&str>) -> i32 {
    sys::ignore_sigpipe();
    quiet_panics();
    let start = || -> Res<(Arc<Vm>, Listener)> {
        let root = fs::canonicalize(root.unwrap_or("/")).why("find the root directory")?;
        let exe = File::open("/proc/self/exe").why("open kild-init's own program")?;
        let _ = fs::remove_file(socket);
        let listener = UnixListener::bind(socket).why(format!("listen on {socket}"))?;
        let vm = Vm::new(exe, Some(root));
        reaper(&vm)?;
        Ok((vm, Listener::Unix(listener)))
    };
    match start() {
        Ok((vm, listener)) => server::serve(&vm, &listener),
        Err(Fail { message, .. }) => {
            log(&message);
            1
        }
    }
}
