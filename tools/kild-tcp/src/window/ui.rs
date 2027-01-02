//! The window: FLTK's events in, the model changed, cards out.
//!
//! FLTK calls back at any moment, also from inside a call into it (moving the
//! focus tells both widgets at once). So its handlers only note what happened,
//! and `Shell::pump` works that off once nothing else holds the state.

use crate::model::*;
use crate::paint::{self, DARK, LIGHT, Now, Palette, Touch, color};
use crate::system::System;
use crate::view::{self, Block, Card, CardId, HEAD, Op, Pen, Rect};
use crate::work::{Msg, Work};
use fltk::app::{self, MouseButton, TimeoutHandle};
use fltk::enums::{CallbackTrigger, Cursor, Event, FrameType, Key, Shortcut};
use fltk::input::Input;
use fltk::menu::{MenuButton, MenuFlag};
use fltk::prelude::*;
use fltk::widget::Widget;
use fltk::window::DoubleWindow;
use kild_tcp::address::Address;
use kild_tcp::store::{Config, Saved, Settings};
use kild_tcp::tunnel::State;
use kild_tcp::{Fault, signin, update};
use std::cell::{Cell, RefCell};
use std::collections::VecDeque;
use std::rc::Rc;
use std::time::{Instant, SystemTime};

const SIDE: i32 = 12;
const FRAME: f64 = 1.0 / 60.0;
/// How long "Copied" shows.
const COPIED: f64 = 1.2;
/// A request that takes less shows no spinner (CLAUDE.md, loading indicators).
const PATIENCE: f64 = 0.3;

/// Something to click: which row it is on, none for the window's own, and
/// what it does.
type Spot = (Option<u32>, Act);

enum Ev {
    /// The window got the focus.
    Front,
    Close,
    /// The window's size, or what is typed at the top.
    Changed,
    Pasted(String),
    Do(Spot),
    /// Enter, Escape or leaving the field in a row.
    EditDone,
    EditCancel,
    EditLeft,
    ToList,
}

struct Wanted {
    x: i32,
    y: i32,
    row: Option<u32>,
    items: Vec<(String, Act, Option<&'static str>, bool)>,
}

struct Ui {
    work: Work,
    settings: Settings,
    prefs: Prefs,
    system: System,
    palette: Palette,
    rows: Vec<Row>,
    next: u32,
    /// Jobs with the files that have not answered. What the file held in
    /// between must not undo what was clicked since.
    jobs: usize,
    /// When config.json was last seen changed.
    stamp: Option<SystemTime>,

    adding: Option<(Address, f64)>,
    queue: VecDeque<Address>,
    add_fault: Option<Fault>,
    notice: Option<Fault>,
    hint: Option<String>,
    clip: Option<Address>,
    /// Added a moment ago: shown as soon as its row is there.
    show: Option<String>,
    /// Signed out, once the file says so.
    signed_out: Vec<String>,
    newer: Option<String>,
    closing: bool,
    /// Whether what is opened here is written down, and whether it asks before that ends.
    remember: bool,
    forgetting: bool,

    cards: Vec<Card>,
    head: Block,
    scroll: Spring,
    glows: Vec<(Spot, Spring)>,
    hover: Option<Spot>,
    pressed: Option<Spot>,
    focus: Option<Spot>,
    /// The keyboard was used last, so the focus shows.
    keys: bool,
    /// Where on the scroll bar the mouse holds it.
    drag: Option<i32>,
    copied: Option<(Spot, f64)>,

    start: Instant,
    last: f64,
    sampled: f64,
    asked_system: f64,
    timer: TimeoutHandle,
    due: Option<f64>,
    dirty: bool,
    first: bool,
    /// The field in a row was just opened.
    fresh_edit: bool,
    /// The next paste is only a look at the clipboard.
    probe: bool,
    wanted: Option<Wanted>,

