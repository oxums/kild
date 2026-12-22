//! The walls around the process, tried from inside. A sandbox cannot be left
//! again, so every case runs in a process of its own: this test binary once
//! more, told by a variable which case it is.
#![cfg(target_os = "linux")]

mod common;

use common::*;
use f_wasm::config::Config;
use f_wasm::sandbox;
use serde_json::{Value, json};
use std::ffi::CString;
use std::io::{Error, ErrorKind, Read, Write};
use std::net::{TcpListener, TcpStream, ToSocketAddrs, UdpSocket};
use std::os::unix::net::UnixStream;
use std::path::Path;
use std::process::Command;

const CASE: &str = "F_WASM_SANDBOX_CASE";

/// Runs `inside` in a new process, after `sandbox::enter` with strict settings.
fn sandboxed(case: &str, inside: impl FnOnce()) {
    if std::env::var(CASE).as_deref() == Ok(case) {
        enter(&config());
        inside();
        // Not back into the test harness, which is not made for a sandbox.
        // SAFETY: ends the process.
        unsafe { libc::_exit(0) }
    }
    let out = Command::new(std::env::current_exe().unwrap())
        .args([case, "--exact", "--nocapture", "--test-threads=1"])
        .env(CASE, case)
        .output()
        .unwrap();
    let text = String::from_utf8_lossy(&out.stdout) + String::from_utf8_lossy(&out.stderr);
    assert!(out.status.success(), "{case} inside the sandbox: {}\n{text}", out.status);
}

fn config() -> Config {
    let state = dir().join("sandbox");
    std::fs::create_dir_all(state.join("cache")).unwrap();
    serde_json::from_value(with(settings(), json!({"stateDir": state, "sandbox": "strict", "wasi03": true}))).unwrap()
}

fn enter(cfg: &Config) {
    let warnings = sandbox::enter(cfg).expect("this machine has the whole sandbox");
    assert!(warnings.is_empty(), "{warnings:?}");
}

/// The error a raw system call gave.
fn errno(result: i64) -> i32 {
    assert_eq!(result, -1, "it worked");
    Error::last_os_error().raw_os_error().unwrap()
}

#[test]
fn files_are_closed_except_its_own() {
    std::fs::write(dir().join("outside"), "x").unwrap();
    sandboxed("files_are_closed_except_its_own", || {
        for path in ["/etc/passwd", "/etc/shadow", "/proc/self/environ", "/proc/1/cmdline", "/root", "/"] {
            let e = match Path::new(path).is_dir() {
                true => std::fs::read_dir(path).map(|_| ()).unwrap_err(),
                false => std::fs::File::open(path).map(|_| ()).unwrap_err(),
            };
            assert_eq!(e.kind(), ErrorKind::PermissionDenied, "{path}: {e}");
        }
        let outside = dir().join("outside");
        for e in [
            std::fs::read(&outside).unwrap_err(),
            std::fs::write(&outside, "y").unwrap_err(),
            std::fs::write(dir().join("new"), "y").unwrap_err(),
            std::fs::remove_file(&outside).unwrap_err(),
            std::fs::create_dir(dir().join("new-dir")).unwrap_err(),
            std::fs::rename(&outside, dir().join("sandbox/taken")).unwrap_err(),
        ] {
            assert!([ErrorKind::PermissionDenied, ErrorKind::CrossesDevices].contains(&e.kind()), "{e}");
        }
        // Links would move a door to the outside in: not a call it has.
        assert!(std::os::unix::fs::symlink("/etc/passwd", dir().join("sandbox/link")).is_err());

        let state = dir().join("sandbox");
        std::fs::write(state.join("mine"), "mine").unwrap();
        assert_eq!(std::fs::read(state.join("mine")).unwrap(), b"mine");
        std::fs::rename(state.join("mine"), state.join("moved")).unwrap();
        assert!(std::fs::read_dir(&state).unwrap().count() >= 2);
        std::fs::remove_file(state.join("moved")).unwrap();
    });
}

