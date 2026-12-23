//! The system calls std has no name for, each behind a safe function.

use std::ffi::{CStr, CString, OsStr};
use std::fs::File;
use std::io;
use std::mem::{size_of, size_of_val, zeroed};
use std::os::fd::{AsFd, AsRawFd, BorrowedFd, FromRawFd, OwnedFd, RawFd};
use std::os::unix::ffi::OsStrExt;
use std::ptr::null;
use std::sync::{Mutex, MutexGuard, PoisonError};
use std::time::Duration;

use libc::{c_int, c_long, c_ulong};

/// Locks also after another thread panicked while it held the lock: PID 1 goes on.
pub fn lock<T>(m: &Mutex<T>) -> MutexGuard<'_, T> {
    m.lock().unwrap_or_else(PoisonError::into_inner)
}

fn cvt(r: c_int) -> io::Result<c_int> {
    if r < 0 { Err(io::Error::last_os_error()) } else { Ok(r) }
}

fn cvt_long(r: c_long) -> io::Result<c_int> {
    if r < 0 { Err(io::Error::last_os_error()) } else { Ok(c_int::try_from(r).unwrap_or(c_int::MAX)) }
}

/// Takes ownership of a descriptor a system call just made.
fn owned(fd: c_int) -> OwnedFd {
    // SAFETY: the callers pass a new descriptor nobody else has.
    unsafe { OwnedFd::from_raw_fd(fd) }
}

pub fn cstr(s: impl AsRef<OsStr>) -> io::Result<CString> {
    CString::new(s.as_ref().as_bytes()).map_err(|_| io::Error::other("a NUL byte in a name"))
}

pub fn mount(source: &str, target: &str, kind: &str, flags: u64, data: &str) -> io::Result<()> {
    let (s, t, k, d) = (cstr(source)?, cstr(target)?, cstr(kind)?, cstr(data)?);
    // SAFETY: four valid strings.
    cvt(unsafe { libc::mount(s.as_ptr(), t.as_ptr(), k.as_ptr(), flags as c_ulong, d.as_ptr().cast()) }).map(drop)
}

pub fn umount(target: &str, flags: c_int) -> io::Result<()> {
    let t = cstr(target)?;
    // SAFETY: a valid string.
    cvt(unsafe { libc::umount2(t.as_ptr(), flags) }).map(drop)
}

/// Puts the current directory in the root's place and lets the old root go.
pub fn pivot_root_here() -> io::Result<()> {
    // SAFETY: valid strings. pivot_root(2), NOTES: with "." twice the old root ends up over the new one.
    cvt_long(unsafe { libc::syscall(libc::SYS_pivot_root, c".".as_ptr(), c".".as_ptr()) })?;
    umount(".", libc::MNT_DETACH)?;
    std::env::set_current_dir("/")
}

#[repr(C)]
#[derive(Default)]
struct MountAttr {
    set: u64,
    clear: u64,
    propagation: u64,
    userns_fd: u64,
}

const EMPTY_PATH: c_int = libc::AT_EMPTY_PATH;

/// A detached copy of what is mounted at `source`, with more MOUNT_ATTR_* flags (the numbers of MS_RDONLY,
/// MS_NOSUID, MS_NODEV and MS_NOEXEC). It outlives a pivot_root, so nothing has to be reachable afterwards.
pub fn copy_mount(source: &str, attributes: u64) -> io::Result<OwnedFd> {
    const CLONE: c_int = 1;
    let s = cstr(source)?;
    let flags = CLONE | libc::O_CLOEXEC | libc::AT_RECURSIVE;
    // SAFETY: a valid string.
    let fd = owned(cvt_long(unsafe { libc::syscall(libc::SYS_open_tree, libc::AT_FDCWD, s.as_ptr(), flags) })?);
    let attr = MountAttr { set: attributes, ..Default::default() };
    // SAFETY: attr lives through the call and its size is passed.
    cvt_long(unsafe {
        libc::syscall(
            libc::SYS_mount_setattr,
            fd.as_raw_fd(),
            c"".as_ptr(),
            EMPTY_PATH | libc::AT_RECURSIVE,
            &raw const attr,
            size_of::<MountAttr>(),
        )
    })?;
    Ok(fd)
}