    window: DoubleWindow,
    canvas: Widget,
    field: Input,
    edit: Input,
}

pub struct Shell {
    ui: RefCell<Ui>,
    events: RefCell<VecDeque<Ev>>,
    menu: MenuButton,
}

/// Builds the window and runs it until it is quit.
pub fn run(work: Work, config: Result<Config, Fault>) {
    paint::fonts();
    let (config, fault) = match config {
        Ok(c) => (c, None),
        Err(f) => (Config::default(), Some(f)),
    };
    let prefs = Prefs::read(&config.window);
    let mut window = DoubleWindow::default().with_size(prefs.width, prefs.height).with_label("Kild TCP");
    window.set_xclass("kild-tcp-window");
    let canvas = Widget::new(0, 0, prefs.width, prefs.height, None);
    let mut field = Input::new(20, 16, 200, 22, None);
    let mut edit = Input::new(20, 60, 60, 18, None);
    let mut menu = MenuButton::new(0, 0, 0, 0, None);
    for i in [&mut field, &mut edit] {
        i.set_frame(FrameType::FlatBox);
        i.set_text_font(paint::TEXT);
        i.set_text_size(13);
    }
    edit.hide();
    menu.set_frame(FrameType::FlatBox);
    menu.set_text_size(13);
    menu.clear_visible_focus();
    menu.set_trigger(CallbackTrigger::ReleaseAlways);
    window.end();
    window.resizable(&canvas);
    window.size_range(MIN_SIZE.0, MIN_SIZE.1, 0, 0);
    if let Ok(icon) = fltk::image::PngImage::from_data(include_bytes!("../../assets/icon.png")) {
        window.set_icon(Some(icon));
    }

    let timer = Rc::new(RefCell::new(std::rc::Weak::<Shell>::new()));
    let ticker = timer.clone();
    let handle = app::add_timeout3(3600.0, move |_| {
        if let Some(shell) = ticker.borrow().upgrade() {
            if let Ok(mut ui) = shell.ui.try_borrow_mut() {
                ui.due = None;
                ui.tick();
            }
            shell.pump();
        }
    });
    app::remove_timeout3(handle);

    let ui = Ui {
        work,
        settings: config.settings.clone(),
        prefs,
        system: System::default(),
        palette: DARK,
        rows: Vec::new(),
        next: 0,
        jobs: 0,
        stamp: None,
        adding: None,
        queue: VecDeque::new(),
        add_fault: None,
        notice: None,
        hint: None,
        clip: None,
        show: None,
        signed_out: Vec::new(),
        newer: None,
        closing: false,
        remember: false,
        forgetting: false,
        cards: Vec::new(),
        head: Block::default(),
        scroll: Spring::at(0.0, SCROLL),
        glows: Vec::new(),
        hover: None,
        pressed: None,
        focus: None,
        keys: false,
        drag: None,
        copied: None,
        start: Instant::now(),
        last: 0.0,
        sampled: 0.0,
        asked_system: -60.0,
        timer: handle,
        due: None,
        dirty: true,
        first: true,
        fresh_edit: false,
        probe: false,
        wanted: None,
        window: window.clone(),
        canvas: canvas.clone(),
        field: field.clone(),
        edit: edit.clone(),
    };
    let shell = Rc::new(Shell { ui: RefCell::new(ui), events: RefCell::default(), menu });
    *timer.borrow_mut() = Rc::downgrade(&shell);
    connect(&shell, window.clone(), canvas, field, edit);

    {
        let mut ui = shell.ui.borrow_mut();
        // Known before the first picture, or it would flash in the wrong colours.
        ui.system = crate::system::look();
        ui.asked_system = ui.now();
        ui.stamp = ui.file_time();
        ui.notice = fault;
        ui.adopt(config);
        ui.dress();
        ui.work.watch_for_updates(ui.settings.clone());
    }
    window.show();
    shell.pump();
    while app::wait() {
        shell.pump();
    }
    shell.ui.borrow_mut().work.end();
}

fn connect(shell: &Rc<Shell>, mut window: DoubleWindow, mut canvas: Widget, mut field: Input, mut edit: Input) {
    let s = shell.clone();
    window.set_callback(move |_| {
        // Escape comes here as well; it closes nothing.
        if app::event() == Event::Close {
            s.post(Ev::Close);
        }
    });
    let s = shell.clone();
    window.handle(move |_, ev| match ev {
        Event::Focus => {
            s.post(Ev::Front);
            false
        }
        Event::Resize => {
            s.post(Ev::Changed);
            false
        }
        Event::Shortcut => s.with(Ui::shortcut).unwrap_or(false),
        _ => false,
    });

    let s = shell.clone();
    canvas.draw(move |_| {
        if let Ok(ui) = s.ui.try_borrow() {
            ui.draw();
        }
    });
    let s = shell.clone();
    canvas.handle(move |_, ev| match ev {
        Event::Focus => {
            s.with(Ui::entered);
            true
        }
        Event::Unfocus => {
            s.with(|ui| ui.redraw());
            true
        }
        Event::KeyDown => s.with(Ui::key).unwrap_or(false),
        Event::Push | Event::Drag | Event::Released | Event::Enter | Event::Move | Event::Leave | Event::MouseWheel => {
            s.with(|ui| ui.mouse(ev));
            true
        }
        Event::DndEnter | Event::DndDrag | Event::DndLeave => true,
        Event::DndRelease => {
            s.with(|ui| ui.probe = false);
            true
        }
        Event::Paste => {
            s.post(Ev::Pasted(app::event_text()));
            true
        }
        _ => false,
    });

    let s = shell.clone();
    field.draw(move |f| {
        let Ok(ui) = s.ui.try_borrow() else { return };
        if f.value().is_empty() {
            fltk::draw::set_font(paint::TEXT, 13);
            let (text, ink) = ui.placeholder();
            fltk::draw::set_draw_color(color(ink));
            fltk::draw::push_clip(f.x(), f.y(), f.w(), f.h());
            let y = f.y() + (f.h() + fltk::draw::height()) / 2 - fltk::draw::descent();
            fltk::draw::draw_text_n(&text, f.x() + 5, y);
            fltk::draw::pop_clip();
        }
    });
    let s = shell.clone();
    field.super_handle_first(false);
    field.set_trigger(CallbackTrigger::Changed);
    let typed = shell.clone();
    field.set_callback(move |_| typed.post(Ev::Changed));
    field.handle(move |f, ev| {
        if ev != Event::KeyDown {
            return false;
        }
        match app::event_key() {
            Key::Enter | Key::KPEnter => s.post(Ev::Do((None, Act::Add))),
            Key::Escape if !f.value().is_empty() => f.set_value(""),
            Key::Escape | Key::Down => s.post(Ev::ToList),
            _ => return false,
        }
        true
    });
    let s = shell.clone();
    edit.super_handle_first(false);
    edit.handle(move |_, ev| {
        match (ev, app::event_key()) {
            (Event::KeyDown, Key::Enter | Key::KPEnter) => s.post(Ev::EditDone),
            (Event::KeyDown, Key::Escape) => s.post(Ev::EditCancel),
            (Event::Unfocus, _) => {
                s.post(Ev::EditLeft);
                return false;
            }
            _ => return false,
        }
        true
    });
}

impl Shell {
    /// Changes the state now, if nothing else does, and works off the rest.
    fn with<R>(&self, f: impl FnOnce(&mut Ui) -> R) -> Option<R> {
        let r = self.ui.try_borrow_mut().ok().map(|mut ui| f(&mut ui));
        self.pump();
        r
    }

    fn post(&self, e: Ev) {
        self.events.borrow_mut().push_back(e);
        self.pump();
    }

    fn pump(&self) {
        loop {
            let wanted = {
                let Ok(mut ui) = self.ui.try_borrow_mut() else { return };
                loop {
                    let Some(e) = self.events.borrow_mut().pop_front() else { break };
                    ui.event(e);
                }
                while let Some(m) = ui.work.next() {
                    ui.message(m);
                }
                ui.refresh();
                ui.wanted.take()
            };
            match wanted {
                Some(w) => {
                    let row = w.row;
                    if let Some(act) = self.popup(w) {
                        self.events.borrow_mut().push_back(Ev::Do((row, act)));
                    }
                }
                None if self.events.borrow().is_empty() => return,
                None => {}
            }
        }
    }

    /// Shows a menu and waits for the choice. Nothing may hold the state: the
    /// window goes on drawing behind it.
    fn popup(&self, w: Wanted) -> Option<Act> {
        let mut menu = self.menu.clone();
        menu.clear();
        menu.resize(w.x, w.y, 0, 0);
        let chosen = Rc::new(Cell::new(None));
        for (i, (label, act, blocked, line)) in w.items.iter().enumerate() {
            let mut flag = MenuFlag::Normal;
            if *line {
                flag |= MenuFlag::MenuDivider;
            }
            let label = match blocked {
                Some(why) => {
                    flag |= MenuFlag::Inactive;
                    format!("{label} ({why})")
                }
                None => label.clone(),
            };
            let chosen = chosen.clone();
            menu.add(&label, key_of(act), flag, move |_| chosen.set(Some(i)));
        }
        menu.popup();
        chosen.get().map(|i| w.items[i].1.clone())
    }
}

/// FLTK reads @ as a symbol, & as an underline and / as a submenu.
fn escaped(s: &str) -> String {
    s.replace('\\', "\\\\").replace('/', "\\/").replace('&', "&&").replace('@', "@@")
}

fn key_of(a: &Act) -> Shortcut {
    match a {
        Act::CopyLocal => Shortcut::Command | 'c',
        Act::CopyAddress => Shortcut::Command | Shortcut::Shift | 'c',
        Act::Toggle => Shortcut::from_char(' '),
        Act::Rename => Shortcut::from_key(Key::F2),
        Act::AskRemove => Shortcut::from_key(Key::Delete),
        Act::Quit => Shortcut::Command | 'q',
        _ => Shortcut::None,
    }
}

impl Ui {
    fn now(&self) -> f64 {
        self.start.elapsed().as_secs_f64()
    }

    fn redraw(&mut self) {
        self.window.redraw(); // as a whole: the fields lie on the canvas
    }

    fn change(&mut self) {
        self.dirty = true;
    }

    fn row(&mut self, id: u32) -> Option<&mut Row> {
        self.rows.iter_mut().find(|r| r.id == id)
    }

    fn still(&self) -> bool {
        match self.prefs.motion {
            Motion::System => self.system.still,
            Motion::Full => false,
            Motion::Reduced => true,
        }
    }

    // ---- files ----

    fn file_time(&self) -> Option<SystemTime> {
        std::fs::metadata(self.work.store.config_path()).and_then(|m| m.modified()).ok()
    }

