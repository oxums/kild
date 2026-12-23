//! Accepts connections and gives each a thread. What goes wrong in one, a panic included, ends at its edge.

use std::fs::File;
use std::os::fd::OwnedFd;
use std::os::unix::net::UnixListener;
use std::panic::{AssertUnwindSafe, catch_unwind};
use std::sync::Arc;
use std::sync::atomic::{AtomicUsize, Ordering::SeqCst};
use std::thread;
use std::time::Duration;

use crate::boot::log;
use crate::conn::{Conn, broken};
use crate::fail::{Fail, Res};
use crate::files::Tree;
use crate::proto::{Done, Open, What};
use crate::vm::{MAX_FILES_BYTES, Vm, busy};
use crate::{dial, exec, rules, sys};

/// Requests at once: each is a thread, and an exec is a process of the workload besides. The contract has no
/// field for it, and the host asks for far fewer.
const MAX_REQUESTS: usize = 64;

/// Threads at once: the requests, the control and output connections, and those that said nothing yet.
const MAX_CONNECTIONS: usize = MAX_REQUESTS + 16;

/// How long a new connection may take to say what it is for.
const FIRST_MESSAGE: Duration = Duration::from_secs(10);

pub enum Listener {
    Vsock(OwnedFd),
    Unix(UnixListener),
}

impl Listener {
    fn accept(&self) -> std::io::Result<Option<File>> {
        match self {
            Self::Unix(l) => l.accept().map(|(s, _)| Some(OwnedFd::from(s).into())),
            // Only the host: a program in the VM can reach this port as well (vsock's loopback).
            Self::Vsock(l) => sys::vsock_accept(l).map(|(f, cid)| (cid == libc::VMADDR_CID_HOST).then_some(f)),
        }
    }
}

pub fn serve(vm: &Arc<Vm>, listener: &Listener) -> ! {
    let count = Arc::new(AtomicUsize::new(0));
    loop {
        let conn = match listener.accept() {
            Ok(Some(f)) => Arc::new(Conn::new(f)),
            Ok(None) => continue,
            Err(e) => {
                log(&format!("no connection was accepted: {}", crate::fail::text(&e)));
                thread::sleep(Duration::from_millis(100));
                continue;
            }
        };
        if count.fetch_add(1, SeqCst) >= MAX_CONNECTIONS {
            count.fetch_sub(1, SeqCst);
            conn.fail(&busy(MAX_REQUESTS));
            continue;
        }
        let (vm, counter, for_thread) = (Arc::clone(vm), Arc::clone(&count), Arc::clone(&conn));
        // The stack is address space until it is used. Removing a deep directory tree recurses.
        let thread = thread::Builder::new().stack_size(8 << 20).spawn(move || {
            let conn = for_thread;
            let r = catch_unwind(AssertUnwindSafe(|| handle(&vm, &conn)));
            if let Err(f) = r.unwrap_or_else(|_| Err(Fail::internal("a bug in kild-init: the request panicked"))) {
                conn.fail(&f);
            }
            conn.close();
            counter.fetch_sub(1, SeqCst);
        });
        if thread.is_err() {
            count.fetch_sub(1, SeqCst);
            conn.fail(&Fail::exhausted(
                "the VM could not start another thread: its memory is used up. Raise the service's memory limit",
            ));
        }
    }
}

fn handle(vm: &Arc<Vm>, conn: &Arc<Conn>) -> Res<()> {
    conn.receive_timeout(FIRST_MESSAGE);
    let open: Open = conn.receive().map_err(|e| broken(&e))?;
    conn.receive_timeout(Duration::ZERO);
    let version = rules::choose_version(open.version, open.oldest)?;
    let call = |f: &dyn Fn() -> Res<()>| vm.call(conn, true, MAX_REQUESTS, f);
    let gone = |_| Fail::unavailable("the connection ended");
    if !matches!(open.what, Some(What::Control(_))) {
        vm.awake()?;
    }
    match open.what {
        Some(What::Control(_)) => vm.serve_control(conn, version),
        Some(What::Output(_)) => {
            conn.send(Vm::opened(version)).map_err(gone)?;
            vm.output.serve(conn)
        }
        Some(What::Exec(e)) => vm.call(conn, false, MAX_REQUESTS, || exec::exec(vm, conn, version, &e)),
        Some(What::Dial(d)) => call(&|| dial::dial(vm, conn, version, &d)),
        Some(What::Stats(_)) => conn.send(vm.stats()?).map_err(gone),
        Some(What::Files(r)) => call(&|| conn.send(Tree::open(vm)?.run(&r)?).map_err(gone)),
        Some(What::ReadFile(r)) => call(&|| Tree::open(vm)?.read(conn, &r)),
        Some(What::WriteFile(w)) => call(&|| Tree::open(vm)?.write(conn, version, &w)),
        Some(What::ReloadFile(r)) => call(&|| {
            vm.running()?;
            vm.mounted_file(&r.path)?;
            conn.send(Vm::opened(version)).map_err(gone)?;
            // Whole before it is written: an upload that is cut off leaves the old content.
            let mut content = Vec::new();
            conn.upload(|d| {
                content.extend(d);
                if content.len() > MAX_FILES_BYTES {
                    return Err(Fail::exhausted(format!("{} is too large for a mounted file", r.path)));
                }
                Ok(())
            })?;
            vm.reload_file(&r.path, &content)?;
            conn.send(Done {}).map_err(gone)
        }),
        None => Err(Fail::invalid("the first message must be an Open that says what the connection is for")),
    }
}
