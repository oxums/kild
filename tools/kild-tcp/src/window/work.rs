//! Everything that takes time, beside the window's loop: open ports, signing
//! in, looking at a new address, and the files. What becomes of it comes back
//! as messages.

use crate::model::free_port;
use crate::system::{self, System};
use kild_tcp::address::Address;
use kild_tcp::net::{Info, reach};
use kild_tcp::store::{self, Config, Saved, Settings, Store};
use kild_tcp::tunnel::{self, Options, Status, Tunnel};
use kild_tcp::{Fault, signin, update};
use std::collections::HashMap;
use std::io;
use std::net::IpAddr;
use std::path::PathBuf;
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering::SeqCst};
use std::sync::mpsc::{self, Receiver, Sender};
use std::thread;
use std::time::Duration;
use tokio::runtime::Runtime;
use tokio::task::JoinHandle;

pub enum Msg {
    /// The status of some port changed: look at them.
    Look,
    /// The port of this address is closed and free again.
    Closed(String),
    /// What config.json holds after a job; one for each.
    Config(Result<Box<Config>, Fault>),
    /// An address was looked at and is on the list, under this name and port. The
    /// second port: its own, when that was taken.
    Added(Result<(String, u16, Option<u16>), Fault>),
    Code {
        address: String,
        turn: u64,
        url: String,
        code: String,
        opened: bool,
    },
    Signed {
        address: String,
        turn: u64,
        done: Result<(), Fault>,
    },
    System(System),
    Newer(String),
}

type Job = Box<dyn FnOnce(&Store) -> Result<Config, Fault> + Send>;
type Opts = (u16, IpAddr, Option<PathBuf>);

enum Slot {
    Open(Tunnel, Opts),
    /// Its port is on the way to being closed; opening it again has to wait.
    Closing,
}

/// Puts messages in the window's queue and wakes its loop.
#[derive(Clone)]
struct Post {
    tx: Sender<Msg>,
    wake: fn(),
    /// Whether a Look is in the queue already: a busy pool of connections
    /// must not fill it.
    look: Arc<AtomicBool>,
}

impl Post {
    fn send(&self, m: Msg) {
        if self.tx.send(m).is_ok() {
            (self.wake)();
        }
    }

    fn look(&self) {
        if !self.look.swap(true, SeqCst) {
            self.send(Msg::Look);
        }
    }
}

pub struct Work {
    rt: Runtime,
    pub store: Store,
    post: Post,
    news: Receiver<Msg>,
    jobs: Option<Sender<Job>>,
    writer: Option<thread::JoinHandle<()>>,
    slots: HashMap<String, Slot>,
    signing: HashMap<String, (u64, JoinHandle<()>)>,
    turn: u64,
    adding: Option<JoinHandle<()>>,
}

fn bug(e: &dyn std::fmt::Display) -> Fault {
    Fault::new("kild-tcp could not start that", format!("{e}."), "Report this as a bug in kild-tcp.")
}

impl Work {
    /// `wake` is called from other threads after each message.
    pub fn new(store: Store, wake: fn()) -> io::Result<Work> {
        let rt = tokio::runtime::Builder::new_multi_thread().worker_threads(2).enable_all().build()?;
        let (tx, news) = mpsc::channel();
        let post = Post { tx, wake, look: Arc::default() };
        // One thread for the files, so what was asked first is written first.
        let (jobs, todo) = mpsc::channel::<Job>();
        let (s, p) = (store.clone(), post.clone());
        let writer = thread::Builder::new().name("files".into()).spawn(move || {
            for job in todo {
                p.send(Msg::Config(job(&s).map(Box::new)));
            }
        })?;
        Ok(Work { rt, store, post, news, jobs: Some(jobs), writer: Some(writer), slots: HashMap::new(), signing: HashMap::new(), turn: 0, adding: None })
    }

    pub fn next(&self) -> Option<Msg> {
        let m = self.news.try_recv().ok()?;
        if matches!(m, Msg::Look) {
            self.post.look.store(false, SeqCst);
        }
        Some(m)
    }

    // ---- files ----

    /// Does something with the files; exactly one Msg::Config answers.
    pub fn file(&self, job: impl FnOnce(&Store) -> Result<Config, Fault> + Send + 'static) {
        if let Some(jobs) = &self.jobs {
            let _ = jobs.send(Box::new(job));
        }
    }

    pub fn save(&self, change: impl FnOnce(&mut Config) -> Result<(), Fault> + Send + 'static) {
        self.file(|s| {
            s.update(|c| {
                change(c)?;
                Ok(c.clone())
            })
        });
    }

    // ---- ports ----

