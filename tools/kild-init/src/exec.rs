//! A command run beside the workload, as `docker exec` runs one.

use std::fs::File;
use std::io::{self, Read, Write};
use std::os::fd::{AsFd, OwnedFd};
use std::sync::Arc;
use std::thread;

use crate::conn::{Conn, STILL_THERE};
use crate::fail::{Fail, Res, Why};
use crate::frame::CHUNK;
use crate::proto::{Exec, ExecExit, ToGuest, from_guest::Msg, to_guest::Msg as To};
use crate::rules::{exec_advice, exit_code};
use crate::spawn::{Launch, Started, ended, null};
use crate::sys::{self, GONE};
use crate::vm::Vm;

pub fn exec(vm: &Vm, conn: &Arc<Conn>, version: u32, e: &Exec) -> Res<()> {
    let run = vm.running()?;
    let command = e.args.first().filter(|a| !a.is_empty()).ok_or_else(|| Fail::invalid("an exec needs a command"))?;
    let since = vm.pauses();
    let mut config = run.config.clone();
    config.env = run.env();
    config.args.clone_from(&e.args);
    config.tty = e.tty;
    let mut names: Vec<_> = e.env.iter().collect();
    names.sort_unstable();
    for (k, v) in names {
        if k.is_empty() || k.contains(['=', '\0']) {
            return Err(Fail::invalid(format!("bad variable name {k:?}")));
        }
        config.env.push(format!("{k}={v}"));
    }
    let (stdin_r, stdin) = sys::pipe().why("make a pipe")?;
    let (out, out_w) = sys::pipe().why("make a pipe")?;
    let (err, err_w) = sys::pipe().why("make a pipe")?;
    let vm_mode = vm.plain.is_none();
    let started = vm.children.launch(
        &vm.exe,
        Launch {
            kind: if vm_mode { c"exec" } else { c"plain" },
            config: &config,
            stdio: if e.tty { [null()?, null()?, null()?] } else { [stdin_r, out_w, err_w] },
            flags: 0,
            cgroup: vm_mode.then(|| File::open(crate::boot::CGROUP).why("open the workload's cgroup")).transpose()?,
            join: vm_mode.then(|| run.pidfd.as_fd()),
        },
    );
    let started = started.map_err(|f| match vm.running() {
        Err(ended) => ended,
        Ok(_) => Fail::precondition(format!("start {command:?}: {}{}", f.message, exec_advice(&f.message))),
    })?;
    let Started { pid, pidfd, tty } = started;
    let (stdin, streams) = match tty {
        Some(t) => {
            if e.cols > 0 && e.rows > 0 {
                sys::set_window(&t, e.cols, e.rows);
            }
            (t.try_clone(), [Some(t), None])
        }
        None => (Ok(stdin), [Some(out), Some(err)]),
    };
    let mut over = false;
    let r = stdin.and_then(|s| sys::set_nonblocking(&s).map(|()| s)).why("prepare standard input").and_then(|stdin| {
        thread::scope(|s| {
            let command = &pidfd;
            // The VM was paused or saved under the client, and not left by it: the command goes on alone.
            let cut = move || vm.pauses() != since;
            let input = move || {
                let end = e.tty.then(|| stdin.try_clone().ok()).flatten();
                read_input(conn, stdin, e.tty, command);
                match end {
                    _ if ended(command) => {}
                    _ if !cut() => vm.children.kill(pid), // the client is gone
                    // A terminal's end of input: a shell that waits at its prompt leaves, now or after what it runs.
                    Some(mut tty) => drop(tty.write_all(&[4])),
                    None => {}
                }
            };
            thread::Builder::new().spawn_scoped(s, input).why("start a thread")?;
            let send = |m: Msg| conn.send(m).or_else(|e| if cut() { Ok(()) } else { Err(e) });
            if send(Vm::opened(version).into()).is_ok() && send_output(send, command, streams, e.tty).is_ok() {
                let code = exit_code(vm.children.wait(pid));
                over = true;
                let _ = conn.send(ExecExit { code, ..Default::default() });
                conn.finish(); // the host hangs up once it has read that, which ends the thread above
            } else {
                conn.hang_up();
            }
            Ok(())
        })
    });
    // Whatever went wrong: no command stays behind, and its status is taken. Once: the number may be another
    // command's by now.
    if !over {
        vm.children.kill(pid);
        vm.children.wait(pid);
    }
    r
}