pub fn attach_mount(fd: &OwnedFd, target: &str) -> io::Result<()> {
    const F_EMPTY_PATH: c_int = 4;
    const T_SYMLINKS: c_int = 0x10;
    let t = cstr(target)?;
    // SAFETY: valid strings and a descriptor that is open.
    cvt_long(unsafe {
        libc::syscall(
            libc::SYS_move_mount,
            fd.as_raw_fd(),
            c"".as_ptr(),
            libc::AT_FDCWD,
            t.as_ptr(),
            F_EMPTY_PATH | T_SYMLINKS,
        )
    })
    .map(drop)
}

pub fn unshare(flags: c_int) -> io::Result<()> {
    // SAFETY: no pointers.
    cvt(unsafe { libc::unshare(flags) }).map(drop)
}

pub fn setns(fd: BorrowedFd, flags: c_int) -> io::Result<()> {
    // SAFETY: no pointers.
    cvt(unsafe { libc::setns(fd.as_raw_fd(), flags) }).map(drop)
}

pub fn set_hostname(name: &str) -> io::Result<()> {
    // SAFETY: the kernel reads len bytes.
    cvt_long(unsafe { libc::syscall(libc::SYS_sethostname, name.as_ptr(), name.len()) }).map(drop)
}

pub fn mknod(path: &str, major: u32, minor: u32) -> io::Result<()> {
    let p = cstr(path)?;
    // SAFETY: a valid string.
    cvt(unsafe { libc::mknod(p.as_ptr(), libc::S_IFCHR | 0o666, libc::makedev(major, minor)) }).map(drop)
}

pub fn umask(mask: u32) {
    // SAFETY: cannot fail.
    unsafe { libc::umask(mask) };
}

/// openat2(2) under `dir`, which stands for "/": nothing outside it can be reached.
pub fn open_in(dir: &impl AsFd, path: &str, flags: c_int, mode: u32) -> io::Result<File> {
    let rel = match path.trim_start_matches('/') {
        "" => ".",
        p => p,
    };
    let p = cstr(rel)?;
    // struct open_how: flags, mode, resolve. The callers resolved links themselves; one that appears now is a race.
    let resolve = libc::RESOLVE_IN_ROOT | libc::RESOLVE_NO_SYMLINKS;
    let how: [u64; 3] = [(flags | libc::O_CLOEXEC) as u64, mode.into(), resolve];
    let dir = dir.as_fd().as_raw_fd();
    let mut tries = 0;
    loop {
        // SAFETY: a valid string, and how is as large as is said.
        let r = cvt_long(unsafe { libc::syscall(libc::SYS_openat2, dir, p.as_ptr(), how.as_ptr(), size_of_val(&how)) });
        match r {
            Ok(fd) => return Ok(owned(fd).into()),
            // EAGAIN: something was renamed meanwhile, and the kernel cannot be sure of "..".
            Err(e) if tries < 100 && matches!(e.raw_os_error(), Some(libc::EAGAIN | libc::EINTR)) => tries += 1,
            Err(e) => return Err(e),
        }
    }
}

/// The target of a symbolic link opened with O_PATH | O_NOFOLLOW.
pub fn read_link(link: &File) -> io::Result<String> {
    let mut buf = vec![0u8; libc::PATH_MAX as usize];
    // SAFETY: the kernel writes at most buf.len() bytes.
    let n = unsafe { libc::readlinkat(link.as_raw_fd(), c"".as_ptr(), buf.as_mut_ptr().cast(), buf.len()) };
    let n = usize::try_from(n).map_err(|_| io::Error::last_os_error())?;
    Ok(String::from_utf8_lossy(&buf[..n]).into_owned())
}

/// Gives what a descriptor (also an O_PATH one) stands for a new owner.
pub fn chown_fd(f: &File, uid: u32, gid: u32) -> io::Result<()> {
    // SAFETY: a valid, empty string.
    cvt(unsafe { libc::fchownat(f.as_raw_fd(), c"".as_ptr(), uid, gid, EMPTY_PATH) }).map(drop)
}

