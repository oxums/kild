//! Where everything goes: cards as lists of things to draw and to click, in
//! FLTK's units. Nothing here draws, so tests can check that nothing overlaps.

use crate::model::{Act, Detail, Field, LIST, Look, Row, Spring, Tone, explained, rate};
use kild_tcp::{Fault, human, version};

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct Rect {
    pub x: i32,
    pub y: i32,
    pub w: i32,
    pub h: i32,
}

impl Rect {
    pub fn new(x: i32, y: i32, w: i32, h: i32) -> Rect {
        Rect { x, y, w, h }
    }

    pub fn has(&self, x: i32, y: i32) -> bool {
        (self.x..self.x + self.w).contains(&x) && (self.y..self.y + self.h).contains(&y)
    }

    pub fn down(self, dy: i32) -> Rect {
        Rect { y: self.y + dy, ..self }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Face {
    Text,
    Bold,
    Mono,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Ink {
    Main,
    Muted,
    Tone(Tone),
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Icon {
    Pencil,
    /// Down, or up when it is unfolded.
    Fold(bool),
    Close,
    Dots,
}

#[derive(Clone, Debug, PartialEq)]
pub enum Op {
    /// y is the baseline.
    Text {
        x: i32,
        y: i32,
        text: String,
        face: Face,
        size: i32,
        ink: Ink,
    },
    Dot {
        r: Rect,
        tone: Tone,
    },
    Switch {
        r: Rect,
    },
    Button {
        r: Rect,
        label: String,
        look: Look,
        act: Act,
        busy: bool,
    },
    Chip {
        r: Rect,
        text: String,
        act: Act,
    },
    Icon {
        r: Rect,
        icon: Icon,
        act: Act,
    },
    Field {
        r: Rect,
    },
}

#[derive(Clone, Debug, PartialEq)]
pub struct Target {
    pub r: Rect,
    pub act: Act,
    /// Only a double click does it, and the keyboard has its own key for it.
    pub double: bool,
    pub tip: String,
}

/// A card, from its own top left corner.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct Block {
    pub ops: Vec<Op>,
    pub targets: Vec<Target>,
    pub h: i32,
    /// Without a background.
    pub bare: bool,
}

/// Measures text, as the fonts of this machine have it.
pub struct Pen<'a>(pub &'a dyn Fn(&str, Face, i32) -> f64);

impl Pen<'_> {
    pub fn width(&self, s: &str, face: Face, size: i32) -> i32 {
        (self.0)(s, face, size).ceil() as i32
    }

    /// Cuts text that does not fit, with an ellipsis.
    pub fn cut(&self, s: &str, face: Face, size: i32, w: i32) -> String {
        if self.width(s, face, size) <= w {
            return s.to_owned();
        }
        let ends: Vec<usize> = s.char_indices().map(|(i, _)| i).collect();
        let fits = ends.partition_point(|&i| self.width(&format!("{}…", &s[..i]), face, size) <= w);
        format!("{}…", s[..ends[fits.saturating_sub(1)]].trim_end())
    }

    /// Breaks text into lines, between words where it can.
    pub fn wrap(&self, s: &str, face: Face, size: i32, w: i32) -> Vec<String> {
        let mut lines = vec![String::new()];
        for word in s.split_whitespace() {
            let line = lines.last_mut().expect("there is always one");
            let longer = if line.is_empty() { word.to_owned() } else { format!("{line} {word}") };
            if self.width(&longer, face, size) <= w {
                *line = longer;
                continue;
            }
            if !line.is_empty() {
                lines.push(String::new());
            }
            // A URL can be wider than the window.
            for c in word.chars() {
                let line = lines.last_mut().expect("there is always one");
                line.push(c);
                if line.chars().count() > 1 && self.width(line, face, size) > w {
                    line.pop();
                    lines.push(c.into());
                }
            }
        }
        lines
    }
}

pub const NAME: i32 = 14;
pub const BODY: i32 = 12;
pub const SMALL: i32 = 11;
/// From a card's edge to what is on it.
const PAD: i32 = 12;
/// Where the text starts, after the dot.
const LEFT: i32 = 28;
const BUTTON: i32 = 24;

impl Block {
    fn text(&mut self, x: i32, y: i32, text: impl Into<String>, face: Face, size: i32, ink: Ink) {
        self.ops.push(Op::Text { x, y, text: text.into(), face, size, ink });
    }