/// Passes standard input and window sizes on until the client is gone.
fn read_input(conn: &Conn, stdin: File, tty: bool, command: &OwnedFd) {
    let mut stdin = Some(stdin);
    while let Ok(m) = conn.receive::<ToGuest>() {
        match (m.msg, &stdin) {
            (Some(To::Data(d)), Some(f)) => match write_all(f, &d, conn, command) {
                Ok(true) => {}
                Ok(false) => return,
                Err(_) => stdin = None, // the command closed it, or has ended
            },
            // A terminal has no end of input: the program would not see one in a container either.
            (Some(To::End(_)), _) if !tty => stdin = None,
            (Some(To::Resize(r)), Some(f)) if tty => sys::set_window(f, r.cols, r.rows),
            _ => {}
        }
    }
}

/// Writes to a command that may not read, without missing that the client left (false).
fn write_all(mut f: &File, mut data: &[u8], conn: &Conn, command: &OwnedFd) -> io::Result<bool> {
    while !data.is_empty() {
        match f.write(data) {
            Ok(n) => data = &data[n..],
            Err(e) if e.kind() == io::ErrorKind::Interrupted => {}
            Err(e) if e.kind() == io::ErrorKind::WouldBlock => {
                let fds = [
                    (Some(f.as_fd()), libc::POLLOUT),
                    (Some(conn.file().as_fd()), libc::POLLRDHUP),
                    (Some(command.as_fd()), libc::POLLIN),
                ];
                let ready = sys::poll(fds, STILL_THERE.as_millis() as i32)?;
                if ready[1] & GONE != 0 || ready == [0; 3] && conn.probe(Msg::Stdout(Vec::new())).is_err() {
                    return Ok(false);
                }
                if ready[2] != 0 {
                    return Err(io::ErrorKind::BrokenPipe.into());
                }
            }
            Err(e) => return Err(e),
        }
    }
    Ok(true)
}

/// Sends what the command writes until it has ended, with all it wrote by then. What it left running in the
/// background is not waited for.
fn send_output(
    send: impl Fn(Msg) -> io::Result<()>,
    pidfd: &OwnedFd,
    mut from: [Option<File>; 2],
    tty: bool,
) -> io::Result<()> {
    let wrap: [fn(Vec<u8>) -> Msg; 2] = [Msg::Stdout, Msg::Stderr];
    let mut buf = vec![0; CHUNK];
    loop {
        let [out, err] = &from;
        let watch = [
            (out.as_ref().map(AsFd::as_fd), libc::POLLIN),
            (err.as_ref().map(AsFd::as_fd), libc::POLLIN),
            (Some(pidfd.as_fd()), libc::POLLIN),
        ];
        let [o, e, ended] = sys::poll(watch, -1)?;
        for i in 0..2 {
            let ready = [o, e][i] != 0;
            let Some(f) = from[i].as_mut().filter(|_| ready || ended != 0) else { continue };
            if ended != 0 && !tty {
                // Exactly what is in the pipe now: a process in the background may go on writing.
                let mut left = sys::readable(f);
                while left > 0 {
                    let n = f.read(&mut buf[..left.min(CHUNK)])?;
                    if n == 0 {
                        break;
                    }
                    send(wrap[i](buf[..n].to_vec()))?;
                    left -= n;
                }
                continue;
            }
            match f.read(&mut buf) {
                Err(e) if matches!(e.raw_os_error(), Some(libc::EINTR | libc::EAGAIN)) => {}
                Ok(0) | Err(_) => from[i] = None, // EIO: a terminal nobody has open any more
                Ok(n) => send(wrap[i](buf[..n].to_vec()))?,
            }
        }
        if ended != 0 && !(tty && terminal_has_more(&from[0])) {
            return Ok(());
        }
    }
}

/// The kernel moves a terminal's last output in the background: shortly after the end more may come.
fn terminal_has_more(master: &Option<File>) -> bool {
    let Some(m) = master else { return false };
    sys::poll([(Some(m.as_fd()), libc::POLLIN)], 50).is_ok_and(|[r]| r & libc::POLLIN != 0)
}
