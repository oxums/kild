//! What the workload writes, for the one output connection. It stays in the pipes until somebody reads: a full
//! pipe stops the workload, and nothing is dropped or piled up here.

use std::fs::File;
use std::io::Read;
use std::os::fd::AsFd;
use std::sync::{Arc, Condvar, Mutex, PoisonError};
use std::time::Instant;

use crate::conn::{Conn, encode};
use crate::fail::Res;
use crate::frame::CHUNK;
use crate::proto::{End, from_guest::Msg};
use crate::sys::{self, GONE};

#[derive(Default)]
pub struct Output {
    inner: Mutex<Inner>,
    changed: Condvar,
}

#[derive(Default)]
struct Inner {
    /// Who may read: the newest connection.
    conn: Option<Arc<Conn>>,
    /// None before the workload started and while a connection is reading.
    streams: Option<Streams>,
    drained: bool,
}

#[derive(Default)]
struct Streams {
    from: [Option<File>; 2],
    /// A message a broken connection did not take. The next one gets it first.
    unsent: Option<Vec<u8>>,
}

impl Output {
    /// The workload started: these are its standard output and error (one of them, with a terminal).
    pub fn start(&self, from: [Option<File>; 2]) {
        sys::lock(&self.inner).streams = Some(Streams { from, unsent: None });
        self.changed.notify_all();
    }

    /// Ends the connection that reads. What the workload wrote stays for the next one.
    pub fn hang_up(&self) {
        if let Some(c) = &sys::lock(&self.inner).conn {
            c.hang_up();
        }
    }

    pub fn serve(&self, conn: &Arc<Conn>) -> Res<()> {
        let mut inner = sys::lock(&self.inner);
        if let Some(old) = inner.conn.replace(Arc::clone(conn)) {
            old.hang_up();
        }
        self.changed.notify_all();
        let mut streams = loop {
            if !inner.conn.as_ref().is_some_and(|c| Arc::ptr_eq(c, conn)) {
                return Ok(()); // a newer connection took over
            }
            if inner.drained {
                break Streams::default();
            }
            if let Some(s) = inner.streams.take() {
                break s;
            }
            inner = self.changed.wait(inner).unwrap_or_else(PoisonError::into_inner);
        };
        drop(inner);
        let all = streams.send_to(conn) && conn.send(End {}).is_ok();
        if all {
            // Only a host that has read the End has everything: what is on its way is lost when the VM ends.
            conn.finish();
            conn.wait_hang_up();
        }
        let mut inner = sys::lock(&self.inner);
        if all {
            inner.drained = true;
        } else {
            inner.streams = Some(streams);
        }
        self.changed.notify_all();
        Ok(())
    }

    /// Waits until the host has read everything, not longer than `until`.
    pub fn wait_drained(&self, until: Instant) -> bool {
        let left = until.saturating_duration_since(Instant::now());
        let r = self.changed.wait_timeout_while(sys::lock(&self.inner), left, |i| !i.drained);
        r.unwrap_or_else(PoisonError::into_inner).0.drained
    }
}

impl Streams {
    /// Sends until both streams end (true) or the connection does.
    fn send_to(&mut self, conn: &Conn) -> bool {
        let mut buf = vec![0; CHUNK];
        loop {
            if let Some(m) = &self.unsent {
                if conn.send_encoded(m).is_err() {
                    return false;
                }
                self.unsent = None;
            }
            let [out, err] = &self.from;
            if out.is_none() && err.is_none() {
                return true;
            }
            let watch = [
                (out.as_ref().map(AsFd::as_fd), libc::POLLIN),
                (err.as_ref().map(AsFd::as_fd), libc::POLLIN),
                (Some(conn.file().as_fd()), libc::POLLRDHUP),
            ];
            let Ok([o, e, gone]) = sys::poll(watch, -1) else { return false };
            if gone & GONE != 0 {
                return false;
            }
            for i in [o, e].iter().enumerate().filter(|(_, ready)| **ready != 0).map(|(i, _)| i) {
                let Some(f) = &mut self.from[i] else { continue };
                match f.read(&mut buf) {
                    Err(e) if matches!(e.raw_os_error(), Some(libc::EINTR | libc::EAGAIN)) => {}
                    // A terminal's end is an error (EIO): no program has it open any more.
                    Ok(0) | Err(_) => self.from[i] = None,
                    Ok(n) => {
                        let data = buf[..n].to_vec();
                        let m = encode(if i == 0 { Msg::Stdout(data) } else { Msg::Stderr(data) });
                        if conn.send_encoded(&m).is_err() {
                            self.unsent = Some(m);
                            return false;
                        }
                    }
                }
            }
        }
    }
}
