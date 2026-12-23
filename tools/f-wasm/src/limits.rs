//! What one call may take, what one project's calls together, and what all.

use crate::reuse::Idle;
use std::sync::atomic::{AtomicU32, AtomicU64, Ordering};
use std::sync::{Arc, Mutex, Weak};
use tokio::sync::Semaphore;
use wasmtime::{ResourceLimiter, Result};

/// What a call used, readable after its store is gone.
#[derive(Default)]
pub struct Stats {
    pub peak: AtomicU64,
    pub requests: AtomicU32,
    pub tx: AtomicU64,
    pub rx: AtomicU64,
    pub fuel: AtomicU64,
    /// Requests under way (held::Open).
    pub open: AtomicU32,
    /// Why memory was refused, for the error when the guest then dies of it.
    pub refused: Mutex<Option<String>>,
}

/// Memory that running calls share.
#[derive(Debug)]
pub struct Total {
    pub max: u64,
    pub used: AtomicU64,
}

impl Total {
    pub fn new(max: u64) -> Total {
        Total { max, used: AtomicU64::new(0) }
    }

    fn take(&self, more: u64) -> bool {
        let sum = |used: u64| used.checked_add(more).filter(|sum| *sum <= self.max);
        self.used.try_update(Ordering::Relaxed, Ordering::Relaxed, sum).is_ok()
    }

    fn give(&self, back: u64) {
        self.used.fetch_sub(back, Ordering::Relaxed);
    }
}

/// Lookups at once, for all functions: half of the threads that wait for
/// something (server::runtime), so that deploys always find one.
pub const LOOKUPS: u32 = 512;

/// What one project's functions take of the runner together, up to the
/// projectShare setting: whatever they do, others find something left.
#[derive(Debug)]
pub struct Project {
    pub max_slots: u32,
    pub slots: Arc<Semaphore>,
    /// Calls that wait for one of these slots.
    pub waiting: AtomicU32,
    pub memory: Total,
    pub lookups: Arc<Semaphore>,
    /// Log lines that wait for the writer.
    pub lines: AtomicU64,
    pub max_lines: u64,
}

impl Project {
    /// `least` is the memory a single call may always have.
    pub fn new(percent: u32, slots: u32, memory: u64, least: u64) -> Project {
        let part = |all: u64| (all as u128 * percent as u128 / 100) as u64;
        let max_slots = (part(slots.into()) as u32).max(1);
        Project {
            max_slots,
            slots: Arc::new(Semaphore::new(max_slots as usize)),
            waiting: AtomicU32::new(0),
            memory: Total::new(part(memory).max(least)),
            lookups: Arc::new(Semaphore::new(part(LOOKUPS.into()).max(1) as usize)),
            lines: AtomicU64::new(0),
            max_lines: part(crate::control::QUEUE as u64).max(1),
        }
    }
}

/// One call's memory. It counts for its project and for the whole runner.
pub struct Limits {
    max: u64,
    table_elements: usize,
    used: u64,
    /// What the runner itself holds for the guest (held::Held).
    held: u64,
    /// Its tables, which have a limit of their own.
    tables: u64,
    project: Arc<Project>,
    total: Arc<Total>,
    /// Instances nobody uses: they go before a call is refused memory.
    idle: Weak<Idle>,
    stats: Arc<Stats>,
}

impl Limits {
    pub fn new(
        max: u64,
        table_elements: usize,
        project: Arc<Project>,
        total: Arc<Total>,
        idle: Weak<Idle>,
        stats: Arc<Stats>,
    ) -> Limits {
        Limits { max, table_elements, used: 0, held: 0, tables: 0, project, total, idle, stats }
    }

    /// The next call in the same instance: what its memory has stays counted.
    pub fn next(&mut self, stats: Arc<Stats>) {
        stats.peak.fetch_max(self.used, Ordering::Relaxed);
        self.stats = stats;
    }

    /// Percent of its limit that the instance has now.
    pub fn percent(&self) -> u64 {
        (u128::from(self.used + self.held) * 100 / u128::from(self.max.max(1))) as u64
    }

    /// Throws away one idle instance, of this project or of any.
    fn evict(&self, own: bool) -> bool {
        self.idle.upgrade().is_some_and(|idle| idle.evict(own.then_some(&self.project)))
    }

    /// Takes memory from what others may also want, or says why there is none.
    fn take(&self, more: u64) -> std::result::Result<(), String> {
        while !self.project.memory.take(more) {
            if self.evict(true) {
                continue;
            }
            return Err(format!(
                "this project's functions have no memory left: together they may use {} on this server. Try again when fewer of their calls run, or raise projectShare or maxMemoryTotal in the runner's settings",
                size(self.project.memory.max)
            ));
        }
        while !self.total.take(more) {
            if self.evict(false) {
                continue;
            }
            self.project.memory.give(more);
            return Err(format!(
                "the runner has no memory left: every function on this server together may use {}. Try again when fewer calls run, or raise maxMemoryTotal in the runner's settings",
                size(self.total.max)
            ));
        }
        Ok(())
    }

    fn give(&self, back: u64) {
        self.project.memory.give(back);
        self.total.give(back);
    }

    /// Counts what the runner itself holds for the guest now.
    pub fn hold(&mut self, bytes: u64) -> Result<()> {
        if let Err(why) = self.take(bytes.saturating_sub(self.held)) {
            self.refuse(why)?;
            return Err(wasmtime::Error::msg("no memory for the function's handles"));
        }
        self.give(self.held.saturating_sub(bytes));
        self.held = bytes;
        Ok(())
    }

    fn refuse(&self, why: String) -> Result<bool> {
        *self.stats.refused.lock().unwrap() = Some(why);
        Ok(false)
    }
}