#[test]
fn only_tcp_and_udp_and_no_new_port() {
    let socket = dir().join("test.sock");
    let _ = std::fs::remove_file(&socket);
    let _unix = std::os::unix::net::UnixListener::bind(&socket).unwrap();
    let inside = socket.clone();
    sandboxed("only_tcp_and_udp_and_no_new_port", move || {
        assert!(UnixStream::connect(&inside).is_err());
        assert!(UnixStream::pair().is_err());
        for (what, domain, kind, protocol) in [
            ("raw", libc::AF_INET, libc::SOCK_RAW, libc::IPPROTO_ICMP),
            ("raw v6", libc::AF_INET6, libc::SOCK_RAW, libc::IPPROTO_ICMPV6),
            ("ping", libc::AF_INET, libc::SOCK_DGRAM, libc::IPPROTO_ICMP),
            ("mptcp", libc::AF_INET, libc::SOCK_STREAM, libc::IPPROTO_MPTCP),
            ("unix", libc::AF_UNIX, libc::SOCK_STREAM, 0),
            ("netlink", libc::AF_NETLINK, libc::SOCK_RAW, 0),
            ("packet", libc::AF_PACKET, libc::SOCK_RAW, 0),
            ("vsock", libc::AF_VSOCK, libc::SOCK_STREAM, 0),
            ("crypto", libc::AF_ALG, libc::SOCK_SEQPACKET, 0),
        ] {
            // SAFETY: plain numbers.
            let got = unsafe { libc::socket(domain, kind | libc::SOCK_CLOEXEC, protocol) };
            assert_eq!(errno(got.into()), libc::ENOSYS, "{what}");
        }
        assert!(TcpListener::bind("127.0.0.1:0").is_err(), "a new port");
        // Kernel TLS and socket filters.
        // SAFETY: the pointers are to values that outlive the calls.
        unsafe {
            let s = libc::socket(libc::AF_INET, libc::SOCK_STREAM, 0);
            assert!(s >= 0);
            let ulp = b"tls\0";
            let set = |level, name| libc::setsockopt(s, level, name, ulp.as_ptr().cast(), 4);
            assert_eq!(errno(set(libc::IPPROTO_TCP, libc::TCP_ULP).into()), libc::ENOSYS);
            assert_eq!(errno(set(libc::SOL_SOCKET, libc::SO_ATTACH_FILTER).into()), libc::ENOSYS);
            assert_eq!(errno(libc::listen(s, 1).into()), libc::ENOSYS);
        }
    });
}

#[test]
fn no_process_no_signal_no_debugger() {
    // A neighbour of the same user, as Kild itself may be.
    let mut neighbour = std::env::var(CASE).is_err().then(|| Command::new("sleep").arg("60").spawn().unwrap());
    if let Some(child) = &neighbour {
        std::fs::write(dir().join("sandbox-neighbour"), child.id().to_string()).unwrap();
    }
    let pid: i32 = std::fs::read_to_string(dir().join("sandbox-neighbour")).unwrap().parse().unwrap();
    sandboxed("no_process_no_signal_no_debugger", move || {
        assert!(Command::new("/bin/true").status().is_err());
        let (path, none) = (CString::new("/bin/true").unwrap(), std::ptr::null::<libc::c_char>());
        // SAFETY: every call is refused before it reads its arguments; those
        // that would not be are plain numbers or valid pointers.
        unsafe {
            assert_eq!(errno(libc::fork().into()), libc::ENOSYS);
            assert_eq!(errno(libc::syscall(libc::SYS_clone3, 0, 0)), libc::ENOSYS);
            assert_eq!(errno(libc::syscall(libc::SYS_clone, libc::SIGCHLD, 0, 0, 0, 0)), libc::ENOSYS);
            assert_eq!(errno(libc::execve(path.as_ptr(), &none, &none).into()), libc::ENOSYS);
            for (what, got) in [
                ("ptrace", libc::syscall(libc::SYS_ptrace, libc::PTRACE_ATTACH, pid, 0, 0)),
                ("process_vm_readv", libc::syscall(libc::SYS_process_vm_readv, pid, 0, 0, 0, 0, 0)),
                ("kill", libc::kill(pid, libc::SIGTERM).into()),
                ("tkill", libc::syscall(libc::SYS_tkill, pid, libc::SIGTERM)),
                ("tgkill", libc::syscall(libc::SYS_tgkill, pid, pid, libc::SIGTERM)),
                ("setpriority", libc::syscall(libc::SYS_setpriority, 0, pid, 19)),
                ("F_SETOWN", libc::fcntl(0, libc::F_SETOWN, pid).into()),
                ("bpf", libc::syscall(libc::SYS_bpf, 0, 0, 0)),
                ("io_uring", libc::syscall(libc::SYS_io_uring_setup, 1, 0)),
                ("userfaultfd", libc::syscall(libc::SYS_userfaultfd, 0)),
                ("unshare", libc::syscall(libc::SYS_unshare, libc::CLONE_NEWUSER)),
                ("setuid", libc::syscall(libc::SYS_setuid, 0)),
                ("keyctl", libc::syscall(libc::SYS_keyctl, 0, 0, 0, 0, 0)),
            ] {
                if got != -1 {
                    panic!("{what} worked");
                }
            }
            assert_eq!(libc::prctl(libc::PR_GET_DUMPABLE), -1, "asking is not allowed either");
        }
    });
    if let Some(child) = &mut neighbour {
        assert!(child.try_wait().unwrap().is_none(), "the neighbour was stopped");
        child.kill().unwrap();
        child.wait().unwrap();
    }
}