    fn save(&mut self, change: impl FnOnce(&mut Config) -> Result<(), Fault> + Send + 'static) {
        self.jobs += 1;
        self.work.save(change);
    }

    fn save_row(&mut self, id: u32, change: impl FnOnce(&mut Saved) + Send + 'static) {
        let Some(key) = self.row(id).map(|r| r.saved.address.clone()) else { return };
        self.save(move |c| {
            // Removed by the command meanwhile: then there is nothing to change.
            if let Some(s) = c.addresses.iter_mut().find(|s| s.address == key) {
                change(s);
            }
            Ok(())
        });
    }

    fn save_pref(&mut self, key: &'static str, value: impl serde::Serialize) {
        let value = serde_json::to_value(value).unwrap_or_default();
        self.save(move |c| {
            c.window.insert(key.into(), value);
            Ok(())
        });
    }

    fn load(&mut self) {
        self.jobs += 1;
        self.work.file(kild_tcp::store::Store::load);
    }

    /// Reads config.json again if someone else, the command mostly, wrote it.
    fn check_file(&mut self) {
        let t = self.file_time();
        if self.jobs == 0 && t != self.stamp {
            self.stamp = t;
            self.load();
        }
    }

    /// Takes over what config.json holds.
    fn adopt(&mut self, c: Config) {
        let prefs = Prefs::read(&c.window);
        let dress = prefs.theme != self.prefs.theme;
        self.remember = c.remembers();
        self.prefs = prefs;
        self.settings = c.settings;
        if dress {
            self.dress();
        }
        let mut old = std::mem::take(&mut self.rows);
        let mut stay_on = Vec::new();
        for mut s in c.addresses {
            // An address twice in a file edited by hand: only one can be open.
            if self.rows.iter().any(|r| r.saved.address == s.address) {
                continue;
            }
            let row = match old.iter().position(|r| r.saved.address == s.address) {
                Some(i) => {
                    let mut r = old.remove(i);
                    if r.saved.brief && !s.brief && r.on && !s.on {
                        s.on = true; // `kild-tcp add` saved it while it is open here: that cuts nothing off
                        stay_on.push(r.id);
                    }
                    if r.on != s.on {
                        r.switch(s.on);
                    }
                    r.saved = s;
                    r
                }
                None => {
                    self.next += 1;
                    Row::new(self.next, s)
                }
            };
            self.rows.push(row);
        }
        for id in stay_on {
            self.save_row(id, |s| s.on = true);
        }
        for r in old {
            self.work.cancel_sign_in(&r.saved.address);
            self.work.close(&r.saved.address);
        }
        for i in 0..self.rows.len() {
            self.sync(self.rows[i].id);
        }
        self.change();
    }

    // ---- ports ----

    /// Has the port of a row opened or closed as its switch says.
    fn sync(&mut self, id: u32) {
        let settings = self.settings.clone();
        let Some(r) = self.rows.iter_mut().find(|r| r.id == id) else { return };
        let address = if r.on { r.address.as_ref().ok() } else { None };
        self.work.want(&r.saved.address, &r.saved, address, &settings);
        self.look_at(id);
    }

    fn look_at(&mut self, id: u32) {
        let Some(r) = self.rows.iter_mut().find(|r| r.id == id) else { return };
        let before = r.status.take();
        r.status = self.work.status(&r.saved.address).map(|(s, ..)| s);
        // Saved while Kild could not be reached: what it is was only learned now.
        let learned = r.status.as_ref().is_some_and(|s| s.udp) && !r.saved.udp;
        r.saved.udp |= learned;
        let port_failed = |s: &Option<_>| matches!(s, Some(kild_tcp::tunnel::Status { state: State::Failed(f), .. }) if f.fix.contains("--port"));
        if !port_failed(&r.status) {
            r.offer = None;
        } else if !port_failed(&before) {
            let (saved, address) = (r.saved.clone(), r.address.clone());
            let offer = address.ok().and_then(|a| {
                let others = Config { addresses: self.saved_but(id), ..Config::default() };
                free_port(&others, saved.bind, saved.udp, saved.port, &|p| self.work.problem(&a, &saved, p))
            });
            if let Some(r) = self.row(id) {
                r.offer = offer;
            }
        }
        if learned {
            self.save_row(id, |s| s.udp = true);
        }
        self.change();
    }

    fn saved_but(&self, id: u32) -> Vec<Saved> {
        self.rows.iter().filter(|r| r.id != id).map(|r| r.saved.clone()).collect()
    }

    fn set_port(&mut self, id: u32, port: u16) {
        let Some(r) = self.row(id) else { return };
        r.edit = None;
        if r.saved.port == port {
            return;
        }
        r.saved.port = port;
        self.save_row(id, move |s| s.port = port);
        self.sync(id);
    }

    // ---- what happened ----

    fn event(&mut self, e: Ev) {
        self.change();
        match e {
            Ev::Front => {
                self.check_file();
                if self.now() - self.asked_system > 5.0 {
                    self.asked_system = self.now();
                    self.work.look_at_system();
                }
                if self.prefs.clipboard {
                    self.probe = true;
                    app::paste_text(&self.canvas);
                }
            }
            Ev::Close => self.close(self.prefs.on_close),
            Ev::Changed => {}
            Ev::Pasted(text) => {
                if std::mem::take(&mut self.probe) {
                    self.clip = offered(&text, &self.list()).filter(|a| !self.on_its_way(a));
                } else {
                    self.add(&text);
                }
            }
            Ev::Do((row, act)) => self.act(row, act),
            Ev::EditDone => self.commit(false),
            Ev::EditLeft => self.commit(true),
            Ev::EditCancel => {
                self.rows.iter_mut().for_each(|r| r.edit = None);
                self.go_to_list();
            }
            Ev::ToList => self.go_to_list(),
        }
    }

    fn message(&mut self, m: Msg) {
        self.change();
        match m {
            Msg::Look => {
                for i in 0..self.rows.len() {
                    self.look_at(self.rows[i].id);
                }
            }
            Msg::Closed(key) => {
                self.work.closed(&key);
                if let Some(id) = self.rows.iter().find(|r| r.saved.address == key).map(|r| r.id) {
                    self.sync(id);
                }
            }
            Msg::Config(r) => {
                self.jobs = self.jobs.saturating_sub(1);
                match r {
                    Err(f) => self.notice = Some(f),
                    Ok(c) if self.jobs == 0 => {
                        self.stamp = self.file_time();
                        self.notice = None;
                        self.adopt(*c);
                        for a in std::mem::take(&mut self.signed_out) {
                            self.work.recheck(&a);
                        }
                    }
                    Ok(_) => {}
                }
            }
            Msg::Added(r) => {
                let Some((address, _)) = self.adding.take() else {
                    self.load(); // cancelled too late: it may be saved
                    return;
                };
                match r {
                    Ok((name, port, own)) => {
                        self.show = Some(address.to_string());
                        self.hint = own.map(|own| format!("Its own port {own} is taken on this machine, so {name} is on {port}."));
                        self.load();
                    }
                    Err(f) => {
                        self.add_fault = Some(f);
                        if self.field.value().is_empty() {
                            self.field.set_value(&address.to_string()); // to try again
                        }
                    }
                }
                if let Some(a) = self.queue.pop_front() {
                    self.start_add(a);
                }
            }
            Msg::Code { address, turn, url, code, opened } => {
                if self.work.signing(&address, turn)
                    && let Some(r) = self.rows.iter_mut().find(|r| r.saved.address == address)
                {
                    r.sign = Sign::Waiting { url, code, opened };
                }
            }
            Msg::Signed { address, turn, done } => {
                if self.work.signing(&address, turn) {
                    self.work.cancel_sign_in(&address);
                    if let Some(r) = self.rows.iter_mut().find(|r| r.saved.address == address) {
                        r.sign = done.map_or_else(Sign::Failed, |()| Sign::No);
                        let id = r.id;
                        self.account(id);
                    }
                    self.work.recheck(&address);
                }
            }
            Msg::System(s) => {
                if s != self.system {
                    self.system = s;
                    self.dress();
                }
            }
            Msg::Newer(v) => self.newer = Some(v),
        }
    }