pub fn mkdir_at(dir: &File, name: &str, mode: u32) -> io::Result<()> {
    let n = cstr(name)?;
    // SAFETY: a valid string.
    cvt(unsafe { libc::mkdirat(dir.as_raw_fd(), n.as_ptr(), mode) }).map(drop)
}

pub fn unlink_at(dir: &File, name: &str, is_dir: bool) -> io::Result<()> {
    let n = cstr(name)?;
    // SAFETY: a valid string.
    cvt(unsafe { libc::unlinkat(dir.as_raw_fd(), n.as_ptr(), if is_dir { libc::AT_REMOVEDIR } else { 0 }) }).map(drop)
}

pub fn rename_at(from: (&File, &str), to: (&File, &str), overwrite: bool) -> io::Result<()> {
    let (a, b) = (cstr(from.1)?, cstr(to.1)?);
    let flags = if overwrite { 0 } else { libc::RENAME_NOREPLACE };
    // SAFETY: valid strings.
    cvt_long(unsafe {
        libc::syscall(libc::SYS_renameat2, from.0.as_raw_fd(), a.as_ptr(), to.0.as_raw_fd(), b.as_ptr(), flags)
    })
    .map(drop)
}

/// An extended attribute's names and values, of a link itself and not of what it leads to.
pub fn xattrs(path: &CStr) -> io::Result<Vec<(CString, Vec<u8>)>> {
    // The kernel's own bounds: XATTR_LIST_MAX and XATTR_SIZE_MAX.
    let mut names = vec![0u8; 65536];
    // SAFETY: the kernel writes at most names.len() bytes.
    let n = unsafe { libc::llistxattr(path.as_ptr(), names.as_mut_ptr().cast(), names.len()) };
    let n = usize::try_from(n).map_err(|_| io::Error::last_os_error())?;
    let mut out = Vec::new();
    for name in names[..n].split(|b| *b == 0).filter(|n| !n.is_empty()) {
        let name = CString::new(name)?;
        let mut value = vec![0u8; 65536];
        // SAFETY: as above.
        let n = unsafe { libc::lgetxattr(path.as_ptr(), name.as_ptr(), value.as_mut_ptr().cast(), value.len()) };
        value.truncate(usize::try_from(n).map_err(|_| io::Error::last_os_error())?);
        out.push((name, value));
    }
    Ok(out)
}

pub fn set_xattr(path: &CStr, name: &CStr, value: &[u8]) -> io::Result<()> {
    // SAFETY: valid strings, and the value's length is its own.
    cvt(unsafe { libc::lsetxattr(path.as_ptr(), name.as_ptr(), value.as_ptr().cast(), value.len(), 0) }).map(drop)
}

/// Size in bytes and bytes in use of the filesystem at `path`.
pub fn disk_usage(path: &CStr) -> io::Result<(u64, u64)> {
    // SAFETY: statfs is plain data the kernel fills.
    let s = unsafe {
        let mut s: libc::statfs = zeroed();
        cvt(libc::statfs(path.as_ptr(), &raw mut s))?;
        s
    };
    #[allow(clippy::unnecessary_cast)] // the fields' types differ between architectures
    let (total, free, block) = (s.f_blocks as u64, s.f_bfree as u64, s.f_bsize as u64);
    Ok((total * block, total.saturating_sub(free) * block))
}

pub fn sync_filesystem(f: &File) -> io::Result<()> {
    // SAFETY: no pointers.
    cvt(unsafe { libc::syncfs(f.as_raw_fd()) }).map(drop)
}

/// The size of a block device, in bytes.
pub fn device_size(f: &File) -> io::Result<u64> {
    const BLKGETSIZE64: u32 = 0x8008_1272;
    let mut n = 0u64;
    // SAFETY: the ioctl writes one u64.
    cvt(unsafe { libc::ioctl(f.as_raw_fd(), BLKGETSIZE64 as _, &raw mut n) })?;
    Ok(n)
}