impl Drop for Limits {
    fn drop(&mut self) {
        self.give(self.used + self.held + self.tables);
    }
}

impl ResourceLimiter for Limits {
    fn memory_growing(&mut self, current: usize, desired: usize, _: Option<usize>) -> Result<bool> {
        let more = desired.saturating_sub(current) as u64;
        let want = self.used.saturating_add(more);
        if want > self.max {
            return self.refuse(format!(
                "the function ran out of memory: it asked for {} and may use {}. Make it use less, or raise its memory limit (limits.memoryMb, up to the runner's memoryBytes)",
                size(want),
                size(self.max)
            ));
        }
        if let Err(why) = self.take(more) {
            return self.refuse(why);
        }
        self.used = want;
        self.stats.peak.fetch_max(want, Ordering::Relaxed);
        Ok(true)
    }

    fn table_growing(&mut self, current: usize, desired: usize, _: Option<usize>) -> Result<bool> {
        if desired > self.table_elements {
            return self.refuse(format!(
                "the function asked for a table of {desired} elements and the runner allows {}: raise tableElements in the runner's settings",
                self.table_elements
            ));
        }
        let more = (desired.saturating_sub(current) * size_of::<usize>()) as u64; // an element is a pointer
        if let Err(why) = self.take(more) {
            return self.refuse(why);
        }
        self.tables += more;
        Ok(true)
    }
}

pub fn size(bytes: u64) -> String {
    if bytes < 1 << 20 {
        return format!("{} KiB", bytes.div_ceil(1 << 10));
    }
    let m = bytes as f64 / (1 << 20) as f64;
    if m.fract() == 0.0 { format!("{m} MiB") } else { format!("{m:.1} MiB") }
}

#[cfg(test)]
mod tests {
    use super::*;

    const MIB: usize = 1 << 20;

    #[test]
    fn one_call_and_all_calls_are_bounded() {
        let total = Arc::new(Total::new(10 * MIB as u64));
        let project = Arc::new(Project::new(100, 1, 10 * MIB as u64, 0));
        let stats = Arc::new(Stats::default());
        let mut a = Limits::new(8 * MIB as u64, 10, project.clone(), total.clone(), Weak::new(), stats.clone());
        assert!(a.memory_growing(0, 6 * MIB, None).unwrap());
        assert!(!a.memory_growing(6 * MIB, 9 * MIB, None).unwrap());
        assert!(stats.refused.lock().unwrap().as_ref().unwrap().contains("limits.memoryMb"));
        assert!(!a.memory_growing(0, 3 * MIB, None).unwrap(), "a second memory counts too");
        assert_eq!(stats.peak.load(Ordering::Relaxed), 6 * MIB as u64);

        let other = Arc::new(Stats::default());
        let theirs = Arc::new(Project::new(100, 1, 10 * MIB as u64, 0));
        let mut b = Limits::new(8 * MIB as u64, 10, theirs.clone(), total.clone(), Weak::new(), other.clone());
        assert!(!b.memory_growing(0, 5 * MIB, None).unwrap());
        assert!(other.refused.lock().unwrap().as_ref().unwrap().contains("maxMemoryTotal"));
        assert_eq!(theirs.memory.used.load(Ordering::Relaxed), 0, "what was refused is given back");
        drop(a);
        assert_eq!((total.used.load(Ordering::Relaxed), project.memory.used.load(Ordering::Relaxed)), (0, 0));
        assert!(b.memory_growing(0, 5 * MIB, None).unwrap());
        assert!(!b.table_growing(0, 11, None).unwrap());
        assert!(b.table_growing(0, 10, None).unwrap());
        assert_eq!(total.used.load(Ordering::Relaxed), 5 * MIB as u64 + 80, "a table is memory too");
        drop(b);
        assert_eq!(total.used.load(Ordering::Relaxed), 0);
    }

    #[test]
    fn a_project_leaves_something_to_others() {
        let total = Arc::new(Total::new(100 * MIB as u64));
        let project = Arc::new(Project::new(75, 10, 100 * MIB as u64, MIB as u64));
        assert_eq!((project.max_slots, project.memory.max, project.max_lines), (7, 75 * MIB as u64, 3072));
        let call = |project: &Arc<Project>| {
            let stats = Arc::new(Stats::default());
            (Limits::new(64 * MIB as u64, 10, project.clone(), total.clone(), Weak::new(), stats.clone()), stats)
        };
        let ((mut a, _), (mut b, why)) = (call(&project), call(&project));
        assert!(a.memory_growing(0, 60 * MIB, None).unwrap());
        assert!(!b.memory_growing(0, 20 * MIB, None).unwrap());
        assert!(why.refused.lock().unwrap().take().unwrap().contains("projectShare"));
        // What the runner holds for it counts as well, for as long as it does.
        let used = || project.memory.used.load(Ordering::Relaxed) / MIB as u64;
        assert!(b.hold(15 * MIB as u64).is_ok() && used() == 75);
        assert!(b.hold(10 * MIB as u64).is_ok() && used() == 70);
        assert!(b.hold(16 * MIB as u64).is_err() && used() == 70);
        assert!(why.refused.lock().unwrap().take().unwrap().contains("projectShare"));
        let other = Arc::new(Project::new(75, 10, 100 * MIB as u64, MIB as u64));
        assert!(call(&other).0.memory_growing(0, 30 * MIB, None).unwrap());
        drop((a, b));
        assert_eq!((total.used.load(Ordering::Relaxed), project.memory.used.load(Ordering::Relaxed)), (0, 0));
        // The smallest runner still runs one call.
        let least = Project::new(1, 1, 8, 5);
        assert_eq!((least.max_slots, least.memory.max), (1, 5));
    }
}
