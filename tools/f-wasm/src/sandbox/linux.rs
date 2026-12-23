//! Capabilities, Landlock and seccomp. Called on the only thread, so every
//! thread started later inherits all of it.

use crate::config::{Config, Sandbox};
use landlock::{
    ABI, Access, AccessFs, AccessNet, Ruleset, RulesetAttr, RulesetCreatedAttr, RulesetStatus, Scope,
    path_beneath_rules,
};
use libc::c_long;
use seccompiler::{
    SeccompAction, SeccompCmpArgLen as Len, SeccompCmpOp as Op, SeccompCondition as Cond, SeccompFilter, SeccompRule,
};
use std::collections::BTreeMap;
use std::io::Error;

/// What name resolution reads. Files, not /etc: the process may run as root,
/// and /etc holds secrets. The component restarts the runner when one of them
/// is replaced, because a rule holds for the file it named.
const DNS_FILES: [&str; 5] =
    ["/etc/resolv.conf", "/etc/hosts", "/etc/nsswitch.conf", "/etc/host.conf", "/etc/gai.conf"];

pub fn enter(cfg: &Config) -> Result<Vec<String>, String> {
    let mut warnings = Vec::new();
    let mut need = |what: &str, res: Result<(), String>| match (res, cfg.sandbox) {
        (Ok(()), _) => Ok(()),
        (Err(e), Sandbox::Strict) => Err(format!(
            "the sandbox did not start: {what}: {e}. The runner does not run functions without it. Use a kernel with it (Linux 5.13 or newer with landlock in /sys/kernel/security/lsm), or set sandbox to best-effort in the runner's settings if only you deploy functions here"
        )),
        (Err(e), Sandbox::BestEffort) => {
            warnings.push(format!(
                "The sandbox is incomplete: {what}: {e}. A hole in Wasmtime would reach further on this server."
            ));
            Ok(())
        }
    };
    need("dropping privileges", drop_privileges())?;
    need("Landlock", landlock(cfg))?;
    need("seccomp", seccomp())?;
    Ok(warnings)
}

/// No capabilities now or after an exec, no core dumps, no debugger from the
/// same user (the signing key and every function's variables are in memory).
fn drop_privileges() -> Result<(), String> {
    #[repr(C)]
    struct Header {
        version: u32,
        pid: i32,
    }
    let header = Header { version: 0x2008_0522, pid: 0 };
    let none = [0u32; 6];
    // SAFETY: plain system calls on this process; capset reads the two values
    // above, which have the layout of version 3 of its interface.
    unsafe {
        if libc::prctl(libc::PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) != 0 {
            return Err(Error::last_os_error().to_string());
        }
        for cap in 0..64 {
            // Fails without CAP_SETPCAP (nothing to drop) and past the last one.
            libc::prctl(libc::PR_CAPBSET_DROP, cap, 0, 0, 0);
        }
        if libc::syscall(libc::SYS_capset, &header, none.as_ptr()) != 0 {
            return Err(Error::last_os_error().to_string());
        }
        libc::prctl(libc::PR_SET_DUMPABLE, 0, 0, 0, 0);
        libc::setrlimit(libc::RLIMIT_CORE, &libc::rlimit { rlim_cur: 0, rlim_max: 0 });
    }
    Ok(())
}

/// The same walls for one component (component.rs): no files at all, the
/// network only with `internet`, and no more memory than `memory` bytes. `fix`
/// is how to do without them.
pub fn component(mode: Sandbox, internet: bool, memory: u64, fix: &str) -> Result<Vec<String>, String> {
    // What a process may write to: heap, stacks and mapped memory. Not
    // RLIMIT_AS, which would also count the address space Wasmtime reserves
    // around each memory and never uses.
    let most = libc::rlimit { rlim_cur: memory as libc::rlim_t, rlim_max: memory as libc::rlim_t };
    // SAFETY: sets this process's own limit through a valid struct.
    let limited = match unsafe { libc::setrlimit(libc::RLIMIT_DATA, &most) } {
        0 => Ok(()),
        _ => Err(Error::last_os_error().to_string()),
    };
    let mut warnings = Vec::new();
    for (what, res) in [
        ("the memory limit", limited),
        ("dropping privileges", drop_privileges()),
        ("Landlock", landlock_component(internet)),
        (
            "seccomp",
            filter(internet)
                .map_err(|e| e.to_string())
                .and_then(|f| seccompiler::apply_filter(&f).map_err(|e| e.to_string())),
        ),
    ] {
        match (res, mode) {
            (Ok(()), _) => {}
            (Err(e), Sandbox::Strict) => {
                return Err(format!(
                    "the sandbox did not start: {what}: {e}. Kild does not run this without it. Use a kernel with it (Linux 5.13 or newer with landlock in /sys/kernel/security/lsm), or {fix}"
                ));
            }
            (Err(e), Sandbox::BestEffort) => warnings.push(format!(
                "The sandbox is incomplete: {what}: {e}. A hole in Wasmtime would reach further on this server."
            )),
        }
    }
    Ok(warnings)
}