    fn list(&self) -> Vec<Saved> {
        self.rows.iter().map(|r| r.saved.clone()).collect()
    }

    fn account(&mut self, id: u32) {
        let store = self.work.store.clone();
        if let Some(r) = self.row(id) {
            let session = r.address.as_ref().ok().and_then(|a| store.session(a).ok().flatten());
            r.account = session.filter(|s| !s.expired()).map(|s| s.account);
        }
    }

    // ---- adding ----

    fn on_its_way(&self, a: &Address) -> bool {
        self.adding.as_ref().is_some_and(|(b, _)| a == b) || self.queue.contains(a)
    }

    fn add(&mut self, text: &str) {
        self.add_fault = None;
        self.hint = None;
        self.scroll.to = 0.0;
        match Address::parse(text) {
            Err(_) if text.trim().is_empty() => {
                let _ = self.field.take_focus();
            }
            Err(f) => self.add_fault = Some(Fault { what: kild_tcp::clean(&f.what, 200), ..f }),
            Ok(a) => {
                if let Some(r) = self.rows.iter().find(|r| r.saved.address == a.to_string()) {
                    self.hint = Some(format!("{} has that address already.", r.saved.name));
                    self.focus = Some((Some(r.id), Act::Toggle));
                    self.keys = true; // to show which
                    self.field.set_value("");
                } else if !self.on_its_way(&a) {
                    self.start_add(a);
                }
            }
        }
    }

    fn start_add(&mut self, a: Address) {
        self.clip.take_if(|c| *c == a);
        if self.adding.is_some() {
            self.queue.push_back(a);
        } else {
            if Address::parse(&self.field.value()).is_ok_and(|f| f == a) {
                self.field.set_value("");
            }
            self.work.add(a.clone(), self.settings.clone());
            self.adding = Some((a, self.now()));
        }
    }

    // ---- what is done ----

    fn copy(&mut self, spot: Spot, text: &str) {
        app::copy(text);
        self.copied = Some((spot, self.now() + COPIED));
    }

    fn act(&mut self, row: Option<u32>, act: Act) {
        self.change();
        let Some(id) = row else { return self.act_window(act) };
        let Some(i) = self.rows.iter().position(|r| r.id == id) else { return };
        let key = self.rows[i].saved.address.clone();
        let r = &mut self.rows[i];
        match act {
            Act::Toggle => {
                if r.address.is_err() {
                    return;
                }
                let on = !r.on;
                r.switch(on);
                r.sign = Sign::No;
                (r.traffic, r.dropped) = (Traffic::default(), 0);
                self.work.cancel_sign_in(&key);
                self.save_row(id, move |s| s.on = on);
                self.sync(id);
            }
            Act::CopyLocal => {
                let text = r.local();
                self.copy((row, act), &text);
            }
            Act::CopyAddress => self.copy((row, act), &key),
            Act::CopyPage => {
                if let Some(url) = r.page().map(str::to_owned) {
                    self.copy((row, act), &url);
                }
            }
            Act::OpenPage => {
                if let Sign::Waiting { url, opened, .. } = &mut r.sign {
                    *opened = signin::open_browser(url);
                }
            }
            Act::EditPort | Act::Rename => {
                let field = if act == Act::EditPort { Field::Port } else { Field::Name };
                self.rows.iter_mut().for_each(|r| r.edit = None);
                self.rows[i].leaving = false;
                self.rows[i].edit = Some(Edit { field, problem: None });
                self.fresh_edit = true;
                self.focus = Some((row, Act::Toggle));
                self.reveal(CardId::Row(id));
            }
            Act::UsePort(p) => {
                self.set_port(id, p);
                self.go_to_list();
            }
            Act::More => {
                r.more = !r.more;
                if r.more {
                    self.account(id);
                }
            }
            Act::Retry => {
                if matches!(r.status, Some(kild_tcp::tunnel::Status { state: State::Failed(_), .. })) {
                    self.work.close(&key); // Msg::Closed opens it again
                } else {
                    self.work.recheck(&key);
                }
            }
            Act::Dismiss => r.read = r.status.as_ref().and_then(|s| s.note.clone()),
            Act::SignIn => {
                if let Ok(a) = r.address.clone() {
                    r.sign = Sign::Asking;
                    let ca = r.saved.ca.clone();
                    self.work.sign_in(a, ca, self.settings.clone());
                }
            }
            Act::CancelSignIn => {
                r.sign = Sign::No;
                self.work.cancel_sign_in(&key);
            }
            Act::SignOut => {
                r.account = None;
                if let Ok(a) = r.address.clone() {
                    self.jobs += 1;
                    self.signed_out.push(key);
                    self.work.file(move |s| {
                        s.forget_session(&a)?;
                        s.load()
                    });
                }
            }
            Act::AskRemove => {
                r.edit = None;
                r.leaving = true;
                self.focus = Some((row, Act::Cancel));
                self.reveal(CardId::Row(id));
            }
            Act::Cancel => {
                r.leaving = false;
                self.focus = Some((row, Act::Toggle));
            }
            Act::Remove => {
                let address = r.address.clone();
                self.rows.remove(i);
                self.focus = self.rows.get(i).or(self.rows.last()).map(|r| (Some(r.id), Act::Toggle));
                self.work.cancel_sign_in(&key);
                self.work.close(&key);
                self.jobs += 1;
                self.work.file(move |s| {
                    let c = s.update(|c| {
                        c.addresses.retain(|s| s.address != key);
                        Ok(c.clone())
                    })?;
                    if let Ok(a) = address {
                        s.forget_session(&a)?;
                    }
                    Ok(c)
                });
            }
            _ => {}
        }
    }

