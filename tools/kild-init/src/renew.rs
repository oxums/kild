//! What a VM does around a snapshot of it (D359): it stands still while it is saved, and becomes somebody of its
//! own before anything in it goes on. Also the commands it runs besides the workload: the warm-up and the hook.
//!
//! The order matters. Between a resume and the new random numbers, two copies of one snapshot are the same
//! machine: the kernel only learns of the resume a moment later (VMGenID, Firecracker's docs/snapshotting/
//! random-for-clones.md). So nothing of the workload runs, and the network is off, until renew is through.

use std::fs::{self, File, Permissions};
use std::io::Read;
use std::os::fd::AsFd;
use std::os::unix::fs::PermissionsExt;
use std::path::{Path, PathBuf};
use std::thread;
use std::time::{Duration, Instant};

use crate::boot::CGROUP;
use crate::fail::{Fail, Res, Why};
use crate::mounts::{BOOT_ID, BOOT_ID_FILE, NODEV, NOEXEC, NOSUID, RDONLY, ROOT};
use crate::proto::{Configure, Network, Renew, WarmedUp};
use crate::rules::exit_code;
use crate::spawn::{Launch, null};
use crate::vm::{Run, Vm};
use crate::{cgroup, net, paths, setup, sys};

/// A process that waits for a disk cannot be stopped. The host has a limit for the whole step besides.
const FREEZE: Duration = Duration::from_secs(10);

/// The cgroup of the hook: the workload's own stands still.
const HOOK_CGROUP: &str = "/sys/fs/cgroup/hook";

/// What is kept of a command's output, for a person.
const OUTPUT: usize = 4096;

/// The least the host has to send: a key of the kernel's generator (ChaCha20).
const ENTROPY: usize = 32;

/// Stops or releases every process of the workload.
fn freeze(vm: &Vm, run: &Run, on: bool) -> Res<()> {
    if vm.plain.is_some() {
        sys::kill_group(run.pid, if on { libc::SIGSTOP } else { libc::SIGCONT });
        return Ok(());
    }
    let file = |f: &str| format!("{CGROUP}/{f}");
    let state = if on { "1" } else { "0" };
    fs::write(file("cgroup.freeze"), state).why("stop the workload for the snapshot")?;
    if !on {
        return Ok(());
    }
    let end = Instant::now() + FREEZE;
    loop {
        let events = fs::read_to_string(file("cgroup.events")).why("see whether the workload stands still")?;
        if cgroup::keyed(&events, "frozen") == 1 {
            return Ok(());
        }
        if Instant::now() > end {
            let _ = freeze(vm, run, false);
            return Err(Fail::precondition(format!(
                "the workload did not stand still within {} s: one of its processes waits for a disk. It goes on; try \
                 again shortly",
                FREEZE.as_secs()
            )));
        }
        thread::sleep(Duration::from_millis(1));
    }
}

/// Everything stands still and is on the disks, and the network is off: what is saved now can send nothing with
/// this VM's address, whoever resumes it. On an error the workload goes on.
pub fn stop(vm: &Vm, run: Option<&Run>, network: Option<&Network>) -> Res<()> {
    if let Some(r) = run {
        freeze(vm, r, true)?;
    }
    vm.hang_up_all();
    if vm.plain.is_some() {
        return Ok(());
    }
    sys::sync();
    let off = network.map_or(Ok(()), net::detach);
    if off.is_err() {
        let _ = network.map(|n| net::configure(n, &n.mac));
        let _ = run.map(|r| freeze(vm, r, false));
    }
    off
}

