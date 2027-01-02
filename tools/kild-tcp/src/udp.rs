//! What a UDP port needs beside a TCP one (kild-udp.v1): a flow for each
//! program's socket, a queue that prefers the newest datagram to the oldest,
//! and a measure of what the line carries in time. core/tcphttp/udp.go is the
//! other side and says why.

use crate::wire;
use std::collections::{HashMap, VecDeque};
use std::net::SocketAddr;
use std::sync::atomic::{AtomicU64, Ordering::Relaxed};
use std::sync::{Arc, Mutex, MutexGuard, PoisonError};
use std::time::Duration;
use tokio::net::UdpSocket;
use tokio::sync::Notify;
use tokio::time::Instant;

/// The longest UDP payload there is (RFC 9298 §5).
pub const MAX_DATAGRAM: usize = 65_527;

/// What one in the queue takes beside its bytes, so that a flood of empty ones is bounded too.
const COST: usize = 64;

/// How many bytes may be on their way unproven at least, and before the line was measured.
const LEAST_WINDOW: u64 = 16 << 10;
const FIRST_WINDOW: u64 = 256 << 10;

/// When every round trip took too long for this time, the line itself has become longer.
const LONGER_AFTER: Duration = Duration::from_secs(3);

pub fn held<T>(m: &Mutex<T>) -> MutexGuard<'_, T> {
    m.lock().unwrap_or_else(PoisonError::into_inner)
}

#[derive(Default)]
struct Queue {
    /// The messages, oldest first, and when each came.
    list: VecDeque<(Vec<u8>, Instant)>,
    size: usize,
    /// The flow is over: what comes now needs another one.
    over: bool,
}

impl Queue {
    fn pop(&mut self) -> Option<(Vec<u8>, Instant)> {
        let d = self.list.pop_front()?;
        self.size -= d.0.len() + COST;
        Some(d)
    }
}

/// The datagrams of one program's socket, and the way back to it. It outlives
/// its connection to Kild: when that breaks, another one goes on with it.
pub struct Flow {
    /// The program, and the local socket it sent to: answers leave through the same.
    pub from: SocketAddr,
    pub socket: Arc<UdpSocket>,
    queue: Mutex<Queue>,
    room: usize,
    /// Something is in the queue.
    pub more: Notify,
    /// It has to make room for another one.
    pub leave: Notify,
    born: Instant,
    /// The last datagram either way, in milliseconds since `born`.
    last: AtomicU64,
    /// Datagrams left out, of every flow of the tunnel.
    dropped: Arc<AtomicU64>,
}

impl Flow {
    pub fn new(from: SocketAddr, socket: Arc<UdpSocket>, room: usize, dropped: Arc<AtomicU64>) -> Flow {
        Flow { from, socket, queue: Mutex::default(), room, more: Notify::new(), leave: Notify::new(), born: Instant::now(), last: AtomicU64::new(0), dropped }
    }

    pub fn moved(&self) {
        self.last.store(self.born.elapsed().as_millis() as u64, Relaxed);
    }

    /// How long nothing went either way.
    pub fn quiet(&self) -> Duration {
        self.born.elapsed().saturating_sub(Duration::from_millis(self.last.load(Relaxed)))
    }

    /// Takes a message for the service. Err gives it back: the flow is over.
    pub fn put(&self, m: Vec<u8>) -> Result<(), Vec<u8>> {
        let mut q = held(&self.queue);
        if q.over {
            return Err(m);
        }
        self.moved();
        q.size += m.len() + COST;
        q.list.push_back((m, Instant::now()));
        while q.size > self.room && q.list.len() > 1 {
            q.pop();
            self.dropped.fetch_add(1, Relaxed);
        }
        drop(q);
        self.more.notify_one();
        Ok(())
    }

    /// The oldest message that waited no longer than `late`.
    pub fn take(&self, late: Duration) -> Option<Vec<u8>> {
        let mut q = held(&self.queue);
        while let Some((m, at)) = q.pop() {
            if at.elapsed() <= late {
                return Some(m);
            }
            self.dropped.fetch_add(1, Relaxed);
        }
        None
    }