    fn act_window(&mut self, act: Act) {
        match act {
            Act::Add => match self.clip.clone() {
                Some(a) if self.field.value().trim().is_empty() => self.add(&a.to_string()),
                _ => self.add(&self.field.value()),
            },
            Act::CancelAdd => {
                self.work.cancel_add();
                self.queue.clear();
                if let Some((a, _)) = self.adding.take() {
                    self.field.set_value(&a.to_string());
                }
            }
            Act::DropFault => self.add_fault = None,
            Act::DropHint => self.hint = None,
            Act::DropNotice => self.notice = None,
            Act::DropNews => self.newer = None,
            Act::Download => {
                if let Some(url) = self.newer.as_deref().and_then(update::download)
                    && !signin::open_browser(&url)
                {
                    self.hint = Some(format!("No browser could be opened here. The download is at {url}"));
                }
            }
            Act::Menu => {
                let r = self.head.targets.iter().find(|t| t.act == Act::Menu).map_or(Rect::default(), |t| t.r);
                self.window_menu(r.x, r.y + r.h);
            }
            Act::Theme(t) => {
                self.prefs.theme = t;
                self.save_pref("theme", t);
                self.dress();
            }
            Act::Motion(m) => {
                self.prefs.motion = m;
                self.save_pref("motion", m);
            }
            Act::OnClose(o) => {
                self.prefs.on_close = o;
                self.save_pref("on_close", o);
            }
            Act::Clipboard => {
                self.prefs.clipboard = !self.prefs.clipboard;
                self.save_pref("clipboard", self.prefs.clipboard);
                self.clip.take_if(|_| !self.prefs.clipboard);
            }
            Act::Remember if self.remember && self.rows.iter().any(|r| r.saved.remembered()) => {
                (self.forgetting, self.closing) = (true, false);
                self.focus = Some((None, Act::Stay));
                self.scroll.to = 0.0;
                let _ = self.canvas.take_focus();
            }
            Act::Remember | Act::Forget => {
                self.forgetting = false;
                let on = !self.remember;
                self.jobs += 1;
                self.work.file(move |s| s.set_remember(on));
            }
            Act::OpenConfig => {
                let path = self.work.store.config_path().display().to_string();
                app::copy(&path);
                self.hint = Some(format!("Copied its path: {path}. The window notices what you change there."));
            }
            Act::Stay => (self.closing, self.forgetting) = (false, false),
            Act::Keep => {
                if std::mem::take(&mut self.closing) {
                    self.act_window(Act::OnClose(OnClose::Keep));
                }
                self.keep_size();
                self.window.iconize();
            }
            Act::Quit => {
                if std::mem::take(&mut self.closing) {
                    self.act_window(Act::OnClose(OnClose::Quit));
                    self.quit();
                } else if self.prefs.on_close == OnClose::Keep {
                    // The remembered answer was for the close button, not for this.
                    self.quit();
                } else {
                    self.close(self.prefs.on_close);
                }
            }
            _ => {}
        }
    }

    fn close(&mut self, how: OnClose) {
        let open = self.rows.iter().any(Row::active);
        match how {
            _ if !open => self.quit(),
            OnClose::Quit => self.quit(),
            OnClose::Keep => self.act_window(Act::Keep),
            OnClose::Ask => {
                (self.closing, self.forgetting) = (true, false);
                self.focus = Some((None, Act::Keep));
                self.scroll.to = 0.0;
                let _ = self.canvas.take_focus();
            }
        }
    }

    fn quit(&mut self) {
        self.keep_size();
        self.window.hide(); // the loop ends without a window
    }

    fn keep_size(&mut self) {
        let size = (self.window.w(), self.window.h());
        if size != (self.prefs.width, self.prefs.height) && !self.window.maximize_active() && !self.window.fullscreen_active() {
            (self.prefs.width, self.prefs.height) = size;
            self.save(move |c| {
                c.window.insert("width".into(), size.0.into());
                c.window.insert("height".into(), size.1.into());
                Ok(())
            });
        }
    }

    /// Takes what was typed in a row. `left`: the focus went elsewhere, so
    /// what can't be used is dropped instead of complained about.
    fn commit(&mut self, left: bool) {
        let Some(r) = self.rows.iter().find(|r| r.edit.is_some()) else { return };
        let (id, saved, field, all, text) = (r.id, r.saved.clone(), r.edit.as_ref().map(|e| e.field), self.list(), self.edit.value());
        let address = r.address.clone();
        let done = match field {
            Some(Field::Port) if text.trim() == saved.port.to_string() => Ok(None),
            Some(Field::Port) => {
                let machine = |p| address.as_ref().ok().and_then(|a| self.work.problem(a, &saved, p));
                check_port(&text, &saved, &all, &machine).map(Some)
            }
            _ => check_name(&text, &saved, &all).map(|name| {
                if name != saved.name {
                    let new = name.clone();
                    self.save_row(id, move |s| s.name = name);
                    self.row(id).into_iter().for_each(|r| r.saved.name.clone_from(&new));
                }
                None
            }),
        };
        match done {
            // On the way to the button that takes the port it offers.
            Err(_) if left && matches!(self.pressed, Some((_, Act::UsePort(_)))) => {}
            Err(p) if !left => {
                if let Some(e) = self.row(id).and_then(|r| r.edit.as_mut()) {
                    e.problem = Some(p);
                }
                self.reveal(CardId::Row(id));
            }
            Err(_) => self.row(id).into_iter().for_each(|r| r.edit = None),
            Ok(port) => {
                self.row(id).into_iter().for_each(|r| r.edit = None);
                if let Some(p) = port {
                    self.set_port(id, p);
                }
                if !left {
                    self.go_to_list();
                }
            }
        }
    }

    // ---- menus ----

    fn row_menu(&mut self, id: u32, x: i32, y: i32) {
        self.account(id);
        if let Some(r) = self.row(id) {
            let items = r.menu().into_iter().map(|(l, a, b, d)| (escaped(&l), a, b, d)).collect();
            self.wanted = Some(Wanted { x, y, row: Some(id), items });
        }
    }

    fn window_menu(&mut self, x: i32, y: i32) {
        let tick = |on: bool, s: &str| if on { format!("{s}  ✓") } else { s.to_owned() };
        let p = &self.prefs;
        let mut items = Vec::new();
        for (t, s) in [(Theme::System, "Like the system"), (Theme::Light, "Light"), (Theme::Dark, "Dark")] {
            items.push((format!("Theme/{}", tick(p.theme == t, s)), Act::Theme(t), None, false));
        }
        for (m, s) in [(Motion::System, "Like the system"), (Motion::Full, "On"), (Motion::Reduced, "Off")] {
            items.push((format!("Animations/{}", tick(p.motion == m, s)), Act::Motion(m), None, false));
        }
        for (o, s) in [(OnClose::Ask, "Ask"), (OnClose::Keep, "Keep running, minimised"), (OnClose::Quit, "Quit")] {
            items.push((format!("When closed with open ports/{}", tick(p.on_close == o, s)), Act::OnClose(o), None, false));
        }
        items.push((tick(p.clipboard, "Offer copied addresses"), Act::Clipboard, None, false));
        items.push((tick(self.remember, "Remember addresses"), Act::Remember, None, false));
        items.push(("Copy the path of config.json".into(), Act::OpenConfig, None, true));
        items.push(("Minimise".into(), Act::Keep, None, false));
        items.push(("Quit".into(), Act::Quit, None, false));
        self.wanted = Some(Wanted { x, y, row: None, items });
    }

    // ---- where things are ----

    fn view_h(&self) -> i32 {
        (self.canvas.h() - HEAD).max(1)
    }

    fn most(&self) -> f64 {
        (view::goal(&self.cards) + 4.0 - f64::from(self.view_h())).max(0.0)
    }

    fn row_of(card: CardId) -> Option<u32> {
        if let CardId::Row(id) = card { Some(id) } else { None }
    }