    /// Opens or closes the port of an address, as it should be. One whose
    /// port or address changed is opened anew.
    pub fn want(&mut self, key: &str, s: &Saved, address: Option<&Address>, settings: &Settings) {
        let opts: Opts = (s.port, s.bind, s.ca.clone());
        match (self.slots.get(key), address) {
            (None, Some(a)) => {
                let (store, from) = (self.store.clone(), a.clone());
                let options = Options {
                    address: a.clone(),
                    port: s.port,
                    udp: s.udp,
                    bind: s.bind,
                    ca: s.ca.clone(),
                    settings: settings.clone(),
                    token: Arc::new(move || store.saved_token(&from)),
                };
                let t = Tunnel::start(self.rt.handle(), options);
                let (mut status, post) = (t.subscribe(), self.post.clone());
                self.rt.spawn(async move {
                    while status.changed().await.is_ok() {
                        status.borrow_and_update();
                        post.look();
                    }
                });
                self.slots.insert(key.to_owned(), Slot::Open(t, opts));
                self.post.look();
            }
            (Some(Slot::Open(_, has)), a) if a.is_none() || *has != opts => self.close(key),
            _ => {} // as it should be, or closing: Msg::Closed asks again
        }
    }

    /// Closes the port of an address, also one that failed.
    pub fn close(&mut self, key: &str) {
        if let Some(Slot::Open(t, _)) = self.slots.get_mut(key).map(|s| std::mem::replace(s, Slot::Closing)) {
            let (key, post) = (key.to_owned(), self.post.clone());
            self.rt.spawn(async move {
                t.stop().await;
                post.send(Msg::Closed(key));
            });
        }
    }

    /// To be called when Msg::Closed arrives, before `want`.
    pub fn closed(&mut self, key: &str) {
        if matches!(self.slots.get(key), Some(Slot::Closing)) {
            self.slots.remove(key);
        }
    }

    /// Its status, its traffic and the datagrams it dropped.
    pub fn status(&self, key: &str) -> Option<(Status, (u64, u64), u64)> {
        match self.slots.get(key) {
            Some(Slot::Open(t, _)) => Some((t.status(), t.traffic(), t.dropped())),
            _ => None,
        }
    }

    pub fn recheck(&self, key: &str) {
        if let Some(Slot::Open(t, _)) = self.slots.get(key) {
            t.recheck();
        }
    }

    /// What keeps a port from being opened now.
    pub fn problem(&self, address: &Address, of: &Saved, port: u16) -> Option<Fault> {
        let _in = self.rt.enter();
        tunnel::port_problem(address, of.bind, port, of.udp)
    }

    // ---- signing in ----

    /// Starts a sign-in and returns its turn; an older one ends.
    pub fn sign_in(&mut self, address: Address, ca: Option<PathBuf>, settings: Settings) -> u64 {
        let key = address.to_string();
        self.cancel_sign_in(&key);
        self.turn += 1;
        let (turn, post, store, name) = (self.turn, self.post.clone(), self.store.clone(), key.clone());
        let task = self.rt.spawn(async move {
            let done = async {
                let (net, info) = reach(&address, ca.as_deref(), &settings).await?;
                if !info.sign_in {
                    return Ok(()); // public by now
                }
                let show = |p: &signin::Prompt| {
                    let opened = signin::open_browser(&p.url);
                    post.send(Msg::Code { address: name.clone(), turn, url: p.url.clone(), code: p.code.clone(), opened });
                };
                let session = signin::sign_in(&net, &info, show).await?;
                store.keep_session(&net.address, session).map(|_| ())
            }
            .await;
            post.send(Msg::Signed { address: name, turn, done });
        });
        self.signing.insert(key, (turn, task));
        turn
    }

    pub fn cancel_sign_in(&mut self, key: &str) {
        if let Some((_, task)) = self.signing.remove(key) {
            task.abort();
        }
    }

    /// Whether a message is from the sign-in that runs, not from one that was
    /// cancelled while it was on its way.
    pub fn signing(&self, key: &str, turn: u64) -> bool {
        self.signing.get(key).is_some_and(|(t, _)| *t == turn)
    }

    // ---- adding ----

    /// Asks an address for its name and port and puts it on the list, switched on.
    pub fn add(&mut self, address: Address, settings: Settings) {
        let (post, store) = (self.post.clone(), self.store.clone());
        self.adding = Some(self.rt.spawn(async move {
            let done = async {
                let (net, info) = reach(&address, None, &settings).await?;
                tokio::task::spawn_blocking(move || save_new(&store, &net.address, &info)).await.unwrap_or_else(|e| Err(bug(&e)))
            };
            let done = done.await;
            post.send(Msg::Added(done));
        }));
    }

    pub fn cancel_add(&mut self) {
        if let Some(task) = self.adding.take() {
            task.abort();
        }
    }

    // ---- the rest ----