/// Grows the mounted ext4 that `f` is on to `blocks` blocks. The size it has already is fine.
pub fn resize_ext4(f: &File, blocks: u64) -> io::Result<()> {
    const EXT4_IOC_RESIZE_FS: u32 = 0x4008_6610;
    // SAFETY: the ioctl reads one u64.
    cvt(unsafe { libc::ioctl(f.as_raw_fd(), EXT4_IOC_RESIZE_FS as _, &raw const blocks) }).map(drop)
}

pub fn pipe() -> io::Result<(File, File)> {
    let mut fds = [0; 2];
    // SAFETY: the kernel writes two descriptors.
    cvt(unsafe { libc::pipe2(fds.as_mut_ptr(), libc::O_CLOEXEC) })?;
    Ok((owned(fds[0]).into(), owned(fds[1]).into()))
}

/// How many bytes can be read right now.
pub fn readable(f: &File) -> usize {
    let mut n: c_int = 0;
    // SAFETY: the ioctl writes one int.
    unsafe { libc::ioctl(f.as_raw_fd(), libc::FIONREAD as _, &raw mut n) };
    usize::try_from(n).unwrap_or(0)
}

pub fn set_nonblocking(f: &File) -> io::Result<()> {
    // SAFETY: no pointers.
    unsafe {
        let flags = cvt(libc::fcntl(f.as_raw_fd(), libc::F_GETFL))?;
        cvt(libc::fcntl(f.as_raw_fd(), libc::F_SETFL, flags | libc::O_NONBLOCK)).map(drop)
    }
}

/// Marks a descriptor so that a successful exec closes it.
pub fn close_on_exec(f: &impl AsFd) {
    // SAFETY: no pointers.
    unsafe { libc::fcntl(f.as_fd().as_raw_fd(), libc::F_SETFD, libc::FD_CLOEXEC) };
}

/// Waits for events; `timeout` in milliseconds, -1 for ever. A None is skipped. Returns what happened to each.
pub fn poll<const N: usize>(fds: [(Option<BorrowedFd>, i16); N], timeout: c_int) -> io::Result<[i16; N]> {
    let mut p = fds.map(|(fd, events)| libc::pollfd { fd: fd.map_or(-1, |f| f.as_raw_fd()), events, revents: 0 });
    loop {
        // SAFETY: N entries.
        match cvt(unsafe { libc::poll(p.as_mut_ptr(), N as libc::nfds_t, timeout) }) {
            Ok(_) => return Ok(p.map(|p| p.revents)),
            Err(e) if e.kind() == io::ErrorKind::Interrupted => {}
            Err(e) => return Err(e),
        }
    }
}

/// The other side of a connection hung up.
pub const GONE: i16 = libc::POLLRDHUP | libc::POLLHUP | libc::POLLERR;

pub fn shutdown(f: &File, how: c_int) {
    // SAFETY: no pointers.
    unsafe { libc::shutdown(f.as_raw_fd(), how) };
}

/// SO_RCVTIMEO or SO_SNDTIMEO; zero is no limit.
pub fn socket_timeout(f: &File, which: c_int, t: Duration) {
    // SAFETY: the option is read with its own size.
    unsafe {
        let mut tv: libc::timeval = zeroed();
        tv.tv_sec = t.as_secs() as _;
        tv.tv_usec = t.subsec_micros() as _;
        let len = size_of::<libc::timeval>() as libc::socklen_t;
        libc::setsockopt(f.as_raw_fd(), libc::SOL_SOCKET, which, (&raw const tv).cast(), len);
    }
}

pub fn netlink(protocol: c_int) -> io::Result<File> {
    // SAFETY: no pointers.
    let fd = cvt(unsafe { libc::socket(libc::AF_NETLINK, libc::SOCK_RAW | libc::SOCK_CLOEXEC, protocol) })?;
    Ok(owned(fd).into())
}