/// The first thing after a resume. When it fails, the workload still stands still.
pub fn renew(vm: &Vm, r: &Renew, run: Option<&Run>, old: Option<&Network>) -> Res<()> {
    if vm.plain.is_none() {
        if r.entropy.len() < ENTROPY {
            return Err(Fail::invalid(format!("renew needs at least {ENTROPY} bytes of entropy")));
        }
        // Also for a VM that goes on: its random numbers are in the snapshot too.
        sys::reseed(&r.entropy).why("start new random numbers")?;
        sys::set_clock(r.unix_ns).why("set the clock")?;
        if r.same_vm {
            old.map_or(Ok(()), |n| net::configure(n, &n.mac)).map_err(|f| f.during("turn the network on again"))?;
        } else {
            net::end_connections().map_err(|f| f.during("end the connections from before the snapshot"))?;
            identity(r, run)?;
        }
    }
    if r.same_vm {
        return run.map_or(Ok(()), |run| freeze(vm, run, false));
    }
    if r.template {
        return match run {
            None => Ok(()),
            Some(_) => Err(Fail::precondition("this VM's workload runs already: it is no template")),
        };
    }
    let Some(run) = run else {
        return Err(Fail::precondition("this VM has no workload yet: it is a template, and renew has to say so"));
    };
    if vm.plain.is_none() {
        setup::names(&r.hostname, r.network.as_option())?;
        if let Some(n) = r.network.as_option() {
            net::configure(n, old.map_or(n.mac.as_str(), |o| o.mac.as_str()))
                .map_err(|f| f.during("set up the VM's network"))?;
        }
    }
    if !r.env.is_empty() {
        *sys::lock(&run.env) = Some(r.env.clone());
    }
    if !r.hook.is_empty() {
        let mut c = run.config.clone();
        c.env = run.env();
        let done = hook(vm, &c, &r.hook, r.hook_timeout_ms, run)?;
        if let Some(why) = trouble(&done, r.hook_timeout_ms) {
            return Err(Fail::precondition(format!("the resume hook {:?} {why}", r.hook.join(" "))));
        }
    }
    freeze(vm, run, false)
}

/// What went wrong with a command; None when nothing did.
fn trouble(w: &WarmedUp, limit_ms: u32) -> Option<String> {
    let said = if w.output.is_empty() { "it wrote nothing".to_owned() } else { format!("it wrote: {}", w.output) };
    match w {
        WarmedUp { timed_out: true, .. } => Some(format!("did not end within {limit_ms} ms; {said}")),
        WarmedUp { code: 0, .. } => None,
        WarmedUp { code, .. } => Some(format!("ended with {code}; {said}")),
    }
}

/// Makes the VM another machine: every place where Linux keeps who it is.
fn identity(r: &Renew, run: Option<&Run>) -> Res<()> {
    if !r.machine_id.is_empty() {
        let text = format!("{}\n", r.machine_id);
        // An image without /etc has no program that would look there.
        if let Some(p) = in_root("/etc/machine-id").filter(|p| p.parent().is_some_and(Path::is_dir)) {
            fs::write(&p, &text)
                .and_then(|()| fs::set_permissions(&p, Permissions::from_mode(0o444)))
                .why("write a new /etc/machine-id")?;
        }
        if let Some(p) = in_root("/var/lib/dbus/machine-id").filter(|p| p.is_file()) {
            fs::write(p, &text).why("write a new /var/lib/dbus/machine-id")?;
        }
        // A seed that two machines start from is worse than none.
        for seed in ["/var/lib/systemd/random-seed", "/var/lib/urandom/random-seed"] {
            let _ = in_root(seed).map(fs::remove_file);
        }
    }
    let first = !r.boot_id.is_empty() && !Path::new(BOOT_ID_FILE).exists();
    if !r.boot_id.is_empty() {
        fs::write(BOOT_ID_FILE, format!("{}\n", r.boot_id)).why("write a new boot id")?;
    }
    let Some(run) = run else { return Ok(()) }; // it starts with them (child.rs)
    let boot_id = first
        .then(|| sys::copy_mount(BOOT_ID_FILE, NOSUID | NODEV | NOEXEC | RDONLY))
        .transpose()
        .why("show a new boot id")?;
    // In a thread that never comes back: it is in the workload's namespaces afterwards.
    let enter = || -> Res<()> {
        sys::unshare(libc::CLONE_FS)
            .and_then(|()| sys::setns(run.pidfd.as_fd(), libc::CLONE_NEWNS | libc::CLONE_NEWUTS))
            .why("join the workload's namespaces")?;
        if !r.hostname.is_empty() {
            sys::set_hostname(&r.hostname).why(format!("set the hostname {:?}", r.hostname))?;
        }
        boot_id.as_ref().map_or(Ok(()), |m| sys::attach_mount(m, BOOT_ID)).why("show a new boot id")
    };
    thread::scope(|s| {
        let t = thread::Builder::new().spawn_scoped(s, enter).why("start a thread")?;
        t.join().unwrap_or_else(|_| Err(Fail::internal("a bug in kild-init: it panicked in the workload's namespaces")))
    })
}