    pub fn look_at_system(&self) {
        let post = self.post.clone();
        self.rt.spawn_blocking(move || post.send(Msg::System(system::look())));
    }

    /// Looks for a newer version now and once a day.
    pub fn watch_for_updates(&self, settings: Settings) {
        let (post, store) = (self.post.clone(), self.store.clone());
        self.rt.spawn(async move {
            loop {
                if let Some(v) = update::check(&store, &settings).await {
                    post.send(Msg::Newer(v));
                }
                tokio::time::sleep(Duration::from_secs(86_400)).await;
            }
        });
    }

    /// Closes every port, and waits until what was changed is on disk.
    /// Nothing of this works afterwards.
    pub fn end(&mut self) {
        self.cancel_add();
        for (_, (_, task)) in self.signing.drain() {
            task.abort();
        }
        let open: Vec<Tunnel> = self.slots.drain().filter_map(|(_, s)| if let Slot::Open(t, _) = s { Some(t) } else { None }).collect();
        self.rt.block_on(async {
            let mut all = tokio::task::JoinSet::new();
            for t in open {
                all.spawn(t.stop());
            }
            // Each says goodbye to Kild, for a second at most.
            let _ = tokio::time::timeout(Duration::from_secs(2), all.join_all()).await;
        });
        self.jobs = None;
        if let Some(w) = self.writer.take() {
            let _ = w.join();
        }
    }
}