pub fn vsock_listen(port: u32) -> io::Result<OwnedFd> {
    // SAFETY: the address is a sockaddr_vm and is passed with its size.
    unsafe {
        let fd = owned(cvt(libc::socket(libc::AF_VSOCK, libc::SOCK_STREAM | libc::SOCK_CLOEXEC, 0))?);
        let mut a: libc::sockaddr_vm = zeroed();
        a.svm_family = libc::AF_VSOCK as libc::sa_family_t;
        a.svm_port = port;
        a.svm_cid = libc::VMADDR_CID_ANY;
        cvt(libc::bind(fd.as_raw_fd(), (&raw const a).cast(), size_of::<libc::sockaddr_vm>() as libc::socklen_t))?;
        cvt(libc::listen(fd.as_raw_fd(), 128))?;
        Ok(fd)
    }
}

/// The next connection and the CID it comes from.
pub fn vsock_accept(listener: &OwnedFd) -> io::Result<(File, u32)> {
    // SAFETY: as in vsock_listen.
    unsafe {
        let mut a: libc::sockaddr_vm = zeroed();
        let mut len = size_of::<libc::sockaddr_vm>() as libc::socklen_t;
        let fd = cvt(libc::accept4(listener.as_raw_fd(), (&raw mut a).cast(), &raw mut len, libc::SOCK_CLOEXEC))?;
        Ok((owned(fd).into(), a.svm_cid))
    }
}

pub fn set_window(tty: &File, cols: u32, rows: u32) {
    let size = |n: u32| u16::try_from(n).unwrap_or(u16::MAX);
    let w = libc::winsize { ws_row: size(rows), ws_col: size(cols), ws_xpixel: 0, ws_ypixel: 0 };
    // SAFETY: the ioctl reads one winsize.
    unsafe { libc::ioctl(tty.as_raw_fd(), libc::TIOCSWINSZ as _, &raw const w) };
}

/// Unlocks a new terminal and gives its number and its program's side.
pub fn terminal(master: &File) -> io::Result<(u32, File)> {
    let (mut n, unlock): (libc::c_uint, c_int) = (0, 0);
    let fd = master.as_raw_fd();
    // SAFETY: the ioctls read and write one int each.
    unsafe {
        cvt(libc::ioctl(fd, libc::TIOCSPTLCK as _, &raw const unlock))?;
        cvt(libc::ioctl(fd, libc::TIOCGPTN as _, &raw mut n))?;
        let flags = libc::O_RDWR | libc::O_NOCTTY | libc::O_CLOEXEC;
        Ok((n, owned(cvt(libc::ioctl(fd, libc::TIOCGPTPEER as _, flags))?).into()))
    }
}

/// A new session, with standard input as its terminal when it is one.
pub fn new_session(tty: bool) -> io::Result<()> {
    // SAFETY: no pointers.
    unsafe {
        cvt(libc::setsid())?;
        if tty {
            cvt(libc::ioctl(0, libc::TIOCSCTTY as _, 0))?;
        }
    }
    Ok(())
}

pub fn duplicate_to(fd: &impl AsFd, to: RawFd) -> io::Result<()> {
    // SAFETY: no pointers.
    cvt(unsafe { libc::dup2(fd.as_fd().as_raw_fd(), to) }).map(drop)
}

/// A copy of a descriptor, close-on-exec, with a number above the ones a child gets.
pub fn duplicate_high(fd: &impl AsFd) -> io::Result<OwnedFd> {
    // SAFETY: no pointers.
    cvt(unsafe { libc::fcntl(fd.as_fd().as_raw_fd(), libc::F_DUPFD_CLOEXEC, 10) }).map(owned)
}

pub fn set_no_file(n: u64) -> io::Result<()> {
    let l = libc::rlimit { rlim_cur: n, rlim_max: n };
    // SAFETY: one rlimit is read.
    cvt(unsafe { libc::setrlimit(libc::RLIMIT_NOFILE, &raw const l) }).map(drop)
}

fn prctl(option: c_int, arg: c_ulong) -> io::Result<()> {
    let zero: c_ulong = 0;
    // SAFETY: the options used here take numbers only.
    cvt(unsafe { libc::prctl(option, arg, zero, zero, zero) }).map(drop)
}

pub fn no_new_privileges() -> io::Result<()> {
    prctl(38, 1)
}

