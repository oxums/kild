//! The process that becomes the workload, or a command run beside it. It starts as kild-init again, with one
//! thread and no descriptors but its own, so everything here is ordinary code. It never returns: it ends as
//! another program, or says why on descriptor 3.

use std::fs::{self, DirBuilder, File};
use std::io::{ErrorKind, Read, Write};
use std::os::fd::{AsFd, FromRawFd};
use std::os::unix::fs::{DirBuilderExt, FileTypeExt, MetadataExt, OpenOptionsExt, symlink};
use std::os::unix::net::UnixStream;
use std::panic::{AssertUnwindSafe, catch_unwind};
use std::path::Path;

use crate::fail::{Fail, Res, Why};
use crate::frame;
use crate::mounts::{
    self, BOOT_ID, BOOT_ID_FILE, DEVICES, LINKS, MASKED, NODEV, NOEXEC, NOSUID, RDONLY, READ_ONLY, ROOT,
};
use crate::proto::Configure;
use crate::rules::{capability_mask, environment, look_path};
use crate::spawn::{ERROR, TERMINAL, TRYING};
use crate::{paths, sys, users};

const NAMESPACES: i32 = libc::CLONE_NEWNS | libc::CLONE_NEWUTS | libc::CLONE_NEWIPC | libc::CLONE_NEWCGROUP;

pub fn main(kind: &str) -> ! {
    // SAFETY: sys::start put the channel at number 3, and nothing else uses it.
    let mut channel = unsafe { UnixStream::from_raw_fd(3) };
    sys::close_on_exec(&channel);
    std::panic::set_hook(Box::new(|_| {})); // the panic goes to the channel, without its values
    let why = catch_unwind(AssertUnwindSafe(|| match run(kind, &mut channel) {
        Err(f) => f.message,
        Ok(never) => match never {},
    }))
    .unwrap_or_else(|_| "a bug in kild-init: it panicked while it prepared the process".to_owned());
    let _ = channel.write_all(&[ERROR]);
    let _ = channel.write_all(why.as_bytes());
    std::process::exit(127)
}

enum Never {}

fn run(kind: &str, channel: &mut UnixStream) -> Res<Never> {
    let c: Configure = frame::read(channel).map_err(|_| Fail::internal("kild-init's own message was cut off"))?;
    let plain = kind == "plain";
    if !plain {
        // kild-init is spared when memory runs out (-1000); the workload is not.
        fs::write("/proc/self/oom_score_adj", "0").why("set oom_score_adj")?;
    }
    let mut boot_id = None;
    match kind {
        "workload" => {
            if Path::new(BOOT_ID_FILE).exists() {
                let m = sys::copy_mount(BOOT_ID_FILE, NOSUID | NODEV | NOEXEC | RDONLY).why("show the boot id")?;
                boot_id = Some(m);
            }
            enter_new_root(&c)?;
        }
        "exec" => {
            // Born in the workload's pid namespace, where its first process is number 1.
            let first = sys::pidfd_open(1).why("find the workload")?;
            sys::setns(first.as_fd(), NAMESPACES).why("join the workload's namespaces")?;
        }
        _ => {}
    }
    let slave = c.tty.then(|| terminal(channel, kind)).transpose()?;
    if kind == "workload" {
        if !c.nested {
            restrict()?;
        }
        // After restrict, which mounts /proc/sys over itself.
        boot_id.map_or(Ok(()), |m| sys::attach_mount(&m, BOOT_ID)).why("show the boot id")?;
        make_dirs(&paths::clean(&c.cwd)?)?;
    }
    become_program(&c, plain, slave.as_ref(), channel)
}

/// Opens a terminal, hands our side of it to kild-init and returns the program's.
fn terminal(channel: &mut UnixStream, kind: &str) -> Res<File> {
    let path = if kind == "plain" { "/dev/ptmx" } else { "/dev/pts/ptmx" };
    let open = File::options().read(true).write(true).custom_flags(libc::O_NOCTTY).open(path);
    let master = open.why(format!("open a terminal ({path})"))?;
    let (number, slave) = sys::terminal(&master).why("open a terminal")?;
    if kind == "workload" {
        let console = "/dev/console";
        File::create(console).why("create /dev/console")?;
        bind(&format!("/dev/pts/{number}"), console, 0)?;
    }
    let fd = u32::try_from(std::os::fd::AsRawFd::as_raw_fd(&master)).unwrap_or(0);
    let mut message = vec![TERMINAL];
    message.extend(fd.to_le_bytes());
    channel.write_all(&message).why("hand the terminal over")?;
    channel.read_exact(&mut [0]).why("hand the terminal over")?;
    Ok(slave)
}

fn bind(source: &str, target: &str, attributes: u64) -> Res<()> {
    sys::copy_mount(source, attributes).and_then(|m| sys::attach_mount(&m, target)).why(format!("mount over {target}"))
}