fn landlock_component(internet: bool) -> Result<(), String> {
    let abi = ABI::V6;
    let run = || -> Result<RulesetStatus, landlock::RulesetError> {
        let mut rules = Ruleset::default().handle_access(AccessFs::from_all(abi))?.handle_access(AccessNet::BindTcp)?;
        if !internet {
            rules = rules.handle_access(AccessNet::ConnectTcp)?;
        }
        let files: &[&str] = if internet { &DNS_FILES } else { &[] };
        let rules = rules.scope(Scope::from_all(abi))?.create()?;
        Ok(rules.add_rules(path_beneath_rules(files, AccessFs::from_read(abi)))?.restrict_self()?.ruleset)
    };
    match run().map_err(|e| e.to_string())? {
        RulesetStatus::NotEnforced => Err("this kernel does not have it switched on".into()),
        _ => Ok(()),
    }
}

fn landlock(cfg: &Config) -> Result<(), String> {
    let abi = ABI::V6;
    let run = || -> Result<RulesetStatus, landlock::RulesetError> {
        let status = Ruleset::default()
            .handle_access(AccessFs::from_all(abi))?
            // The socket is already bound: no port may be opened after it.
            .handle_access(AccessNet::BindTcp)?
            .scope(Scope::from_all(abi))?
            .create()?
            .add_rules(path_beneath_rules([&cfg.state_dir], AccessFs::from_all(abi)))?
            .add_rules(path_beneath_rules(DNS_FILES, AccessFs::from_read(abi)))?
            .restrict_self()?;
        Ok(status.ruleset)
    };
    match run().map_err(|e| e.to_string())? {
        RulesetStatus::NotEnforced => Err("this kernel does not have it switched on".into()),
        _ => Ok(()),
    }
}

/// The system calls Wasmtime, tokio and the C library use. Anything else is
/// answered "not implemented", which libraries handle by doing without.
#[rustfmt::skip]
const ALLOWED: &[c_long] = &[
    // Memory, including code the compiler wrote and copy-on-write heaps.
    libc::SYS_brk, libc::SYS_madvise, libc::SYS_memfd_create, libc::SYS_mmap, libc::SYS_mprotect, libc::SYS_mremap,
    libc::SYS_munmap, libc::SYS_membarrier,
    // Threads and signals (a guest's fault arrives as SIGSEGV).
    libc::SYS_exit, libc::SYS_exit_group, libc::SYS_futex, libc::SYS_get_robust_list, libc::SYS_getcpu, libc::SYS_getpid,
    libc::SYS_gettid, libc::SYS_restart_syscall, libc::SYS_rseq, libc::SYS_rt_sigaction, libc::SYS_rt_sigprocmask,
    libc::SYS_rt_sigreturn, libc::SYS_sched_getaffinity, libc::SYS_sched_yield, libc::SYS_set_robust_list,
    libc::SYS_set_tid_address, libc::SYS_sigaltstack, libc::SYS_getpriority,
    // Time and chance.
    libc::SYS_clock_getres, libc::SYS_clock_gettime, libc::SYS_clock_nanosleep, libc::SYS_getrandom, libc::SYS_gettimeofday,
    libc::SYS_nanosleep,
    // Files: Landlock decides which.
    libc::SYS_close, libc::SYS_dup, libc::SYS_dup3, libc::SYS_faccessat, libc::SYS_faccessat2, libc::SYS_fdatasync, libc::SYS_flock, libc::SYS_fstat, libc::SYS_fsync, libc::SYS_ftruncate,
    libc::SYS_getcwd, libc::SYS_getdents64, libc::SYS_lseek, libc::SYS_mkdirat, libc::SYS_newfstatat, libc::SYS_openat,
    libc::SYS_pipe2, libc::SYS_pread64, libc::SYS_pwrite64, libc::SYS_read, libc::SYS_readlinkat, libc::SYS_readv, libc::SYS_renameat,
    libc::SYS_renameat2, libc::SYS_statx, libc::SYS_unlinkat, libc::SYS_write, libc::SYS_writev,
    libc::SYS_geteuid, libc::SYS_getuid, libc::SYS_getegid, libc::SYS_getgid, libc::SYS_uname,
    // The network. No listen: the socket to listen on is already open.
    libc::SYS_accept, libc::SYS_accept4, libc::SYS_bind, libc::SYS_connect, libc::SYS_epoll_create1, libc::SYS_epoll_ctl,
    libc::SYS_epoll_pwait, libc::SYS_epoll_pwait2, libc::SYS_eventfd2, libc::SYS_getpeername, libc::SYS_getsockname, libc::SYS_getsockopt,
    libc::SYS_ppoll, libc::SYS_recvfrom, libc::SYS_recvmmsg, libc::SYS_recvmsg, libc::SYS_sendmmsg, libc::SYS_sendmsg,
    libc::SYS_sendto, libc::SYS_shutdown,
];