/// Where a path of the workload is in kild-init's own view, with the image's links followed inside it. The
/// workload stands still or has not started: nobody changes a link meanwhile.
fn in_root(path: &str) -> Option<PathBuf> {
    let at = |p: &str| Path::new(ROOT).join(p.trim_start_matches('/'));
    let link = |p: &str| {
        let m = fs::symlink_metadata(at(p))?;
        Ok(if m.is_symlink() { Some(fs::read_link(at(p))?.to_string_lossy().into_owned()) } else { None })
    };
    paths::resolve(path, false, link).ok().map(|p| at(&p))
}

/// The hook runs beside a workload that stands still, with a limit like the workload's own.
fn hook(vm: &Vm, c: &Configure, args: &[String], timeout_ms: u32, run: &Run) -> Res<WarmedUp> {
    if vm.plain.is_none() {
        setup::limit(HOOK_CGROUP, &c.limit)?;
    }
    let done = command(vm, c, args, timeout_ms, HOOK_CGROUP, Some(run));
    let _ = fs::remove_dir(HOOK_CGROUP);
    done
}

/// The warm-up, or a template's hook: the workload has not started, and its cgroup is free.
pub fn warm_up(vm: &Vm, c: &Configure, args: &[String], timeout_ms: u32) -> WarmedUp {
    let failed = |f: Fail| WarmedUp { code: 127, output: f.message, ..Default::default() };
    command(vm, c, args, timeout_ms, CGROUP, None).unwrap_or_else(failed)
}

/// Runs a command to its end as the workload would run, beside it (`run`) or in its place. All of the cgroup
/// ends with it.
fn command(vm: &Vm, c: &Configure, args: &[String], timeout_ms: u32, cgroup: &str, run: Option<&Run>) -> Res<WarmedUp> {
    let in_vm = vm.plain.is_none();
    let mut config = c.clone();
    (config.args, config.tty) = (args.to_vec(), false);
    if let (Some(root), None) = (&vm.plain, run) {
        config.cwd = root.join(config.cwd.trim_start_matches('/')).to_string_lossy().into_owned();
    }
    let (mut out, out_w) = sys::pipe().why("make a pipe")?;
    let err_w = out_w.try_clone().why("make a pipe")?;
    let launch = Launch {
        kind: match (in_vm, run) {
            (false, _) => c"plain",
            (true, None) => c"workload",
            (true, Some(_)) => c"exec",
        },
        config: &config,
        stdio: [null()?, out_w, err_w],
        flags: if in_vm && run.is_none() { libc::CLONE_NEWPID as u64 } else { 0 },
        cgroup: in_vm.then(|| File::open(cgroup).why("open the command's cgroup")).transpose()?,
        join: run.filter(|_| in_vm).map(|r| r.pidfd.as_fd()),
    };
    let started = vm.children.launch(&vm.exe, launch)?;
    thread::scope(|s| {
        let read = thread::Builder::new().spawn_scoped(s, move || {
            let (mut last, mut buf) = (Vec::new(), [0; OUTPUT]);
            while let Ok(n @ 1..) = out.read(&mut buf) {
                last.extend_from_slice(&buf[..n]);
                last.drain(..last.len().saturating_sub(OUTPUT));
            }
            String::from_utf8_lossy(&last).trim().to_owned()
        });
        let limit = if timeout_ms == 0 { -1 } else { i32::try_from(timeout_ms).unwrap_or(i32::MAX) };
        let ended = sys::poll([(Some(started.pidfd.as_fd()), libc::POLLIN)], limit).is_ok_and(|[r]| r != 0);
        if in_vm {
            let _ = fs::write(format!("{cgroup}/cgroup.kill"), "1");
        } else {
            sys::kill_group(started.pid, libc::SIGKILL);
        }
        let code = exit_code(vm.children.wait(started.pid));
        let output = read.why("start a thread")?.join().unwrap_or_default();
        Ok(WarmedUp { code, timed_out: !ended, output, ..Default::default() })
    })
}

impl Run {
    /// The environment of a command that is run now.
    pub fn env(&self) -> Vec<String> {
        sys::lock(&self.env).clone().unwrap_or_else(|| self.config.env.clone())
    }
}