/// New namespaces, and the overlay with everything mounted in it as "/".
fn enter_new_root(c: &Configure) -> Res<()> {
    // The cgroup namespace is made here and not by clone3: its root is then the workload's cgroup, not kild-init's.
    sys::unshare(NAMESPACES).why("make the workload's namespaces")?;
    if !c.hostname.is_empty() {
        sys::set_hostname(&c.hostname).why(format!("set the hostname {:?}", c.hostname))?;
    }
    sys::mount("", "/", "", libc::MS_REC | libc::MS_PRIVATE, "").why("make the mounts private")?;
    let mut binds = Vec::new();
    for b in mounts::binds(c) {
        let attributes = NOSUID | NODEV | if b.read_only { RDONLY } else { 0 };
        let m = sys::copy_mount(&b.source, attributes).why(format!("prepare the mount at {}", b.target))?;
        binds.push((b, m));
    }
    std::env::set_current_dir(ROOT).and_then(|()| sys::pivot_root_here()).why("make the image's files the root")?;

    // From here on every path is the workload's own: a link in the image leads to where it leads for it.
    for m in mounts::filesystems(c.shm_bytes, c.nested) {
        let target = make_dirs(m.target)?;
        match sys::mount(m.kind, &target, m.kind, m.flags, &m.data) {
            Err(e) if m.kind == "mqueue" && e.raw_os_error() == Some(libc::ENODEV) => {} // a kernel without it
            r => r.why(format!("mount {}", m.target))?,
        }
    }
    sys::umask(0);
    for (name, major, minor) in DEVICES {
        sys::mknod(&format!("/dev/{name}"), major, minor).why(format!("make /dev/{name}"))?;
    }
    sys::umask(0o022);
    for (link, to) in LINKS {
        symlink(to, link).why(format!("make {link}"))?;
    }
    if Path::new("/proc/kcore").exists() {
        symlink("/proc/kcore", "/dev/core").why("make /dev/core")?;
    }
    for (b, m) in &binds {
        let path = paths::clean(&b.target)?;
        let target = if b.is_dir { make_dirs(&path)? } else { make_file(&path)? };
        sys::attach_mount(m, &target).why(format!("mount over {}", b.target))?;
    }
    Ok(())
}

/// Hides what containerd hides and makes read-only what it makes read-only.
fn restrict() -> Res<()> {
    for p in MASKED {
        match fs::metadata(p) {
            Err(e) if e.kind() == ErrorKind::NotFound => {}
            Ok(m) if m.is_dir() => sys::mount("tmpfs", p, "tmpfs", RDONLY, "").why(format!("hide {p}"))?,
            _ => bind("/dev/null", p, 0)?,
        }
    }
    for p in READ_ONLY.iter().filter(|p| Path::new(p).exists()) {
        bind(p, p, RDONLY)?;
    }
    Ok(())
}

/// `path` with its links followed, also ones that lead to nothing yet.
fn follow(path: &str) -> Res<String> {
    paths::resolve(path, false, |p| {
        let m = fs::symlink_metadata(p)?;
        Ok(if m.is_symlink() { Some(fs::read_link(p)?.to_string_lossy().into_owned()) } else { None })
    })
}

fn make_dirs(path: &str) -> Res<String> {
    let p = follow(path)?;
    DirBuilder::new().recursive(true).mode(0o755).create(&p).why(format!("create the directory {path}"))?;
    Ok(p)
}

fn make_file(path: &str) -> Res<String> {
    let p = follow(path)?;
    if fs::symlink_metadata(&p).is_err() {
        make_dirs(paths::split(&p).0)?;
        File::create(&p).why(format!("create {path}"))?;
    }
    Ok(p)
}

/// The steps runc takes last, in its order, and the exec.
fn become_program(c: &Configure, plain: bool, tty: Option<&File>, channel: &mut UnixStream) -> Res<Never> {
    let user = users::unpack(&c.user).ok_or_else(|| Fail::internal("kild-init lost the user"))?;
    if let Some(tty) = tty {
        for fd in 0..3 {
            sys::duplicate_to(tty, fd).why("use the terminal")?;
        }
    }
    sys::new_session(tty.is_some()).why("start a session")?;
    if c.no_file > 0 {
        sys::set_no_file(c.no_file).why(format!("set the limit of open files to {}", c.no_file))?;
    }
    let passwd = || {
        let mut text = Vec::new();
        let _ = File::open("/etc/passwd").and_then(|f| f.take(MAX_PASSWD).read_to_end(&mut text));
        String::from_utf8_lossy(&text).into_owned()
    };
    let env = environment(&c.env, || users::home(user.uid, &passwd()))?;
    sys::umask(0o022);

    // As runc: once with root's rights, and again as the user when these do not reach the directory.
    let cwd = if c.cwd.is_empty() { "/" } else { c.cwd.as_str() };
    let moved = std::env::set_current_dir(cwd);
    let again = matches!(&moved, Err(e) if e.kind() == ErrorKind::PermissionDenied);
    if !again || plain {
        moved.why(format!("change to the working directory {cwd}"))?;
    }
    if !plain {
        own_stdio(user.uid);
        let caps = capability_mask(&c.capabilities)?;
        let retry = || if again { std::env::set_current_dir(cwd) } else { Ok(()) };
        sys::become_user(user.uid, user.gid, &user.groups, caps, retry)
            .why(format!("become the user {}:{} in {cwd}", user.uid, user.gid))?;
    }
    sys::no_new_privileges().why("set no_new_privs")?;

    let command = c.args.first().map_or("", String::as_str);
    let file = look_path(command, &env, sys::can_run).map_err(Fail::precondition)?;
    sys::default_signals();
    channel.write_all(&[TRYING]).why("answer kild-init")?;
    Err(sys::exec(&file, &c.args, &env)).why(format!("exec {file}"))
}

/// The most of an /etc/passwd that is read.
pub const MAX_PASSWD: u64 = 8 << 20;

/// The user can open its own /dev/stdout: the pipes and the terminal become its own, as in runc.
fn own_stdio(uid: u32) {
    for fd in 0..3 {
        // SAFETY: 0, 1 and 2 are open, and ManuallyDrop leaves them so.
        let f = std::mem::ManuallyDrop::new(unsafe { File::from_raw_fd(fd) });
        let null = libc::makedev(1, 3);
        if f.metadata().is_ok_and(|m| m.uid() != uid && !(m.file_type().is_char_device() && m.rdev() == null)) {
            let _ = sys::chown_fd(&f, uid, u32::MAX); // the highest number: the group stays
        }
    }
}
