//! Processes: starting them, and one reaper for all of them.

use std::collections::HashMap;
use std::ffi::CStr;
use std::fs::File;
use std::io::{Read, Write};
use std::os::fd::{AsFd, BorrowedFd, OwnedFd};
use std::os::unix::net::UnixStream;
use std::sync::{Condvar, Mutex, PoisonError};
use std::thread;
use std::time::Duration;

use crate::fail::{Fail, Res, Why};
use crate::frame;
use crate::proto::Configure;
use crate::{CHILD, sys};

/// The children that were started: None while one runs, then its wait status until somebody took it.
#[derive(Default)]
pub struct Children {
    all: Mutex<HashMap<i32, Option<i32>>>,
    changed: Condvar,
}

pub struct Launch<'a> {
    /// What the child becomes: "workload", "exec" or "plain" (child.rs).
    pub kind: &'static CStr,
    pub config: &'a Configure,
    pub stdio: [File; 3],
    pub flags: u64,
    pub cgroup: Option<File>,
    /// A process whose pid namespace the child is born in.
    pub join: Option<BorrowedFd<'a>>,
}

pub struct Started {
    pub pid: i32,
    pub pidfd: OwnedFd,
    pub tty: Option<File>,
}

impl Children {
    /// Reaps every child that ends, for ever: the ones somebody waits for, and orphans, whose parent PID 1 is.
    pub fn reap(&self) {
        loop {
            // The status stays with the kernel until the lock is held: start() holds it from before the child
            // exists until it is in the map, so no child that is waited for can be taken for an orphan.
            let ended = sys::next_ended();
            let mut all = sys::lock(&self.all);
            if let Ok(pid) = ended {
                let status = sys::reap(pid);
                if let Some(s) = all.get_mut(&pid) {
                    *s = Some(status);
                }
                self.changed.notify_all();
            } else {
                // No children. start() wakes this up; the timeout covers what it cannot see.
                drop(self.changed.wait_timeout(all, Duration::from_secs(1)));
            }
        }
    }

    fn start(&self, l: &Launch, exe: &OwnedFd, channel: &OwnedFd) -> std::io::Result<(i32, OwnedFd)> {
        let name = sys::cstr(CHILD)?;
        let mut all = sys::lock(&self.all);
        let (pid, pidfd) = sys::start(l.flags, l.cgroup.as_ref(), exe, &name, l.kind, &l.stdio, channel)?;
        all.insert(pid, None);
        self.changed.notify_all();
        Ok((pid, pidfd))
    }

    /// Starts a process and returns once it runs its program, or says why it could not.
    pub fn launch(&self, exe: &File, l: Launch) -> Res<Started> {
        let (mut ours, low) = UnixStream::pair().why("make a socket pair")?;
        let theirs = sys::duplicate_high(&low).why("duplicate a descriptor")?;
        drop(low); // while a copy is open here, the child's end never reads as closed
        let exe = sys::duplicate_high(exe).why("duplicate a descriptor")?;
        let started = match l.join {
            None => self.start(&l, &exe, &theirs),
            // A thread that joined a pid namespace has its children born there, and cannot go back to making
            // threads: a short-lived one does it.
            Some(ns) => thread::scope(|s| {
                let born = || sys::setns(ns, libc::CLONE_NEWPID).and_then(|()| self.start(&l, &exe, &theirs));
                let t = thread::Builder::new().spawn_scoped(s, born)?;
                t.join().unwrap_or_else(|_| Err(std::io::Error::other("a panic")))
            }),
        };
        let (pid, pidfd) = started.why("start a process")?;
        drop(theirs);
        // Its ends of the pipes are the child's alone now, so that they close with it.
        drop(l.stdio);
        match handshake(&mut ours, l.config, &pidfd) {
            Ok(tty) => Ok(Started { pid, pidfd, tty }),
            Err(f) => {
                let _ = sys::pidfd_signal(&pidfd, libc::SIGKILL);
                self.wait(pid);
                Err(f)
            }
        }
    }

    /// Waits for a child's end and takes its status.
    pub fn wait(&self, pid: i32) -> i32 {
        let mut all = sys::lock(&self.all);
        loop {
            match all.get(&pid) {
                Some(Some(status)) => {
                    let status = *status;
                    all.remove(&pid);
                    return status;
                }
                Some(None) => all = self.changed.wait(all).unwrap_or_else(PoisonError::into_inner),
                None => return 0,
            }
        }
    }

    /// Kills a child with its process group, unless it has ended: the number may be another process by then.
    pub fn kill(&self, pid: i32) {
        if let Some(None) = sys::lock(&self.all).get(&pid) {
            sys::kill_group(pid, libc::SIGKILL);
        }
    }

    pub fn kill_all(&self) {
        for (pid, _) in sys::lock(&self.all).iter().filter(|(_, status)| status.is_none()) {
            sys::kill_group(*pid, libc::SIGKILL);
        }
    }
}

/// What the child says before it is the program: a terminal to take, an error, and that it tries now. A
/// connection that ends after TRYING closed because the exec worked.
pub const TERMINAL: u8 = b'T';
pub const TRYING: u8 = b'X';
pub const ERROR: u8 = b'E';

fn handshake(channel: &mut UnixStream, config: &Configure, pidfd: &OwnedFd) -> Res<Option<File>> {
    let _ = channel.write_all(&frame::encode(config));
    let (mut tty, mut trying) = (None, false);
    loop {
        let mut tag = [0];
        match channel.read(&mut tag).why("hear from the new process")? {
            0 if trying => return Ok(tty),
            0 => {
                return Err(Fail::internal(
                    "the new process ended before it could run its command (killed, or out of memory?)",
                ));
            }
            _ => {}
        }
        match tag[0] {
            TERMINAL => {
                let mut n = [0; 4];
                channel.read_exact(&mut n).why("hear from the new process")?;
                tty = Some(sys::pidfd_getfd(pidfd, u32::from_le_bytes(n)).why("take the terminal")?);
                channel.write_all(&[TERMINAL]).why("answer the new process")?;
            }
            TRYING => trying = true,
            _ => {
                let mut text = String::new();
                let _ = channel.take(8192).read_to_string(&mut text);
                return Err(Fail::precondition(text));
            }
        }
    }
}

/// Standard input of a process that gets none.
pub fn null() -> Res<File> {
    File::options().read(true).write(true).open("/dev/null").why("open /dev/null")
}

/// Whether a process has ended.
pub fn ended(pidfd: &OwnedFd) -> bool {
    sys::poll([(Some(pidfd.as_fd()), libc::POLLIN)], 0).is_ok_and(|[r]| r != 0)
}