    /// A connection is there now: what waited for it up to `late` starts to wait anew, for the line.
    pub fn freshen(&self, late: Duration) {
        let mut q = held(&self.queue);
        while q.list.front().is_some_and(|(_, at)| at.elapsed() > late) {
            q.pop();
            self.dropped.fetch_add(1, Relaxed);
        }
        let now = Instant::now();
        q.list.iter_mut().for_each(|(_, at)| *at = now);
    }

    /// Ends it, unless something is waiting. True: it is over.
    pub fn finish(&self) -> bool {
        let mut q = held(&self.queue);
        q.over |= q.list.is_empty();
        q.over
    }

    /// Ends it, whatever waits: that is lost.
    pub fn end(&self) {
        let mut q = held(&self.queue);
        self.dropped.fetch_add(q.list.len() as u64, Relaxed);
        *q = Queue { over: true, ..Queue::default() };
    }

    pub fn over(&self) -> bool {
        held(&self.queue).over
    }

    pub fn lost_one(&self) {
        self.dropped.fetch_add(1, Relaxed);
    }
}

/// The flows of a tunnel by the program's address.
#[derive(Default)]
pub struct Flows(Mutex<HashMap<SocketAddr, Arc<Flow>>>);

impl Flows {
    pub fn get(&self, from: &SocketAddr) -> Option<Arc<Flow>> {
        held(&self.0).get(from).cloned()
    }

    pub fn add(&self, f: Arc<Flow>) {
        held(&self.0).insert(f.from, f);
    }

    /// Forgets those that are over.
    pub fn sweep(&self) {
        held(&self.0).retain(|_, f| !f.over());
    }

    /// Tells the one that was quiet the longest to make room, if it was so for
    /// `least`: most are a question that was answered long ago. False: there is none.
    pub fn spare(&self, least: Duration) -> bool {
        let all = held(&self.0);
        let Some(f) = all.values().filter(|f| !f.over() && f.quiet() >= least).max_by_key(|f| f.quiet()) else { return false };
        f.end();
        f.leave.notify_one();
        true
    }
}

/// Says whether the line can take more now. A pong proves that everything
/// before its ping arrived, so it also measures what waits in the buffers of
/// proxies and systems on the way. At most one ping is unanswered.
pub struct Pace {
    late: Duration,
    sent: u64,
    /// Of them, known to have arrived.
    proven: u64,
    /// `sent` when the last ping went out.
    mark: u64,
    asked: Option<Instant>,
    waiting: bool,
    /// The shortest round trip; None: no pong yet, so nothing is held back.
    low: Option<Duration>,
    window: u64,
    /// When the first of the round trips that took too long in a row ended, and the shortest of them.
    slow: Option<(Instant, Duration)>,
    /// The window held something back.
    full: bool,
}

impl Pace {
    pub fn new(late: Duration) -> Pace {
        Pace { late, sent: 0, proven: 0, mark: 0, asked: None, waiting: false, low: None, window: FIRST_WINDOW, slow: None, full: false }
    }

    pub fn ready(&mut self, now: Instant) -> bool {
        let way = self.sent - self.proven;
        let Some(low) = self.low else { return true };
        if way == 0 {
            return true;
        }
        if self.silent(now) > low + self.late {
            return false;
        }
        self.full |= way >= self.window;
        way < self.window
    }

    pub fn wrote(&mut self, n: usize) {
        self.sent += n as u64;
    }

    /// `ask` for what was written: at once at the start and when the line is held, else now and then.
    pub fn prove(&mut self, now: Instant, ready: bool) -> bool {
        (self.asked.is_none() || self.sent != self.mark) && self.ask(now, if ready { self.late / 8 } else { Duration::ZERO })
    }