/// Everything the runner needs still works under strict: threads, name
/// resolution, TCP, compiling into executable memory, a call with a request of
/// its own, both WASI versions, a crash and a full stack.
#[test]
fn a_whole_function_still_runs() {
    sandboxed_by_hand("a_whole_function_still_runs", |cfg, listener, target| {
        assert!(("localhost", 0).to_socket_addrs().unwrap().count() > 0);
        let udp = UdpSocket::bind("127.0.0.1:0").unwrap();
        udp.connect("127.0.0.1:9").unwrap();
        let mut plain = TcpStream::connect(("127.0.0.1", target)).unwrap();
        plain.set_nodelay(true).unwrap();
        plain.write_all(b"GET / HTTP/1.1\r\n\r\n").unwrap();
        plain.read_exact(&mut [0; 4]).unwrap();

        let (engine, warnings) = f_wasm::engine::engine(&cfg, false).unwrap();
        assert!(warnings.is_empty(), "{warnings:?}");
        let state = cfg.state_dir.clone();
        run(async {
            let s = Server::serve(engine, cfg, listener);
            for name in ["probe", "wasi03"] {
                s.deploy(file(name, &state.join(name))).await.unwrap();
            }
            let f = s.caller("probe").await;
            f.post("/echo", "hello").await.works("hello");
            let r = f.get(&format!("/fetch?http://localhost:{target}/")).await;
            assert_eq!(serde_json::from_str::<Value>(&r.body).unwrap()["status"], 200, "{}", r.body);
            f.get("/recurse").await.fails(502, "failed", "endless recursion");
            f.get("/panic").await.fails(502, "failed", "crashed");
            f.get("/alloc?100").await.fails(502, "failed", "limits.memoryMb");
            assert_eq!(s.caller("wasi03").await.get("/").await.body, "hello from wasi 0.3");
            // The cache is written by a thread of its own.
            assert!(std::fs::read_dir(state.join("cache")).unwrap().count() > 0);
        });
    });
}

/// Like `sandboxed`, but with what main.rs does before it enters: the listener
/// is open and the components are in the state directory.
fn sandboxed_by_hand(case: &str, inside: impl FnOnce(Config, TcpListener, u16)) {
    let cfg = config();
    if std::env::var(CASE).as_deref() != Ok(case) {
        for name in ["probe", "wasi03"] {
            std::fs::copy(guest(name), cfg.state_dir.join(name)).unwrap();
        }
        let _ = std::fs::remove_dir_all(cfg.state_dir.join("cache"));
        return sandboxed(case, || unreachable!());
    }
    let cfg = Config { node: serde_json::from_value(node(&["127.0.0.0/8", "::1/128"])).unwrap(), ..cfg };
    let web = TcpListener::bind("127.0.0.1:0").unwrap();
    let port = web.local_addr().unwrap().port();
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    f_wasm::egress::roots();
    enter(&cfg);
    std::thread::spawn(move || {
        for stream in web.incoming() {
            let mut stream = stream.unwrap();
            let _ = stream.read(&mut [0; 4096]);
            let _ = stream.write_all(b"HTTP/1.1 200 OK\r\ncontent-length: 2\r\n\r\nok");
        }
    });
    inside(cfg, listener, port);
    // SAFETY: ends the process.
    unsafe { libc::_exit(0) }
}