/// Becomes a user with `caps` and nothing else, in runc's order. `retry` runs as the user, before the
/// capabilities are cut down.
pub fn become_user(
    uid: u32,
    gid: u32,
    groups: &[u32],
    caps: u64,
    retry: impl FnOnce() -> io::Result<()>,
) -> io::Result<()> {
    const PR_CAPBSET_DROP: c_int = 24;
    const PR_SET_KEEPCAPS: c_int = 8;
    const PR_CAP_AMBIENT: c_int = 47;
    const CLEAR_ALL: c_ulong = 4;
    for cap in (0..64).filter(|c| caps & (1 << c) == 0) {
        match prctl(PR_CAPBSET_DROP, cap) {
            Err(e) if e.raw_os_error() == Some(libc::EINVAL) => break, // past the kernel's last one
            r => r?,
        }
    }
    prctl(PR_SET_KEEPCAPS, 1)?;
    // SAFETY: groups is passed with its length; the process has one thread.
    unsafe {
        cvt(libc::setgroups(groups.len() as _, groups.as_ptr()))?;
        cvt(libc::setresgid(gid, gid, gid))?;
        cvt(libc::setresuid(uid, uid, uid))?;
    }
    // setresuid emptied the effective set: the permitted one is still whole.
    set_capabilities(u64::MAX >> 23)?;
    retry()?;
    prctl(PR_SET_KEEPCAPS, 0)?;
    prctl(PR_CAP_AMBIENT, CLEAR_ALL)?;
    set_capabilities(caps)
}

/// The permitted and effective sets, cut to what the process may have; the inheritable one is emptied.
fn set_capabilities(caps: u64) -> io::Result<()> {
    let head: [u32; 2] = [0x2008_0522, 0]; // version 3, this process
    let mut now = [0u32; 6]; // effective, permitted, inheritable: the low halves, then the high ones
    // SAFETY: the structures of capget(2) and capset(2), version 3.
    unsafe {
        cvt_long(libc::syscall(libc::SYS_capget, head.as_ptr(), now.as_mut_ptr()))?;
        let (low, high) = (caps as u32 & now[1], (caps >> 32) as u32 & now[4]);
        let new = [low, low, 0, high, high, 0];
        cvt_long(libc::syscall(libc::SYS_capset, head.as_ptr(), new.as_ptr())).map(drop)
    }
}

/// Every signal as a new process has it.
pub fn default_signals() {
    // SAFETY: plain signal calls; SIGKILL, SIGSTOP and the C library's own refuse, which is fine.
    unsafe {
        for n in 1..65 {
            libc::signal(n, libc::SIG_DFL);
        }
        let mut none: libc::sigset_t = zeroed();
        libc::sigemptyset(&raw mut none);
        libc::sigprocmask(libc::SIG_SETMASK, &raw const none, std::ptr::null_mut());
    }
}

pub fn ignore_sigpipe() {
    // SAFETY: a plain signal call.
    unsafe { libc::signal(libc::SIGPIPE, libc::SIG_IGN) };
}

/// Whether this process may run a file: a regular one, with an x bit for it.
pub fn can_run(path: &str) -> io::Result<()> {
    let m = std::fs::metadata(path)?;
    if !m.is_file() {
        return Err(io::ErrorKind::PermissionDenied.into());
    }
    let p = cstr(path)?;
    // SAFETY: a valid string.
    cvt(unsafe { libc::access(p.as_ptr(), libc::X_OK) }).map(drop)
}

/// Replaces this process; returns only when it could not.
pub fn exec(file: &str, args: &[String], env: &[String]) -> io::Error {
    let list = |v: &[String]| v.iter().map(cstr).collect::<io::Result<Vec<_>>>();
    let (file, args, env) = match (cstr(file), list(args), list(env)) {
        (Ok(f), Ok(a), Ok(e)) => (f, a, e),
        (Err(e), ..) | (_, Err(e), _) | (.., Err(e)) => return e,
    };
    let pointers = |v: &[CString]| v.iter().map(|s| s.as_ptr()).chain([null()]).collect::<Vec<_>>();
    // SAFETY: arrays of valid strings, each with a null at its end.
    unsafe { libc::execve(file.as_ptr(), pointers(&args).as_ptr(), pointers(&env).as_ptr()) };
    io::Error::last_os_error()
}