/// Puts an address on the list with its own port, or the next one that is free. It is written down
/// only if the window remembers.
fn save_new(store: &Store, address: &Address, info: &Info) -> Result<(String, u16, Option<u16>), Fault> {
    let (own, udp) = (info.port, info.udp);
    store.update(|c| {
        // The command may have saved it meanwhile: then its choices stay.
        if let Some(s) = c.addresses.iter_mut().find(|s| s.address == address.to_string()) {
            s.on = true;
            return Ok((s.name.clone(), s.port, None));
        }
        let bind = store::localhost();
        let port = free_port(c, bind, udp, own, &|p| tunnel::port_problem(address, bind, p, udp)).unwrap_or(own);
        let brief = !c.remembers();
        let s = c.add(Saved {
            address: address.to_string(),
            name: info.name.clone(),
            port,
            udp,
            bind,
            ca: None,
            on: true,
            asked: false,
            brief,
            rest: Default::default(),
        })?;
        Ok((s.name.clone(), port, (port != own).then_some(own)))
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::model::tests::saved;
    use kild_tcp::tunnel::State;
    use std::io::{Read, Write};
    use std::net::TcpListener;
    use std::sync::atomic::AtomicU32;
    use std::time::Instant;

    struct Temp(PathBuf);
    impl Temp {
        fn new() -> Temp {
            static N: AtomicU32 = AtomicU32::new(0);
            Temp(std::env::temp_dir().join(format!("kild-tcp-window-test-{}-{}", std::process::id(), N.fetch_add(1, SeqCst))))
        }
    }
    impl Drop for Temp {
        fn drop(&mut self) {
            let _ = std::fs::remove_dir_all(&self.0);
        }
    }

    /// The first message that `f` takes.
    fn wait<T>(w: &Work, mut f: impl FnMut(Msg) -> Option<T>) -> T {
        let end = Instant::now() + Duration::from_secs(20);
        loop {
            match w.next() {
                Some(m) => {
                    if let Some(t) = f(m) {
                        return t;
                    }
                }
                None => {
                    assert!(Instant::now() < end, "nothing came");
                    thread::sleep(Duration::from_millis(5));
                }
            }
        }
    }

    /// A Kild that answers what an address is, on every connection.
    fn kild(own: u16) -> String {
        let l = TcpListener::bind("127.0.0.1:0").unwrap();
        let at = format!("http://{}", l.local_addr().unwrap());
        thread::spawn(move || {
            for c in l.incoming().flatten() {
                let mut c = c;
                let _ = c.read(&mut [0; 4096]);
                let body = format!(r#"{{"protocol":"kild-tcp.v1","id":"pg-1","name":"main db","port":{own},"signIn":false}}"#);
                let _ = write!(c, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}", body.len());
            }
        });
        at
    }

    fn free() -> u16 {
        TcpListener::bind("127.0.0.1:0").unwrap().local_addr().unwrap().port()
    }

    #[test]
    fn adding_takes_a_free_port() {
        let t = Temp::new();
        let mut w = Work::new(Store::at(&t.0), || {}).unwrap();
        let taken = TcpListener::bind("127.0.0.1:0").unwrap();
        let own = taken.local_addr().unwrap().port();
        let a = Address::parse(&(kild(own) + "/tcp/pg-1")).unwrap();
        w.add(a.clone(), Settings::default());
        let (name, port, was) = wait(&w, |m| if let Msg::Added(r) = m { Some(r.unwrap()) } else { None });
        assert_eq!((name.as_str(), was), ("main db", Some(own)));
        assert_ne!(port, own);
        let s = &w.store.load().unwrap().addresses[0];
        assert!(s.on && s.port == port && s.address == a.to_string());
        assert!(!w.store.config_path().exists(), "nobody asked to remember it");
        // Added again, it keeps what it has.
        w.store
            .update(|c| {
                (c.addresses[0].port, c.addresses[0].on) = (7, false);
                Ok(())
            })
            .unwrap();
        w.add(a, Settings::default());
        assert_eq!(wait(&w, |m| if let Msg::Added(r) = m { Some(r.unwrap()) } else { None }), ("main db".into(), 7, None));
        let c = w.store.load().unwrap();
        assert!(c.addresses.len() == 1 && c.addresses[0].on);
        w.end();
    }

    #[test]
    fn an_address_that_is_none_is_not_saved() {
        let t = Temp::new();
        let mut w = Work::new(Store::at(&t.0), || {}).unwrap();
        let quick = Settings { connect_timeout: 1, request_timeout: 1, ..Settings::default() };
        w.add(Address::parse(&format!("http://127.0.0.1:{}/tcp/a", free())).unwrap(), quick);
        assert!(wait(&w, |m| if let Msg::Added(r) = m { Some(r) } else { None }).is_err());
        assert!(w.store.load().unwrap().addresses.is_empty());
        w.end();
    }

    #[test]
    fn a_port_opens_moves_and_closes() {
        let t = Temp::new();
        let mut w = Work::new(Store::at(&t.0), || {}).unwrap();
        let a = Address::parse(&(kild(1) + "/tcp/pg-1")).unwrap();
        let key = a.to_string();
        let mut s = saved(&key, "a", free());
        let settings = Settings::default();
        let listening =
            |w: &Work, port: u16| wait(w, |_| w.status(&key).filter(|(s, _)| s.state == State::Listening && s.local.is_some_and(|l| l.port() == port)));
        w.want(&key, &s, Some(&a), &settings);
        listening(&w, s.port);
        assert!(w.problem(&a, s.bind, s.port).is_some(), "it has the port now");
        w.want(&key, &s, Some(&a), &settings); // nothing changed: nothing happens
        assert!(w.status(&key).is_some());

        // Another port: the first is closed before the second opens.
        let before = s.port;
        s.port = free();
        w.want(&key, &s, Some(&a), &settings);
        assert!(w.status(&key).is_none());
        w.want(&key, &s, Some(&a), &settings); // impatient clicks change nothing
        assert_eq!(wait(&w, |m| if let Msg::Closed(k) = m { Some(k) } else { None }), key);
        w.closed(&key);
        w.want(&key, &s, Some(&a), &settings);
        listening(&w, s.port);
        assert_eq!(w.problem(&a, s.bind, before), None);

        w.want(&key, &s, None, &settings);
        wait(&w, |m| if let Msg::Closed(_) = m { Some(()) } else { None });
        w.closed(&key);
        assert!(w.status(&key).is_none() && w.problem(&a, s.bind, s.port).is_none());
        w.end();
    }

    #[test]
    fn what_was_asked_is_written_before_the_end() {
        let t = Temp::new();
        let mut w = Work::new(Store::at(&t.0), || {}).unwrap();
        for i in 0..20 {
            w.save(move |c| {
                c.window.insert("width".into(), i.into());
                Ok(())
            });
        }
        let store = w.store.clone();
        w.end();
        assert_eq!(store.load().unwrap().window["width"], 19);
    }

    #[test]
    fn a_cancelled_sign_in_stays_cancelled() {
        let t = Temp::new();
        let mut w = Work::new(Store::at(&t.0), || {}).unwrap();
        let a = Address::parse(&(kild(1) + "/tcp/pg-1")).unwrap();
        let key = a.to_string();
        let first = w.sign_in(a.clone(), None, Settings::default());
        let second = w.sign_in(a, None, Settings::default());
        assert!(!w.signing(&key, first) && w.signing(&key, second));
        // It is public, so there is nothing to sign in to and no browser opens.
        wait(&w, |m| if let Msg::Signed { turn, done, .. } = m { (turn == second).then(|| done.unwrap()) } else { None });
        w.cancel_sign_in(&key);
        assert!(!w.signing(&key, second));
        w.end();
    }

    #[test]
    fn a_crowd_of_connections_rings_once() {
        let (tx, rx) = mpsc::channel();
        let p = Post { tx, wake: || {}, look: Arc::default() };
        (0..1000).for_each(|_| p.look());
        assert_eq!(rx.try_iter().count(), 1);
    }
}