    /// What is at a point: the card, and the target there if there is one.
    fn hit(&self, x: i32, y: i32) -> (Option<CardId>, Option<(Spot, view::Target)>) {
        if y < HEAD {
            return (None, self.head.targets.iter().find(|t| t.r.has(x, y)).map(|t| ((None, t.act.clone()), t.clone())));
        }
        let (lx, ly) = (x - SIDE, y - HEAD + self.scroll.at.round() as i32);
        for (top, c) in view::placed(&self.cards) {
            if !c.gone && ly >= top && f64::from(ly - top) < c.room() - view::GAP {
                let t = c.block.targets.iter().find(|t| t.r.has(lx, ly - top));
                return (Some(c.id), t.map(|t| ((Self::row_of(c.id), t.act.clone()), t.clone())));
            }
        }
        (None, None)
    }

    /// Everything the keyboard can stop at, from top to bottom.
    fn stops(&self) -> Vec<Spot> {
        let head = self.head.targets.iter().map(|t| (None, t.act.clone()));
        let cards = self.cards.iter().filter(|c| !c.gone);
        head.chain(cards.flat_map(|c| c.block.targets.iter().filter(|t| !t.double).map(|t| (Self::row_of(c.id), t.act.clone())))).collect()
    }

    /// Scrolls until a card is in view.
    fn reveal(&mut self, id: CardId) {
        let mut top = 0.0;
        for c in &self.cards {
            let h = c.h.to;
            if c.id == id {
                let view = f64::from(self.view_h()) - 4.0;
                self.scroll.to = self.scroll.to.min(top).max(top + h - view);
                return;
            }
            top += (h + view::GAP) * c.there.to;
        }
    }

    fn go_to_list(&mut self) {
        if self.focus.is_none() {
            self.focus = self.rows.first().map(|r| (Some(r.id), Act::Toggle));
        }
        let _ = self.canvas.take_focus();
    }

    // ---- keyboard and mouse ----

    /// The list got the focus: with Tab at its start or its end.
    fn entered(&mut self) {
        if app::event_key() == Key::Tab && app::event() == Event::KeyDown {
            let stops = self.stops();
            self.focus = if app::is_event_shift() { stops.last() } else { stops.first() }.cloned();
            self.keys = true;
        }
        self.redraw();
    }

    fn move_focus(&mut self, to: Spot) {
        let card = match &to {
            (Some(id), _) => Some(CardId::Row(*id)),
            (None, a) => self.cards.iter().find(|c| Self::row_of(c.id).is_none() && c.block.targets.iter().any(|t| t.act == *a)).map(|c| c.id),
        };
        self.focus = Some(to);
        self.keys = true;
        if let Some(c) = card {
            self.reveal(c);
        }
        self.redraw();
    }

    fn key(&mut self) -> bool {
        let (key, shift, command) = (app::event_key(), app::is_event_shift(), app::is_event_command());
        let row = self.focus.as_ref().and_then(|f| f.0);
        let letter = |c: char| command && key == Key::from_char(c);
        self.change();
        match key {
            Key::Tab => {
                let stops = self.stops();
                let at = self.focus.as_ref().and_then(|f| stops.iter().position(|s| s == f));
                let next = match (at, shift) {
                    (None, _) => Some(0),
                    (Some(i), false) => Some(i + 1),
                    (Some(i), true) => i.checked_sub(1),
                };
                let Some(spot) = next.and_then(|i| stops.get(i)).cloned() else {
                    self.focus = None;
                    return false; // on to the field
                };
                self.move_focus(spot);
            }
            Key::Up | Key::Down => {
                let at = row.and_then(|id| self.rows.iter().position(|r| r.id == id));
                let next = match (at, key == Key::Down) {
                    (None, _) => 0,
                    (Some(i), true) => i + 1,
                    (Some(0), false) => {
                        self.focus = None;
                        let _ = self.field.take_focus();
                        return true;
                    }
                    (Some(i), false) => i - 1,
                };
                if let Some(id) = self.rows.get(next).map(|r| r.id) {
                    self.move_focus((Some(id), Act::Toggle));
                }
            }
            Key::Home => self.scroll.to = 0.0,
            Key::End => self.scroll.to = self.most(),
            Key::PageUp => self.scroll.to -= f64::from(self.view_h()) * 0.9,
            Key::PageDown => self.scroll.to += f64::from(self.view_h()) * 0.9,
            Key::Enter | Key::KPEnter => return self.press_focus(),
            _ if key == Key::from_char(' ') => return self.press_focus(),
            Key::Escape => {
                if self.closing || self.forgetting {
                    self.act(None, Act::Stay);
                } else if let Some(r) = row.and_then(|id| self.row(id)) {
                    (r.leaving, r.more) = (false, false);
                }
            }
            Key::Delete | Key::BackSpace if row.is_some() => self.act(row, Act::AskRemove),
            Key::F2 if row.is_some() => self.act(row, Act::Rename),
            Key::Menu => return self.key_menu(),
            Key::F10 if shift => return self.key_menu(),
            _ if letter('c') && row.is_some() => self.act(row, if shift { Act::CopyAddress } else { Act::CopyLocal }),
            _ if letter('v') => {
                self.probe = false;
                app::paste_text(&self.canvas);
            }
            _ => return false,
        }
        self.keys = true;
        true
    }

    fn press_focus(&mut self) -> bool {
        self.keys = true;
        match self.focus.clone().filter(|f| self.stops().contains(f)) {
            Some((row, act)) => {
                self.act(row, act);
                true
            }
            None => false,
        }
    }

    fn key_menu(&mut self) -> bool {
        let Some(id) = self.focus.as_ref().and_then(|f| f.0) else {
            self.act(None, Act::Menu);
            return true;
        };
        let top = view::placed(&self.cards).find(|(_, c)| c.id == CardId::Row(id)).map_or(0, |(y, _)| y);
        let y = (HEAD + top - self.scroll.at.round() as i32 + 34).clamp(HEAD, self.canvas.h());
        self.row_menu(id, SIDE + 28, y);
        true
    }

    /// Keys that work wherever the focus is.
    fn shortcut(&mut self) -> bool {
        let is = |c| app::is_event_command() && app::event_key() == Key::from_char(c);
        if is('q') {
            self.act(None, Act::Quit);
        } else if is('w') {
            self.close(self.prefs.on_close);
        } else if is(',') {
            self.act(None, Act::Menu);
        } else if is('n') {
            let _ = self.field.take_focus();
        } else {
            return false;
        }
        true
    }

    fn point_at(&mut self, hit: Option<(Spot, view::Target)>) {
        let (spot, tip) = hit.map_or((None, String::new()), |(s, t)| (if t.double { None } else { Some(s) }, t.tip));
        if spot != self.hover || spot.is_none() {
            self.canvas.set_tooltip(&tip);
        }
        if spot != self.hover {
            let chip = matches!(spot, Some((_, Act::CopyLocal)));
            self.window.set_cursor(if chip { Cursor::Hand } else { Cursor::Default });
            if let Some(s) = &spot
                && !self.glows.iter().any(|(g, _)| g == s)
            {
                self.glows.push((s.clone(), Spring::at(0.0, GLOW)));
            }
            self.hover = spot;
        }
        for (s, g) in &mut self.glows {
            g.to = f64::from(self.hover.as_ref() == Some(s));
        }
    }