/// The older forms of the same calls that x86-64 still has.
#[cfg(target_arch = "x86_64")]
#[rustfmt::skip]
const ALLOWED_HERE: &[c_long] = &[
    libc::SYS_access, libc::SYS_dup2, libc::SYS_epoll_wait, libc::SYS_lstat, libc::SYS_mkdir, libc::SYS_open, libc::SYS_poll,
    libc::SYS_readlink, libc::SYS_rename, libc::SYS_rmdir, libc::SYS_stat, libc::SYS_unlink,
];
#[cfg(not(target_arch = "x86_64"))]
const ALLOWED_HERE: &[c_long] = &[];

fn seccomp() -> Result<(), String> {
    let filter = filter(true).map_err(|e| e.to_string())?;
    seccompiler::apply_filter(&filter).map_err(|e| e.to_string())
}

/// Without `network` there is no way to open a socket.
fn filter(network: bool) -> Result<seccompiler::BpfProgram, seccompiler::BackendError> {
    let mut rules: BTreeMap<i64, Vec<SeccompRule>> =
        ALLOWED.iter().chain(ALLOWED_HERE).map(|n| (*n, Vec::new())).collect();
    let when = |arg, op, value| Cond::new(arg, Len::Dword, op, value);
    // TCP and UDP over IP only: no unix sockets (Docker's, Kild's), no raw
    // ones, no ping, and no MPTCP or SCTP, which Landlock does not know.
    let mut sockets = Vec::new();
    for domain in [libc::AF_INET, libc::AF_INET6] {
        for (kind, own) in [(libc::SOCK_STREAM, libc::IPPROTO_TCP), (libc::SOCK_DGRAM, libc::IPPROTO_UDP)] {
            for protocol in [0, own] {
                sockets.push(SeccompRule::new(vec![
                    when(0, Op::Eq, domain as u64)?,
                    when(1, Op::MaskedEq(0xf), kind as u64)?,
                    when(2, Op::Eq, protocol as u64)?,
                ])?);
            }
        }
    }
    if network {
        rules.insert(libc::SYS_socket, sockets);
    }
    // Only the options in use: others lead to rarely tested kernel code (kTLS,
    // socket filters). The runner sets the first two, name resolution the rest.
    let mut options = Vec::new();
    for (level, name) in [
        (libc::SOL_SOCKET, libc::SO_BINDTODEVICE),
        (libc::IPPROTO_TCP, libc::TCP_NODELAY),
        (libc::IPPROTO_IPV6, libc::IPV6_V6ONLY),
        (libc::IPPROTO_IP, libc::IP_RECVERR),
        (libc::IPPROTO_IPV6, libc::IPV6_RECVERR),
    ] {
        options.push(SeccompRule::new(vec![when(1, Op::Eq, level as u64)?, when(2, Op::Eq, name as u64)?])?);
    }
    rules.insert(libc::SYS_setsockopt, options);
    // Signals to this process only (abort): the runner may have the same user
    // as Kild itself. Not tkill, which does not say whose thread it means, and
    // below not fcntl's F_SETOWN, which sends signals too.
    let own = u64::from(std::process::id());
    rules.insert(libc::SYS_tgkill, vec![SeccompRule::new(vec![when(0, Op::Eq, own)?])?]);
    // Wasmtime's cache lowers the priority of its own thread.
    rules.insert(
        libc::SYS_setpriority,
        vec![SeccompRule::new(vec![when(0, Op::Eq, libc::PRIO_PROCESS as u64)?, when(1, Op::Eq, 0)?])?],
    );
    // Threads, never processes.
    let thread = libc::CLONE_THREAD as u64;
    rules.insert(libc::SYS_clone, vec![SeccompRule::new(vec![when(0, Op::MaskedEq(thread), thread)?])?]);
    // Reading limits, not setting them.
    rules.insert(libc::SYS_prlimit64, vec![SeccompRule::new(vec![Cond::new(2, Len::Qword, Op::Eq, 0)?])?]);
    let one_of = |arg, values: &[u64]| -> Result<Vec<SeccompRule>, seccompiler::BackendError> {
        values.iter().map(|v| SeccompRule::new(vec![when(arg, Op::Eq, *v)?])).collect()
    };
    let fcntl = [
        libc::F_DUPFD,
        libc::F_DUPFD_CLOEXEC,
        libc::F_GETFD,
        libc::F_SETFD,
        libc::F_GETFL,
        libc::F_SETFL,
        libc::F_ADD_SEALS,
        libc::F_GET_SEALS,
    ];
    rules.insert(libc::SYS_fcntl, one_of(1, &fcntl.map(|c| c as u64))?);
    // Naming threads and mappings.
    rules.insert(libc::SYS_prctl, one_of(0, &[libc::PR_SET_NAME as u64, 0x5356_4d41])?);
    // Non-blocking sockets, and asking whether a file is a terminal.
    #[allow(clippy::unnecessary_cast)] // c_int with musl, c_ulong with glibc
    rules.insert(libc::SYS_ioctl, one_of(1, &[libc::FIONBIO as u64, libc::FIOCLEX as u64, libc::TCGETS as u64])?);
    let otherwise = SeccompAction::Errno(libc::ENOSYS as u32);
    SeccompFilter::new(rules, otherwise, SeccompAction::Allow, std::env::consts::ARCH.try_into()?)?.try_into()
}