    fn target(&mut self, r: Rect, act: Act, tip: impl Into<String>) {
        self.targets.push(Target { r, act, double: false, tip: tip.into() });
    }

    fn icon(&mut self, r: Rect, icon: Icon, act: Act, tip: &str) {
        self.ops.push(Op::Icon { r, icon, act: act.clone() });
        self.target(r, act, tip);
    }

    fn lines(&mut self, pen: &Pen, text: &str, x: i32, w: i32, face: Face, ink: Ink) {
        for line in pen.wrap(text, face, BODY, w) {
            self.h += 16;
            self.text(x, self.h - 4, line, face, BODY, ink);
        }
    }

    /// Adds a detail below what is there.
    fn detail(&mut self, pen: &Pen, d: &Detail, x: i32, w: i32) {
        if !d.title.is_empty() {
            self.lines(pen, &d.title, x, w, Face::Bold, Ink::Main);
        }
        for t in &d.text {
            self.lines(pen, t, x, w, Face::Text, Ink::Muted);
            self.h += 2;
        }
        if let Some(code) = &d.code {
            self.h += 30;
            self.text(x, self.h - 8, code.clone(), Face::Mono, 20, Ink::Main);
        }
        if d.buttons.is_empty() {
            return;
        }
        self.h += 6;
        let mut at = x;
        for (label, look, act) in &d.buttons {
            let wide = pen.width(label, Face::Text, BODY) + 20;
            if at > x && at + wide > x + w {
                at = x;
                self.h += BUTTON + 6;
            }
            let r = Rect::new(at, self.h, wide.min(w), BUTTON);
            self.ops.push(Op::Button { r, label: pen.cut(label, Face::Text, BODY, r.w - 8), look: *look, act: act.clone(), busy: false });
            self.target(r, act.clone(), "");
            at += wide + 6;
        }
        self.h += BUTTON;
    }
}

/// The card of a saved address. `copied`: its local address just was.
pub fn row(r: &Row, w: i32, pen: &Pen, copied: Option<&Act>) -> Block {
    let mut b = Block::default();
    let editing = r.edit.as_ref().map(|e| e.field);
    let (word, tone) = r.say();
    b.ops.push(Op::Dot { r: Rect::new(PAD, 14, 8, 8), tone });

    let switch = Rect::new(w - PAD - 36, 10, 36, 20);
    let name = Rect::new(LEFT, 8, switch.x - 10 - LEFT, 22);
    if editing == Some(Field::Name) {
        b.ops.push(Op::Field { r: name });
    } else {
        let shown = pen.cut(&r.saved.name, Face::Bold, NAME, name.w);
        let tip = if shown == r.saved.name { String::new() } else { r.saved.name.clone() };
        b.text(LEFT, 23, shown, Face::Bold, NAME, Ink::Main);
        b.targets.push(Target { r: name, act: Act::Rename, double: true, tip });
    }
    b.ops.push(Op::Switch { r: switch });
    b.target(switch, Act::Toggle, "");

    let fold = Rect::new(w - PAD - 28, 33, 20, 20);
    let mut x = LEFT;
    if editing == Some(Field::Port) {
        b.ops.push(Op::Field { r: Rect::new(LEFT, 32, 76, 22) });
        b.text(LEFT + 84, 47, pen.cut("Enter saves, Esc cancels", Face::Text, SMALL, fold.x - LEFT - 88), Face::Text, SMALL, Ink::Muted);
    } else {
        // "Copied" stands in the same box, so nothing beside it moves.
        let local = pen.cut(&r.local(), Face::Mono, BODY, (w - LEFT) / 2);
        let chip = Rect::new(x - 6, 33, pen.width(&local, Face::Mono, BODY).max(pen.width("Copied", Face::Mono, BODY)) + 12, 20);
        let here = copied == Some(&Act::CopyLocal) || (copied == Some(&Act::CopyAddress) && !r.more);
        let text = if here { "Copied".into() } else { local };
        b.ops.push(Op::Chip { r: chip, text, act: Act::CopyLocal });
        b.target(chip, Act::CopyLocal, "Copy the local address");
        x = chip.x + chip.w + 2;
        b.icon(Rect::new(x, 33, 20, 20), Icon::Pencil, Act::EditPort, "Change the port");
        x += 26;
        let word = pen.cut(&word, Face::Text, BODY, fold.x - 4 - x);
        b.text(x, 47, word, Face::Text, BODY, if tone == Tone::Off { Ink::Muted } else { Ink::Tone(tone) });
    }
    b.icon(fold, Icon::Fold(r.more), Act::More, if r.more { "Less" } else { "More" });
    b.h = 58;

    if r.active() {
        // Columns of a fixed width, numbers to the right of each: nothing moves as they change.
        let first = 52;
        let col = (w - LEFT - PAD - first) / 2;
        b.text(LEFT, 70, format!("{} open", r.open()), Face::Text, SMALL, Ink::Muted);
        for (i, (arrow, now, all)) in [("↓", r.traffic.down, r.traffic.received), ("↑", r.traffic.up, r.traffic.sent)].into_iter().enumerate() {
            let at = LEFT + first + col * i as i32;
            let mut right = |text: String, end: i32, ink| {
                let x = end - pen.width(&text, Face::Text, SMALL);
                b.text(x, 70, text, Face::Text, SMALL, ink);
            };
            right(arrow.into(), at + 8, Ink::Muted);
            right(rate(now), at + 64, if now > 0 { Ink::Main } else { Ink::Muted });
            right(human(all), at + (col - 2).min(122), Ink::Muted); // near its rate, however wide
        }
        b.h = 78;
    }
    for t in r.warnings() {
        b.lines(pen, &t, LEFT, w - LEFT - PAD, Face::Text, Ink::Tone(Tone::Warn));
    }
    if let Some(d) = r.detail() {
        b.h += 4;
        b.detail(pen, &d, LEFT, w - LEFT - PAD);
        b.h += 6;
        for op in &mut b.ops {
            if let Op::Button { label, act, .. } = op
                && copied == Some(act)
            {
                *label = "Copied".into(); // in the room the label had
            }
        }
    }
    b.h += if b.h > 78 || (b.h > 58 && !r.active()) { 6 } else { 4 };
    b
}

/// A card that says something, with a cross to put it away.
pub fn note(d: &Detail, close: Option<Act>, w: i32, pen: &Pen) -> Block {
    let mut b = Block { h: 10, ..Block::default() };
    let room = if close.is_some() { 24 } else { 0 };
    b.detail(pen, d, PAD, w - 2 * PAD - room);
    if let Some(act) = close {
        b.icon(Rect::new(w - PAD - 16, 8, 20, 20), Icon::Close, act, "Close");
    }
    b.h += 12;
    b
}

pub fn fault(f: &Fault, close: Act, w: i32, pen: &Pen) -> Block {
    note(&explained(f, vec![]), Some(close), w, pen)
}

/// Asks what closing the window means while ports are open.
pub fn closing(ports: usize, open: usize, w: i32, pen: &Pen) -> Block {
    let title = if open > 0 {
        crate::model::connections(open, "is", "are") + "."
    } else if ports == 1 {
        "One address is switched on.".into()
    } else {
        format!("{ports} addresses are switched on.")
    };
    let quit = if open > 0 { format!("Quit and close {open}") } else { "Quit".into() };
    let d = Detail {
        title,
        text: vec!["They only work while kild-tcp runs. Your answer is remembered; the menu at the top right changes it.".into()],
        code: None,
        buttons: vec![("Keep running, minimised".into(), Look::Primary, Act::Keep), (quit, Look::Danger, Act::Quit), ("Cancel".into(), Look::Plain, Act::Stay)],
    };
    note(&d, None, w, pen)
}

/// Asks before what the window saved is deleted.
pub fn forgetting(saved: usize, w: i32, pen: &Pen) -> Block {
    let d = Detail {
        title: if saved == 1 { "Forget the saved address?".into() } else { format!("Forget {saved} saved addresses?") },
        text: vec!["Deleted from this machine, sign-ins included. What is open stays until you quit.".into()],
        code: None,
        buttons: vec![("Cancel".into(), Look::Plain, Act::Stay), ("Forget".into(), Look::Danger, Act::Forget)],
    };
    note(&d, None, w, pen)
}

pub fn news(newer: &str, download: bool, w: i32, pen: &Pen) -> Block {
    let mut b = Block { bare: true, h: 32, ..Block::default() };
    let close = Rect::new(w - PAD - 16, 6, 20, 20);
    let mut end = close.x - 6;
    if download {
        let wide = pen.width("Download", Face::Text, BODY) + 20;
        let r = Rect::new(end - wide, 4, wide, BUTTON);
        b.ops.push(Op::Button { r, label: "Download".into(), look: Look::Plain, act: Act::Download, busy: false });
        b.target(r, Act::Download, "Opens the download in your browser");
        end = r.x - 8;
    }
    let text = pen.cut(&format!("kild-tcp {newer} is out. This is {}.", version()), Face::Text, SMALL, end - PAD);
    b.text(PAD, 20, text, Face::Text, SMALL, Ink::Muted);
    b.icon(close, Icon::Close, Act::DropNews, "Close");
    b
}

pub fn empty(w: i32, pen: &Pen) -> Block {
    let mut b = Block { bare: true, h: 28, ..Block::default() };
    let text = "Copy an address in Kild (a service's Settings › Networking, Make an HTTP address next to its TCP port) and paste it above.";
    let wide = (w - 2 * PAD).min(320);
    for (t, face, size, ink) in [("Your first port is one paste away", Face::Bold, NAME, Ink::Main), (text, Face::Text, BODY, Ink::Muted)] {
        for line in pen.wrap(t, face, size, wide) {
            b.h += 18;
            b.text((w - pen.width(&line, face, size)) / 2, b.h - 4, line, face, size, ink);
        }
        b.h += 6;
    }
    b
}

/// The bar at the top, which does not scroll. Its field is the first op.
pub const HEAD: i32 = 54;

/// `ready`: there is something to add.
pub fn head(w: i32, pen: &Pen, busy: bool, ready: bool) -> Block {
    let mut b = Block { bare: true, h: HEAD, ..Block::default() };
    let dots = Rect::new(w - 12 - 24, 15, 24, 24);
    let wide = pen.width("Cancel", Face::Text, BODY).max(pen.width("Add", Face::Text, BODY)) + 24;
    let add = Rect::new(dots.x - 6 - wide, 12, wide, 30);
    b.ops.push(Op::Field { r: Rect::new(12, 12, add.x - 8 - 12, 30) });
    let look = if ready && !busy { Look::Primary } else { Look::Plain };
    let (label, act) = if busy { ("Cancel", Act::CancelAdd) } else { ("Add", Act::Add) };
    b.ops.push(Op::Button { r: add, label: label.into(), look, act: act.clone(), busy });
    b.target(add, act, "");
    b.icon(dots, Icon::Dots, Act::Menu, "Settings");
    b
}

// ---- the list ----

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum CardId {
    Closing,
    Forgetting,
    Fault,
    Notice,
    Hint,
    Empty,
    Row(u32),
    News,
}

/// A block with its place in the list, which it grows into and shrinks out of.
pub struct Card {
    pub id: CardId,
    pub block: Block,
    /// 0 to 1: how much of it is there.
    pub there: Spring,
    pub h: Spring,
    pub gone: bool,
}

impl Card {
    /// What it takes of the list now, the gap below included.
    pub fn room(&self) -> f64 {
        (self.h.at + GAP) * self.there.at.max(0.0)
    }
}

pub const GAP: f64 = 8.0;

/// Takes the new content over: known cards keep their motion, new ones come
/// in, and those that are gone stay where they were until they are closed.
pub fn merge(cards: &mut Vec<Card>, new: Vec<(CardId, Block)>, still: bool) {
    let mut old: Vec<Option<Card>> = std::mem::take(cards).into_iter().map(Some).collect();
    let order: Vec<CardId> = old.iter().flatten().map(|c| c.id).collect();
    for (id, block) in new {
        let known = old.iter_mut().find(|c| c.as_ref().is_some_and(|c| c.id == id)).and_then(Option::take);
        let h = f64::from(block.h);
        let mut c = known.unwrap_or_else(|| Card {
            id,
            block: Block::default(),
            there: Spring::at(if still { 1.0 } else { 0.0 }, Spring::list()),
            h: Spring::at(h, LIST),
            gone: false,
        });
        (c.block, c.gone, c.there.to, c.h.to) = (block, false, 1.0, h);
        cards.push(c);
    }
    for (i, c) in old.into_iter().enumerate() {
        let Some(mut c) = c else { continue };
        (c.gone, c.there.to) = (true, 0.0);
        c.block.targets.clear(); // what is leaving can't be clicked
        let after = order[..i].iter().rev().find_map(|id| cards.iter().position(|c| c.id == *id));
        cards.insert(after.map_or(0, |a| a + 1), c);
    }
}

impl Spring {
    /// For how much of a card is there: past 0 it would come back.
    fn list() -> crate::model::Pace {
        crate::model::Pace { bounce: 0.0, ..LIST }
    }
}

/// Cards with where they start, from the top of the list.
pub fn placed(cards: &[Card]) -> impl Iterator<Item = (i32, &Card)> {
    cards.iter().scan(0.0, |y, c| {
        let at = *y;
        *y += c.room();
        Some((at.round() as i32, c))
    })
}

/// How tall the list is once everything rests.
pub fn goal(cards: &[Card]) -> f64 {
    cards.iter().map(|c| (c.h.to + GAP) * c.there.to).sum()
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::model::tests::{saved, status};
    use crate::model::{Edit, Problem, Sign};
    use kild_tcp::Kind;
    use kild_tcp::address::Address;
    use kild_tcp::tunnel::State;

    fn measure(s: &str, _: Face, size: i32) -> f64 {
        s.chars().count() as f64 * f64::from(size) * 0.55
    }
    const PEN: Pen = Pen(&measure);

    fn total(cards: &[Card]) -> f64 {
        cards.iter().map(Card::room).sum()
    }

    fn a_row() -> Row {
        let mut r = Row::new(1, saved("https://a.example.com", "main db", 5432));
        r.status = status(State::Listening);
        r
    }

    fn rect(op: &Op) -> Rect {
        match op {
            Op::Text { x, y, text, face, size, .. } => Rect::new(*x, y - size, PEN.width(text, *face, *size), *size),
            Op::Dot { r, .. } | Op::Switch { r } | Op::Button { r, .. } | Op::Chip { r, .. } | Op::Icon { r, .. } | Op::Field { r } => *r,
        }
    }

    /// Nothing leaves the card, and nothing covers another.
    fn tidy(b: &Block, w: i32, what: &str) {
        let all: Vec<(Rect, &Op)> = b.ops.iter().map(|o| (rect(o), o)).collect();
        for (i, (a, op)) in all.iter().enumerate() {
            assert!(a.x >= 0 && a.x + a.w <= w && a.y >= 0 && a.y + a.h <= b.h, "{what} at {w}: {op:?} leaves a card of {}", b.h);
            for (c, other) in &all[i + 1..] {
                let apart = a.x + a.w <= c.x || c.x + c.w <= a.x || a.y + a.h <= c.y || c.y + c.h <= a.y;
                assert!(apart, "{what} at {w}: {op:?} covers {other:?}");
            }
        }
        for t in &b.targets {
            assert!(t.r.x >= 0 && t.r.x + t.r.w <= w && t.r.y + t.r.h <= b.h, "{what}: {t:?}");
        }
    }

    #[test]
    fn rows_fit_at_every_width() {
        let f = |k| Fault::new("Something went wrong with it", "Because of a reason that takes a whole line or more to tell.", "Do this about it.").kind(k);
        for w in [336, 396, 900] {
            let mut r = a_row();
            tidy(&row(&r, w, &PEN, None), w, "on");
            r.saved.name = "A name that someone made far longer than any window is wide, twice".into();
            r.traffic.sample(0.0, (999_900_000_000, 999_900_000_000));
            r.traffic.sample(1.0, (999_999_000_000, 999_999_000_000));
            r.status.as_mut().unwrap().open = 256;
            tidy(&row(&r, w, &PEN, Some(&Act::CopyLocal)), w, "long and busy");
            r.saved.bind = "2001:db8:ffff:ffff:ffff:ffff:ffff:ffff".parse().unwrap();
            r.address = Address::parse("http://db.example.com");
            r.more = true;
            r.account = Some("someone.with.a.long.name@example.com".into());
            tidy(&row(&r, w, &PEN, None), w, "unfolded with warnings");
            for state in [State::SignInNeeded(f(Kind::SignIn)), State::Down(f(Kind::Gone)), State::Failed(f(Kind::Stop))] {
                r.status = status(state);
                r.offer = Some(65535);
                tidy(&row(&r, w, &PEN, None), w, "a fault");
            }
            for opened in [true, false] {
                r.sign = Sign::Waiting { url: format!("https://a.example.com/{}", "x".repeat(200)), code: "ABCD-EFGH".into(), opened };
                tidy(&row(&r, w, &PEN, None), w, "signing in");
            }
            for field in [Field::Port, Field::Name] {
                r.edit = Some(Edit { field, problem: Some(Problem { what: "Port 5432 is taken by main db in this list.".into(), offer: Some(5433) }) });
                tidy(&row(&r, w, &PEN, None), w, "editing");
            }
            r.leaving = true;
            tidy(&row(&r, w, &PEN, None), w, "leaving");
            r.on = false;
            r.leaving = false;
            r.edit = None;
            r.more = false;
            tidy(&row(&r, w, &PEN, None), w, "off");
            for (b, what) in [
                (head(w, &PEN, false, true), "head"),
                (head(w, &PEN, true, false), "busy head"),
                (closing(3, 12, w, &PEN), "closing"),
                (forgetting(12, w, &PEN), "forgetting"),
                (fault(&f(Kind::Stop), Act::DropFault, w, &PEN), "fault"),
                (news("1.2.3-nightly.20270101", true, w, &PEN), "news"),
                (empty(w, &PEN), "empty"),
            ] {
                tidy(&b, w, what);
            }
        }
    }

    #[test]
    fn numbers_and_copying_move_nothing() {
        let mut r = a_row();
        let shape = |b: &Block| b.ops.iter().map(|o| if let Op::Text { y, .. } = o { Rect::new(0, *y, 0, 0) } else { rect(o) }).collect::<Vec<_>>();
        let before = row(&r, 396, &PEN, None);
        let ends = |b: &Block| b.ops.iter().filter(|o| matches!(o, Op::Text { size: SMALL, .. })).skip(1).map(|o| rect(o).x + rect(o).w).collect::<Vec<_>>();
        r.traffic.sample(0.0, (1, 0));
        r.traffic.sample(1.0, (123_456_789, 42_000));
        let after = row(&r, 396, &PEN, Some(&Act::CopyLocal));
        assert_eq!((shape(&before), before.h), (shape(&after), after.h));
        assert_eq!(ends(&before), ends(&after), "numbers end where they did");
        assert_eq!(before.targets, after.targets);
    }

    #[test]
    fn text() {
        assert_eq!(PEN.cut("short", Face::Text, 10, 100), "short");
        let cut = PEN.cut("überlänger als erlaubt", Face::Text, 10, 60);
        assert!(cut.ends_with('…') && PEN.width(&cut, Face::Text, 10) <= 60, "{cut}");
        assert_eq!(PEN.cut("abc", Face::Text, 10, 0), "…");
        let lines = PEN.wrap(&format!("two words https://{} end", "ü".repeat(40)), Face::Text, 10, 100);
        assert!(lines.iter().all(|l| !l.is_empty() && PEN.width(l, Face::Text, 10) <= 100), "{lines:?}");
        assert_eq!(lines[0], "two words");
        assert_eq!(lines.concat().replace(' ', ""), format!("twowordshttps://{}end", "ü".repeat(40)), "nothing is lost");
        assert_eq!(PEN.wrap("", Face::Text, 10, 100), [""]);
        assert_eq!(PEN.wrap("abc", Face::Text, 10, 1), ["a", "b", "c"], "it ends even without room");
    }

    #[test]
    fn cards_come_and_go_in_place() {
        let b = |h| Block { h, targets: vec![Target { r: Rect::default(), act: Act::More, double: false, tip: String::new() }], ..Block::default() };
        let ids = |c: &[Card]| c.iter().map(|c| c.id).collect::<Vec<_>>();
        use CardId::Row;
        let mut cards = Vec::new();
        merge(&mut cards, vec![(Row(1), b(50)), (Row(2), b(50)), (Row(3), b(50))], true);
        assert_eq!(total(&cards), 174.0, "at the start they are simply there");
        merge(&mut cards, vec![(Row(1), b(90)), (Row(3), b(50)), (Row(4), b(50))], false);
        assert_eq!(ids(&cards), [Row(1), Row(2), Row(3), Row(4)]);
        assert!(cards[1].gone && cards[1].block.targets.is_empty());
        assert_eq!(total(&cards), 174.0, "at first nothing has moved");
        let mut last = 174.0;
        for _ in 0..200 {
            for c in &mut cards {
                c.there.step(0.016, false);
                c.h.step(0.016, false);
            }
            let t = total(&cards);
            assert!((t - last).abs() < 25.0, "it jumped from {last} to {t}");
            last = t;
        }
        assert_eq!(total(&cards), goal(&cards));
        assert_eq!((cards[0].h.at, cards[1].there.at, cards[3].there.at), (90.0, 0.0, 1.0));
        // One that comes back while it leaves is the same card.
        merge(&mut cards, vec![(Row(2), b(50)), (Row(1), b(90))], false);
        assert_eq!(ids(&cards), [Row(2), Row(3), Row(4), Row(1)], "what leaves stays below what it was below");
        assert!(!cards[0].gone && cards[0].there.at == 0.0);
        merge(&mut cards, vec![], false);
        assert_eq!(cards.len(), 4);
        assert!(cards.iter().all(|c| c.gone));
    }

    #[test]
    fn placing() {
        let mut cards = Vec::new();
        merge(&mut cards, (0..50).map(|i| (CardId::Row(i), row(&a_row(), 396, &PEN, None))).collect(), true);
        let tops: Vec<i32> = placed(&cards).map(|(y, _)| y).collect();
        assert_eq!((tops[0], tops[1], tops[49]), (0, 90, 49 * 90));
    }
}
