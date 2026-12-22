//! One connection with the host.

use std::fs::File;
use std::io::{self, Read, Write};
use std::sync::Mutex;
use std::sync::atomic::{AtomicBool, Ordering::SeqCst};
use std::time::Duration;

use buffa::Message;

use crate::fail::{Fail, Res};
use crate::frame::{self, CHUNK, MAX_FRAME, ReadError};
use crate::proto::from_guest::Msg;
use crate::proto::{Exited, Failure, FromGuest, ToGuest, to_guest};
use crate::sys;

/// A text for a person is never longer than this.
const MAX_TEXT: usize = 8192;

pub struct Conn {
    file: File,
    writing: Mutex<()>,
    told_exit: AtomicBool,
}

impl Conn {
    pub fn new(file: File) -> Self {
        Self { file, writing: Mutex::new(()), told_exit: AtomicBool::new(false) }
    }

    pub fn file(&self) -> &File {
        &self.file
    }

    pub fn receive<M: Message>(&self) -> Result<M, ReadError> {
        frame::read(&mut &self.file)
    }

    pub fn send(&self, m: impl Into<Msg>) -> io::Result<()> {
        self.send_encoded(&encode(m.into()))
    }

    pub fn send_encoded(&self, bytes: &[u8]) -> io::Result<()> {
        let _one = sys::lock(&self.writing);
        // Half a message makes the rest unreadable: the connection ends with it.
        (&self.file).write_all(bytes).inspect_err(|_| self.hang_up())
    }

    pub fn fail(&self, f: &Fail) {
        let mut message = f.message.clone();
        message.truncate(message.floor_char_boundary(MAX_TEXT));
        let _ = self.send(Failure { code: f.code, message });
    }

    /// Exited is sent once on a connection, whoever comes first: the end itself, or a control that arrives then.
    pub fn send_exited(&self, e: &Exited) {
        if !self.told_exit.swap(true, SeqCst) {
            let _ = self.send(e.clone());
        }
    }

    /// Ends the connection for both sides; threads that read or write it wake up.
    pub fn hang_up(&self) {
        sys::shutdown(&self.file, libc::SHUT_RDWR);
    }

    /// Ends the connection after its last message: what the host is still sending is read and dropped, so that
    /// the message is not lost to a reset. A host that does not hang up is not waited for long.
    pub fn close(&self) {
        sys::shutdown(&self.file, libc::SHUT_WR);
        self.receive_timeout(Duration::from_secs(1));
        let _ = io::copy(&mut (&self.file).take(2 * MAX_FRAME as u64), &mut io::sink());
        self.hang_up();
    }

    pub fn receive_timeout(&self, t: Duration) {
        sys::socket_timeout(&self.file, libc::SO_RCVTIMEO, t);
    }

    pub fn send_timeout(&self, t: Duration) {
        sys::socket_timeout(&self.file, libc::SO_SNDTIMEO, t);
    }

    /// Reads data messages up to the End.
    pub fn upload(&self, mut sink: impl FnMut(Vec<u8>) -> Res<()>) -> Res<()> {
        loop {
            match self.receive::<ToGuest>().map(|m| m.msg) {
                Ok(Some(to_guest::Msg::Data(d))) => sink(d)?,
                Ok(Some(to_guest::Msg::End(_))) => return Ok(()),
                Ok(_) => return Err(Fail::invalid("only data and end can follow here")),
                Err(e) => return Err(broken(&e)),
            }
        }
    }

    /// Sends a stream as data messages until it ends.
    pub fn pump(&self, mut from: impl Read, wrap: fn(Vec<u8>) -> Msg) -> io::Result<()> {
        let mut buf = vec![0; CHUNK];
        loop {
            match from.read(&mut buf) {
                Ok(0) => return Ok(()),
                Ok(n) => self.send(wrap(buf[..n].to_vec()))?,
                Err(e) if e.kind() == io::ErrorKind::Interrupted => {}
                Err(e) => return Err(e),
            }
        }
    }
}

pub fn encode(m: Msg) -> Vec<u8> {
    frame::encode(&FromGuest { msg: Some(m) })
}

/// Why a message could not be read, for whoever still listens.
pub fn broken(e: &ReadError) -> Fail {
    match e {
        ReadError::Closed => Fail::unavailable("the connection ended early"),
        ReadError::TooLarge(n) => Fail::invalid(format!(
            "a message of {n} bytes is over the limit of {MAX_FRAME}: send the data in smaller parts"
        )),
        ReadError::Malformed(why) => Fail::invalid(format!("a message is not kild.guest.v1: {why}")),
    }
}