/// struct clone_args of clone3(2).
#[repr(C)]
#[derive(Default)]
struct CloneArgs {
    flags: u64,
    pidfd: u64,
    child_tid: u64,
    parent_tid: u64,
    exit_signal: u64,
    stack: u64,
    stack_size: u64,
    tls: u64,
    set_tid: u64,
    set_tid_size: u64,
    cgroup: u64,
}

/// Starts `exe` in a new process, with `flags`, in `cgroup`, with three standard descriptors and `channel` as
/// number 3. Between the clone and the exec the child only makes system calls: another thread may hold the
/// allocator's lock, and in the child nobody would give it back. `exe` and `channel` come from duplicate_high.
pub fn start(
    flags: u64,
    cgroup: Option<&File>,
    exe: &OwnedFd,
    name: &CStr,
    arg: &CStr,
    stdio: &[File; 3],
    channel: &OwnedFd,
) -> io::Result<(i32, OwnedFd)> {
    const CLONE_INTO_CGROUP: u64 = 0x2_0000_0000;
    let argv = [name.as_ptr(), arg.as_ptr(), null()];
    let env: [*const libc::c_char; 1] = [null()];
    let from = [stdio[0].as_raw_fd(), stdio[1].as_raw_fd(), stdio[2].as_raw_fd(), channel.as_raw_fd()];
    let exe = exe.as_raw_fd();
    let mut pidfd: c_int = -1;
    let args = CloneArgs {
        flags: flags | libc::CLONE_PIDFD as u64 | if cgroup.is_some() { CLONE_INTO_CGROUP } else { 0 },
        pidfd: &raw mut pidfd as u64,
        exit_signal: libc::SIGCHLD as u64,
        cgroup: cgroup.map_or(0, |c| c.as_raw_fd() as u64),
        ..Default::default()
    };
    // SAFETY: without CLONE_VM the child has its own copy of the memory, like after fork(2), and it makes only
    // system calls with pointers made above.
    let pid = unsafe {
        let pid = libc::syscall(libc::SYS_clone3, &raw const args, size_of::<CloneArgs>());
        if pid == 0 {
            for (to, from) in (0..).zip(from) {
                if libc::dup2(from, to) < 0 {
                    libc::_exit(126);
                }
            }
            libc::syscall(libc::SYS_execveat, exe, c"".as_ptr(), argv.as_ptr(), env.as_ptr(), EMPTY_PATH);
            libc::_exit(127);
        }
        cvt_long(pid)?
    };
    Ok((pid, owned(pidfd)))
}

pub fn pidfd_open(pid: i32) -> io::Result<OwnedFd> {
    // SAFETY: no pointers.
    cvt_long(unsafe { libc::syscall(libc::SYS_pidfd_open, pid, 0) }).map(owned)
}

/// A copy of descriptor `fd` of another process.
pub fn pidfd_getfd(pidfd: &OwnedFd, fd: u32) -> io::Result<File> {
    // SAFETY: no pointers.
    cvt_long(unsafe { libc::syscall(libc::SYS_pidfd_getfd, pidfd.as_raw_fd(), fd, 0) }).map(|fd| owned(fd).into())
}

pub fn pidfd_signal(pidfd: &OwnedFd, signal: i32) -> io::Result<()> {
    // SAFETY: a null siginfo is allowed.
    cvt_long(unsafe {
        libc::syscall(libc::SYS_pidfd_send_signal, pidfd.as_raw_fd(), signal, null::<libc::siginfo_t>(), 0)
    })
    .map(drop)
}

/// A signal to a process group.
pub fn kill_group(group: i32, signal: i32) {
    // SAFETY: no pointers.
    unsafe { libc::kill(-group, signal) };
}

/// Waits until some child has ended, without taking its status.
pub fn next_ended() -> io::Result<i32> {
    // SAFETY: the kernel fills the siginfo.
    unsafe {
        let mut info: libc::siginfo_t = zeroed();
        cvt(libc::waitid(libc::P_ALL, 0, &raw mut info, libc::WEXITED | libc::WNOWAIT))?;
        Ok(info.si_pid())
    }
}