    fn mouse(&mut self, ev: Event) {
        let (x, y) = app::event_coords();
        match ev {
            Event::Leave => self.point_at(None),
            Event::MouseWheel => {
                self.scroll.to += f64::from(app::event_dy_value()) * 40.0;
            }
            Event::Push => {
                let _ = self.canvas.take_focus();
                self.keys = false;
                let (card, hit) = self.hit(x, y);
                let row = card.and_then(Self::row_of);
                if app::event_mouse_button() == MouseButton::Right {
                    match row {
                        Some(id) => {
                            self.focus = Some((row, Act::Toggle));
                            self.row_menu(id, x, y);
                        }
                        None => self.window_menu(x, y),
                    }
                    return;
                }
                if app::event_mouse_button() != MouseButton::Left {
                    return;
                }
                if let Some((bar, _)) = self.bar().filter(|_| x >= self.canvas.w() - SIDE) {
                    self.drag = Some(if (bar.y..bar.y + bar.h).contains(&y) { y - bar.y } else { bar.h / 2 });
                    return self.mouse(Event::Drag);
                }
                self.focus = row.map(|_| (row, Act::Toggle));
                match hit {
                    Some((s, t)) if t.double => {
                        if app::event_clicks() {
                            self.act(s.0, s.1);
                        }
                    }
                    Some((s, _)) => {
                        self.focus = Some(s.clone());
                        self.pressed = Some(s);
                    }
                    None => {}
                }
            }
            Event::Drag => {
                if let (Some(hold), Some((_, free))) = (self.drag, self.bar()) {
                    let at = f64::from(y - hold - HEAD - 2) / f64::from(free.max(1));
                    self.scroll.to = at.clamp(0.0, 1.0) * self.most();
                    self.scroll.at = self.scroll.to; // it is in the hand
                }
                let hit = self.hit(x, y).1.filter(|(s, _)| self.pressed.as_ref() == Some(s));
                self.point_at(hit);
            }
            Event::Released => {
                self.drag = None;
                let hit = self.hit(x, y).1;
                if let Some(s) = self.pressed.take()
                    && hit.as_ref().is_some_and(|(h, _)| *h == s)
                {
                    self.act(s.0, s.1);
                }
                self.point_at(hit);
            }
            _ => {
                let hit = self.hit(x, y).1;
                self.point_at(hit);
            }
        }
        self.redraw();
    }

    // ---- time ----

    fn restless(&self) -> bool {
        let moves = |s: &Spring| s.at != s.to;
        moves(&self.scroll)
            || self.cards.iter().any(|c| moves(&c.there) || moves(&c.h))
            || self.rows.iter().any(|r| moves(&r.knob))
            || self.glows.iter().any(|(_, g)| moves(g))
    }

    /// In how many seconds there is something to do; none: nothing, however
    /// long it takes.
    fn next_wake(&self) -> Option<f64> {
        if self.restless() {
            return Some(FRAME);
        }
        let now = self.now();
        let turns = self.adding.as_ref().is_some_and(|(_, t)| now - t >= PATIENCE) || self.rows.iter().any(|r| r.say().1 == Tone::Busy);
        if turns && self.window.visible() {
            return Some(2.0 * FRAME);
        }
        let traffic = self.rows.iter().any(Row::active).then_some(self.sampled + self.prefs.refresh);
        let spinner = self.adding.as_ref().map(|(_, t)| t + PATIENCE);
        let copied = self.copied.as_ref().map(|(_, t)| *t);
        [traffic, spinner, copied].into_iter().flatten().min_by(f64::total_cmp).map(|t| (t - now).max(0.001))
    }

    fn tick(&mut self) {
        let (now, still) = (self.now(), self.still());
        let dt = now - std::mem::replace(&mut self.last, now);
        if self.restless() {
            self.scroll.step(dt, still);
            for c in &mut self.cards {
                c.there.step(dt, still);
                c.h.step(dt, still);
            }
            self.cards.retain(|c| !c.gone || c.there.at > 0.0 || c.there.to > 0.0);
            self.rows.iter_mut().for_each(|r| _ = r.knob.step(dt, still));
            self.glows.iter_mut().for_each(|(_, g)| _ = g.step(dt, still));
            self.glows.retain(|(_, g)| g.at > 0.0 || g.to > 0.0);
        }
        if self.copied.take_if(|(_, t)| *t <= now).is_some() {
            self.change();
        }
        if now - self.sampled >= self.prefs.refresh {
            self.sampled = now;
            for r in &mut self.rows {
                if let Some((_, bytes, dropped)) = self.work.status(&r.saved.address) {
                    self.dirty |= r.traffic.sample(now, bytes) | (std::mem::replace(&mut r.dropped, dropped) != dropped);
                }
            }
            self.check_file();
        }
        self.redraw();
    }

    /// Brings the cards, the fields and the timer up to date.
    fn refresh(&mut self) {
        if std::mem::take(&mut self.dirty) {
            self.build();
            self.redraw();
        }
        self.scroll.to = self.scroll.to.clamp(0.0, self.most());
        self.place();
        let Some(wait) = self.next_wake() else { return };
        let now = self.now();
        if self.due.is_some_and(|d| d <= now + wait + 0.001) {
            return;
        }
        if self.due.replace(now + wait).is_some() {
            app::remove_timeout3(self.timer);
        }
        if now - self.last > 0.1 {
            self.last = now; // it rested: the first step is not a leap
        }
        // Outside of a callback this is FLTK's add_timeout (Fl_Timeout.cxx). Unlike
        // add_timeout3 it makes no new closure, which nothing would ever free.
        app::repeat_timeout3(wait, self.timer);
    }

    fn build(&mut self) {
        let pen = Pen(&paint::measure);
        let w = self.canvas.w() - 2 * SIDE;
        let mut new: Vec<(CardId, Block)> = Vec::new();
        let ports = self.rows.iter().filter(|r| r.active()).count();
        self.closing &= ports > 0; // switched off meanwhile: there is nothing left to ask
        if self.closing {
            let open = self.rows.iter().map(Row::open).sum();
            new.push((CardId::Closing, view::closing(ports, open, w, &pen)));
        }
        let saved = self.rows.iter().filter(|r| r.saved.remembered()).count();
        self.forgetting &= self.remember && saved > 0; // the command may have done it meanwhile
        if self.forgetting {
            new.push((CardId::Forgetting, view::forgetting(saved, w, &pen)));
        }
        if let Some(f) = &self.add_fault {
            new.push((CardId::Fault, view::fault(f, Act::DropFault, w, &pen)));
        }
        if let Some(f) = &self.notice {
            new.push((CardId::Notice, view::fault(f, Act::DropNotice, w, &pen)));
        }
        if let Some(h) = &self.hint {
            let d = Detail { text: vec![h.clone()], ..Detail::default() };
            new.push((CardId::Hint, view::note(&d, Some(Act::DropHint), w, &pen)));
        }
        if self.rows.is_empty() {
            new.push((CardId::Empty, view::empty(w, &pen)));
        }
        for r in &self.rows {
            let copied = self.copied.as_ref().filter(|((row, _), _)| *row == Some(r.id)).map(|((_, a), _)| a);
            new.push((CardId::Row(r.id), view::row(r, w, &pen, copied)));
        }
        if let Some(v) = &self.newer {
            new.push((CardId::News, view::news(v, update::download(v).is_some(), w, &pen)));
        }
        let still = std::mem::take(&mut self.first) || self.still();
        view::merge(&mut self.cards, new, still);
        let ready = self.clip.is_some() || !self.field.value().trim().is_empty();
        self.head = view::head(self.canvas.w(), &pen, self.adding.is_some(), ready);
        if let Some(id) = self.show.as_ref().and_then(|a| self.rows.iter().find(|r| r.saved.address == *a)).map(|r| r.id) {
            self.show = None;
            self.focus = Some((Some(id), Act::Toggle));
            self.reveal(CardId::Row(id));
        }

        // What had the focus may be gone: a button that did its work, a row.
        if let Some((row, act)) = self.focus.clone()
            && !self.stops().contains(&(row, act))
        {
            self.focus = row.filter(|id| self.rows.iter().any(|r| r.id == *id)).map(|id| (Some(id), Act::Toggle));
        }
    }