    /// Takes the turn for a ping, when none is unanswered and the last one was at least `every` ago.
    pub fn ask(&mut self, now: Instant, every: Duration) -> bool {
        if self.waiting || self.asked.is_some_and(|a| now - a < every) {
            return false;
        }
        (self.waiting, self.asked, self.mark) = (true, Some(now), self.sent);
        true
    }

    pub fn pong(&mut self, now: Instant) {
        let Some(asked) = self.asked.filter(|_| self.waiting) else { return };
        let took = (now - asked).max(Duration::from_micros(1));
        let mut low = self.low.map_or(took, |l| l.min(took));
        self.slow = (took > low + self.late / 2).then(|| self.slow.map_or((now, took), |(since, least)| (since, least.min(took))));
        if let Some((since, least)) = self.slow
            && now - since >= LONGER_AFTER
        {
            (low, self.slow) = (least, None);
        }
        let may = low + self.late / 2;
        if took > may {
            // What was on its way took too long: only as much as arrives in time.
            self.window = (((self.mark - self.proven) as f64 * may.as_secs_f64() / took.as_secs_f64()) as u64).max(LEAST_WINDOW);
        } else if self.full {
            self.window = (self.window * 2).min(1 << 30);
        }
        (self.low, self.full, self.waiting, self.proven) = (Some(low), false, false, self.mark);
    }

    /// How long a ping has been unanswered.
    pub fn silent(&self, now: Instant) -> Duration {
        self.asked.filter(|_| self.waiting).map_or(Duration::ZERO, |a| now - a)
    }
}

/// Waits for a datagram and makes it a message.
pub async fn receive(socket: &UdpSocket, buf: &mut [u8]) -> std::io::Result<(Vec<u8>, SocketAddr)> {
    let (n, from) = socket.recv_from(buf).await?;
    let mut m = Vec::with_capacity(1 + n);
    m.push(wire::DATA);
    m.extend_from_slice(&buf[..n]);
    Ok((m, from))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn a_flow_that_makes_room_stays_over() {
        let socket = Arc::new(UdpSocket::bind("127.0.0.1:0").await.unwrap());
        let (from, dropped) = (socket.local_addr().unwrap(), Arc::new(AtomicU64::new(0)));
        let (flows, f) = (Flows::default(), Arc::new(Flow::new(from, socket, 1 << 20, dropped.clone())));
        flows.add(f.clone());
        f.put(vec![wire::DATA, 1]).unwrap();
        assert!(!f.finish(), "a datagram waits");
        assert!(flows.spare(Duration::ZERO));
        // Its connection may end by itself at the same moment.
        assert!(f.finish() && f.put(vec![wire::DATA]).is_err(), "it took another datagram, which nobody carries");
        assert_eq!(dropped.load(Relaxed), 1, "what waited is lost");
        assert!(!flows.spare(Duration::ZERO), "one flow made room twice");
    }

    /// TestPaceFindsALongerLine in core/tcphttp drives the same rules over a whole line.
    #[tokio::test]
    async fn only_a_lasting_delay_is_a_longer_line() {
        let (mut p, mut now) = (Pace::new(Duration::from_millis(200)), Instant::now());
        // Sends what it may, up to 64 KiB, and says how much that was. The pong comes after `ms`.
        let mut trip = |ms| {
            let mut n = 0;
            while p.ready(now) && n < 64 {
                p.wrote(1 << 10);
                n += 1;
            }
            assert!(p.ask(now, Duration::ZERO));
            now += Duration::from_millis(ms);
            p.pong(now);
            n
        };
        trip(40);
        assert_eq!(trip(40), 64);
        let late: Vec<_> = (0..6).map(|_| trip(400)).collect(); // 2.4 seconds
        assert_eq!(late[5], 16, "the other direction may be full: {late:?}");
        let longer: Vec<_> = (0..8).map(|_| trip(400)).collect();
        assert_eq!(longer[7], 64, "it stays like that, and nothing more goes: {longer:?}");
    }
}