/// Takes the status of a child that has ended.
pub fn reap(pid: i32) -> i32 {
    let mut status = 0;
    // SAFETY: one int is written.
    unsafe { libc::waitpid(pid, &raw mut status, libc::WNOHANG) };
    status
}

/// Sets the clock to `unix_ns`: at once when it is far off, slowly when it is near, so that time does not jump.
pub fn set_clock(unix_ns: i64) -> io::Result<()> {
    const STEP_NS: i64 = 500_000_000;
    // SAFETY: plain structures the kernel reads or fills.
    unsafe {
        let mut now: libc::timespec = zeroed();
        cvt(libc::clock_gettime(libc::CLOCK_REALTIME, &raw mut now))?;
        #[allow(clippy::unnecessary_cast)]
        let off = unix_ns
            .saturating_sub((now.tv_sec as i64).saturating_mul(1_000_000_000).saturating_add(now.tv_nsec as i64));
        if off.unsigned_abs() > STEP_NS as u64 {
            let mut t: libc::timespec = zeroed();
            t.tv_sec = unix_ns.div_euclid(1_000_000_000) as _;
            t.tv_nsec = unix_ns.rem_euclid(1_000_000_000) as _;
            cvt(libc::clock_settime(libc::CLOCK_REALTIME, &raw const t)).map(drop)
        } else {
            let mut t: libc::timex = zeroed();
            t.modes = libc::ADJ_OFFSET_SINGLESHOT; // what adjtime(3) does
            t.offset = (off / 1000) as _;
            cvt(libc::adjtimex(&raw mut t)).map(drop)
        }
    }
}

/// Mixes `bytes` into the kernel's random numbers and makes every generator take a new key from them: the one of
/// each processor, and with it getrandom(2) in every process, also where that is answered without a system call.
pub fn reseed(bytes: &[u8]) -> io::Result<()> {
    const RNDADDENTROPY: u32 = 0x4008_5203;
    const RNDRESEEDCRNG: u32 = 0x5207;
    let f = File::options().read(true).write(true).open("/dev/urandom")?;
    // struct rand_pool_info: what they are worth in bits, their number, the bytes.
    let (words, _) = bytes.as_chunks::<4>();
    let len = u32::try_from(words.len() * 4).map_err(|_| io::Error::from_raw_os_error(libc::EINVAL))?;
    let info: Vec<u32> = [len * 8, len].into_iter().chain(words.iter().map(|w| u32::from_ne_bytes(*w))).collect();
    // SAFETY: the kernel reads the two numbers and as many bytes as the second one says; the other call has no argument.
    unsafe {
        cvt(libc::ioctl(f.as_raw_fd(), RNDADDENTROPY as _, info.as_ptr()))?;
        cvt(libc::ioctl(f.as_raw_fd(), RNDRESEEDCRNG as _)).map(drop)
    }
}

/// Writes everything that waits in memory to the disks.
pub fn sync() {
    // SAFETY: no pointers.
    unsafe { libc::sync() };
}

pub fn kernel_release() -> String {
    // SAFETY: uname fills the structure with strings that end.
    unsafe {
        let mut u: libc::utsname = zeroed();
        libc::uname(&raw mut u);
        CStr::from_ptr(u.release.as_ptr()).to_string_lossy().into_owned()
    }
}

pub fn ids() -> (u32, u32) {
    // SAFETY: cannot fail.
    unsafe { (libc::geteuid(), libc::getegid()) }
}

/// Ends the VM. RB_AUTOBOOT with reboot=k on the command line ends Firecracker on x86_64 (the i8042 reset), and
/// PSCI's SYSTEM_RESET does on aarch64 (Firecracker's FAQ, "How can I gracefully reboot the guest?").
pub fn power_off() -> ! {
    // SAFETY: no pointers.
    unsafe { libc::reboot(libc::RB_AUTOBOOT) };
    loop {
        std::thread::sleep(Duration::from_secs(60));
    }
}