    /// Puts FLTK's fields where the cards have room for them.
    fn place(&mut self) {
        if let Some(Op::Field { r }) = self.head.ops.first() {
            let r = Rect::new(r.x + 4, r.y + 3, r.w - 8, r.h - 6);
            if (self.field.x(), self.field.y(), self.field.w(), self.field.h()) != (r.x, r.y, r.w, r.h) {
                self.field.resize(r.x, r.y, r.w, r.h);
            }
        }
        let editing = self.rows.iter().find(|r| r.edit.is_some());
        let spot = editing.and_then(|r| {
            let (top, c) = view::placed(&self.cards).find(|(_, c)| c.id == CardId::Row(r.id))?;
            let f = c.block.ops.iter().find_map(|o| if let Op::Field { r } = o { Some(*r) } else { None })?;
            Some(Rect::new(f.x + SIDE + 3, f.y + 2, f.w - 6, f.h - 4).down(HEAD + top - self.scroll.at.round() as i32))
        });
        let Some(r) = spot else {
            if self.edit.visible() {
                if self.edit.has_focus() {
                    let _ = self.canvas.take_focus(); // hiding it would leave the focus nowhere
                }
                self.edit.hide();
            }
            return;
        };
        // Out of view it would lie over the bar at the top.
        let seen = r.y >= HEAD && r.y + r.h <= self.canvas.h();
        let r = if seen { r } else { Rect { y: -100, ..r } };
        if (self.edit.x(), self.edit.y(), self.edit.w(), self.edit.h()) != (r.x, r.y, r.w, r.h) {
            self.edit.resize(r.x, r.y, r.w, r.h);
        }
        if std::mem::take(&mut self.fresh_edit)
            && let Some(row) = editing
        {
            let port = row.edit.as_ref().is_some_and(|e| e.field == Field::Port);
            let text = if port { row.saved.port.to_string() } else { row.saved.name.clone() };
            self.edit.set_maximum_size(if port { 5 } else { 60 });
            self.edit.set_value(&text);
            self.edit.show();
            let _ = self.edit.take_focus();
            let _ = self.edit.set_position(text.len() as i32);
            let _ = self.edit.set_mark(0);
        }
        if !seen && self.scroll.at == self.scroll.to && self.edit.has_focus() {
            let _ = self.canvas.take_focus(); // scrolled away is left: Ev::EditLeft
        }
    }

    // ---- drawing ----

    fn dress(&mut self) {
        let dark = match self.prefs.theme {
            Theme::System => self.system.dark,
            Theme::Light => false,
            Theme::Dark => true,
        };
        self.palette = if dark { DARK } else { LIGHT };
        let p = self.palette;
        let rgb = |c: u32| ((c >> 16) as u8, (c >> 8) as u8, c as u8);
        // Menus and tooltips take these.
        let (r, g, b) = rgb(if dark { p.button } else { p.card });
        app::background(r, g, b);
        let (r, g, b) = rgb(p.fg);
        app::foreground(r, g, b);
        let (r, g, b) = rgb(p.accent);
        app::set_selection_color(r, g, b);
        self.window.set_color(color(p.bg));
        for i in [&mut self.field, &mut self.edit] {
            i.set_color(color(p.field));
            i.set_text_color(color(p.fg));
            i.set_cursor_color(color(p.accent));
            i.set_selection_color(color(paint::mix(p.field, p.accent, 0.45)));
        }
        self.change();
    }

    /// What the empty field says: what to do with it, or what Add would add.
    fn placeholder(&self) -> (String, u32) {
        match &self.clip {
            Some(a) => {
                let text = Pen(&|s, _, _| fltk::draw::width(s)).cut(&format!("Copied: {a}"), view::Face::Text, 13, self.field.w() - 10);
                (text, self.palette.accent)
            }
            None => ("Paste an address to add it".into(), self.palette.muted),
        }
    }

    /// The scroll bar's handle and how far it can go, when there is one.
    fn bar(&self) -> Option<(Rect, i32)> {
        let (most, view) = (self.most(), f64::from(self.view_h()));
        if most <= 0.0 {
            return None;
        }
        let track = view - 4.0;
        let h = (track * view / (view + most)).max(24.0);
        let free = track - h;
        let y = f64::from(HEAD) + 2.0 + free * (self.scroll.at / most).clamp(0.0, 1.0);
        Some((Rect::new(self.canvas.w() - 8, y.round() as i32, 5, h as i32), free as i32))
    }

    fn draw(&self) {
        use fltk::draw;
        let (p, w, h) = (&self.palette, self.canvas.w(), self.canvas.h());
        let keys = self.keys && self.canvas.has_focus();
        let touch = |row: Option<u32>, a: &Act| {
            let is = |s: &Option<Spot>| s.as_ref().is_some_and(|(r, b)| *r == row && b == a);
            Touch {
                hover: self.glows.iter().find(|((r, b), _)| *r == row && b == a).map_or(0.0, |(_, g)| g.at),
                press: is(&self.pressed) && is(&self.hover),
                focus: keys && is(&self.focus),
            }
        };
        let now = self.now();
        draw::draw_rect_fill(0, 0, w, h, color(p.bg));
        draw::push_clip(0, HEAD, w, h - HEAD);
        for (top, c) in view::placed(&self.cards) {
            let y = HEAD + top - self.scroll.at.round() as i32;
            let tall = (c.h.at * c.there.at).round() as i32;
            if tall <= 0 || y + tall < HEAD || y > h {
                continue;
            }
            let r = Rect::new(SIDE, y, w - 2 * SIDE, tall);
            if !c.block.bare {
                paint::card(p, r);
            }
            let row = Self::row_of(c.id);
            let knob = row.and_then(|id| self.rows.iter().find(|r| r.id == id)).map_or(0.0, |r| r.knob.at);
            draw::push_clip(r.x - 4, r.y - 4, r.w + 8, r.h + if c.there.at < 1.0 || c.h.at < f64::from(c.block.h) { 0 } else { 8 });
            paint::block(p, &c.block, r.x, r.y, &Now { touch: &|a| touch(row, a), knob, time: now, there: c.there.at });
            draw::pop_clip();
        }
        if let Some((r, _)) = self.bar() {
            paint::round(r, 2, paint::mix(p.bg, p.fg, if self.drag.is_some() { 0.45 } else { 0.22 }));
        }
        draw::pop_clip();
        let mut head = self.head.clone();
        if let Some((_, since)) = &self.adding
            && now - since < PATIENCE
        {
            head.ops.iter_mut().for_each(|o| {
                if let Op::Button { busy, .. } = o {
                    *busy = false;
                }
            });
        }
        paint::block(p, &head, 0, 0, &Now { touch: &|a| touch(None, a), knob: 0.0, time: now, there: 1.0 });
    }
}
