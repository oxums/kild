//! Warm instances: a function that asks for it keeps its instance from call to
//! call, memory and all. That memory is what the sandbox protects, so an
//! instance only ever serves the very `Function` it was made for: one id, one
//! version, one environment, one deploy. One that trapped, ran out of time or
//! lost its client is gone with its store before it could come here.

use crate::call::Warm;
use crate::engine::Function;
use crate::limits::Project;
use std::sync::atomic::{AtomicU32, Ordering::Relaxed};
use std::sync::{Arc, Mutex, Weak};
use std::time::Duration;
use tokio::time::Instant;

/// The instances nobody uses, the one that waits longest first. They keep
/// their places in the pool and their memory, and are the first to give both
/// up when a call needs them.
#[derive(Default)]
pub struct Idle {
    list: Mutex<List>,
    /// Calls that wait for a place in the pool.
    pub waiting: AtomicU32,
}

#[derive(Default)]
struct List {
    all: Vec<Rest>,
    sweeping: bool,
}

struct Rest {
    of: Arc<Function>,
    warm: Warm,
    until: Instant,
}

/// A call in one of the two queues.
pub struct Waiting<'a>(&'a AtomicU32);

impl Drop for Waiting<'_> {
    fn drop(&mut self) {
        self.0.fetch_sub(1, Relaxed);
    }
}

impl Idle {
    /// The newest one of `f`, so that the others can grow old.
    pub fn take(&self, f: &Arc<Function>) -> Option<Warm> {
        let mut list = self.list.lock().unwrap();
        let at = list.all.iter().rposition(|r| Arc::ptr_eq(&r.of, f))?;
        Some(list.all.remove(at).warm)
    }

    /// Puts one aside, or gives it back when somebody waits for its place.
    ///
    /// shortcut: the one who waits may be a call of the same function, which
    /// then starts an instance of its own; hand it over if full pools turn out
    /// to be common with reuse.
    pub fn put(self: &Arc<Idle>, f: &Arc<Function>, warm: Warm, idle: Duration) -> Option<Warm> {
        let mut list = self.list.lock().unwrap();
        if self.waiting.load(Relaxed) > 0 || f.project.waiting.load(Relaxed) > 0 {
            return Some(warm);
        }
        list.all.push(Rest { of: f.clone(), warm, until: Instant::now() + idle });
        if !std::mem::replace(&mut list.sweeping, true) {
            tokio::spawn(sweep(Arc::downgrade(self)));
        }
        None
    }

    /// Joins a queue, unless `max` are in it already. After this nothing is put
    /// aside that the queue is for: `put` looks under the same lock.
    pub fn wait<'a>(&self, queue: &'a AtomicU32, max: u32) -> Option<Waiting<'a>> {
        let _list = self.list.lock().unwrap();
        let waiting = Waiting(queue);
        (queue.fetch_add(1, Relaxed) < max).then_some(waiting)
    }

    /// Throws away the oldest one, of a project or of all.
    pub fn evict(&self, of: Option<&Arc<Project>>) -> bool {
        let rest = {
            let mut list = self.list.lock().unwrap();
            let at = list.all.iter().position(|r| of.is_none_or(|p| Arc::ptr_eq(&r.of.project, p)));
            at.map(|at| list.all.remove(at))
        };
        rest.is_some() // and dropped, without the lock
    }

    /// Throws away all of a version that no longer serves.
    pub fn forget(&self, f: &Arc<Function>) {
        let gone: Vec<Rest> = {
            let mut list = self.list.lock().unwrap();
            list.all.extract_if(.., |r| Arc::ptr_eq(&r.of, f)).collect()
        };
        drop(gone);
    }

    pub fn count(&self) -> usize {
        self.list.lock().unwrap().all.len()
    }
}

/// Throws instances away when their time is over; ends when none is left.
async fn sweep(idle: Weak<Idle>) {
    loop {
        let Some(this) = idle.upgrade() else { return };
        let (old, next) = {
            let mut list = this.list.lock().unwrap();
            let now = Instant::now();
            // All wait equally long, so they are in the order of their end.
            let over = list.all.iter().take_while(|r| r.until <= now).count();
            let old: Vec<Rest> = list.all.drain(..over).collect();
            let next = list.all.first().map(|r| r.until);
            list.sweeping = next.is_some();
            (old, next)
        };
        drop((old, this));
        match next {
            Some(at) => tokio::time::sleep_until(at).await,
            None => return,
        }
    }
}
