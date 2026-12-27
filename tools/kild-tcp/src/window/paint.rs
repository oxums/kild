//! Draws cards with FLTK. The colours are Kild's (web/src/styles/app.css and
//! themes.css), as far as solid colours go: FLTK has no transparency, so what
//! fades is mixed with what is behind it.

use crate::model::{Act, Look, Tone};
use crate::view::{Block, Face, Icon, Ink, Op, Rect};
use fltk::draw;
use fltk::enums::{Color, Font};

#[derive(Clone, Copy, Debug)]
pub struct Palette {
    pub bg: u32,
    pub card: u32,
    pub line: u32,
    pub field: u32,
    pub button: u32,
    pub track: u32,
    pub knob: u32,
    pub fg: u32,
    pub muted: u32,
    pub accent: u32,
    pub on_accent: u32,
    good: u32,
    warn: u32,
    pub bad: u32,
    off: u32,
}

pub const DARK: Palette = Palette {
    bg: 0x17_17_18,
    card: 0x1f_1f_21,
    line: 0x31_31_33,
    field: 0x26_26_28,
    button: 0x2e_2e_31,
    track: 0x3d_3d_42,
    knob: 0xf4_f4_f5,
    fg: 0xf4_f4_f5,
    muted: 0xa1_a1_a8,
    accent: 0x4d_94_f5,
    on_accent: 0x0b_16_26,
    good: 0x5e_d3_7f,
    warn: 0xf5_c4_51,
    bad: 0xf2_6b_6b,
    off: 0x6b_6b_73,
};

pub const LIGHT: Palette = Palette {
    bg: 0xf3_f3_f5,
    card: 0xff_ff_ff,
    line: 0xe2_e2_e6,
    field: 0xff_ff_ff,
    button: 0xec_ec_f0,
    track: 0xd0_d0_d6,
    knob: 0xff_ff_ff,
    fg: 0x18_18_1b,
    muted: 0x52_52_5a,
    accent: 0x2e_5d_9e,
    on_accent: 0xff_ff_ff,
    good: 0x3a_87_50,
    warn: 0x85_66_1f,
    bad: 0x9c_42_42,
    off: 0x9a_9a_a2,
};

impl Palette {
    fn tone(&self, t: Tone) -> u32 {
        match t {
            Tone::Off => self.off,
            Tone::Busy => self.accent,
            Tone::Good => self.good,
            Tone::Warn => self.warn,
            Tone::Bad => self.bad,
        }
    }

    fn ink(&self, i: Ink) -> u32 {
        match i {
            Ink::Main => self.fg,
            Ink::Muted => self.muted,
            Ink::Tone(t) => self.tone(t),
        }
    }
}

/// a at 0, b at 1. A spring that overshoots stays within both.
pub fn mix(a: u32, b: u32, t: f64) -> u32 {
    let t = t.clamp(0.0, 1.0);
    [16, 8, 0].iter().fold(0, |c, s| {
        let (x, y) = (f64::from(a >> s & 0xff), f64::from(b >> s & 0xff));
        c | ((x + (y - x) * t).round() as u32) << s
    })
}

pub fn color(c: u32) -> Color {
    Color::from_hex(c)
}

pub const TEXT: Font = Font::Helvetica;
pub const BOLD: Font = Font::HelveticaBold;
pub const MONO: Font = Font::Courier;

/// The system's own fonts instead of FLTK's defaults of the nineties. Their
/// digits all have the same width.
pub fn fonts() {
    if cfg!(windows) {
        // FLTK takes a style letter before the name: a space for regular.
        Font::set_font(TEXT, " Segoe UI");
        Font::set_font(BOLD, " Segoe UI Semibold");
        Font::set_font(MONO, " Consolas");
    } else if cfg!(target_os = "macos") {
        Font::set_font(MONO, "Menlo-Regular");
    }
}

fn font(f: Face) -> Font {
    match f {
        Face::Text => TEXT,
        Face::Bold => BOLD,
        Face::Mono => MONO,
    }
}

pub fn measure(s: &str, face: Face, size: i32) -> f64 {
    draw::set_font(font(face), size);
    draw::width(s)
}

fn disc(x: i32, y: i32, d: i32, c: u32) {
    draw::set_draw_color(color(c));
    draw::draw_pie(x, y, d, d, 0.0, 360.0);
}

/// A filled rectangle with round corners. On Windows only FLTK's arcs are
/// smooth, not its polygons, so the corners are discs; those spread half a
/// pixel beyond their box, which the clip cuts off.
pub fn round(r: Rect, radius: i32, c: u32) {
    if r.w <= 0 || r.h <= 0 {
        return;
    }
    let q = radius.min(r.w / 2).min(r.h / 2);
    if r.w == r.h && r.w == 2 * q {
        return disc(r.x, r.y, r.w, c); // clipped it would look square
    }
    draw::push_clip(r.x, r.y, r.w, r.h);
    for d in corners(r, q) {
        disc(d.x, d.y, d.w, c);
    }
    draw::draw_rect_fill(r.x + q, r.y, r.w - 2 * q, r.h, color(c));
    draw::draw_rect_fill(r.x, r.y + q, r.w, r.h - 2 * q, color(c));
    draw::pop_clip();
}

/// The discs in the corners of a rectangle; none where it is too thin for any, as a card is at the
/// end of leaving. On Linux FLTK hands cairo a circle's size as a scale, and cairo draws nothing
/// more in that window, ever, after a scale of zero.
fn corners(r: Rect, q: i32) -> impl Iterator<Item = Rect> {
    let (d, right, low) = (2 * q, r.x + r.w - 2 * q, r.y + r.h - 2 * q);
    [(r.x, r.y), (right, r.y), (r.x, low), (right, low)].into_iter().map(move |(x, y)| Rect::new(x, y, d, d)).filter(|c| c.w > 0)
}

fn inset(r: Rect, by: i32) -> Rect {
    Rect::new(r.x + by, r.y + by, r.w - 2 * by, r.h - 2 * by)
}

fn middle(text: &str, r: Rect, face: Face, size: i32, c: u32) {
    draw::set_font(font(face), size);
    draw::set_draw_color(color(c));
    let x = r.x + (r.w - draw::width(text).ceil() as i32) / 2;
    draw::draw_text_n(text, x, r.y + (r.h + draw::height()) / 2 - draw::descent());
}

/// How something that can be clicked is touched at the moment.
#[derive(Clone, Copy, Debug, Default)]
pub struct Touch {
    /// 0 to 1.
    pub hover: f64,
    pub press: bool,
    /// The keyboard is on it.
    pub focus: bool,
}

/// What a card needs to know beyond its block.
pub struct Now<'a> {
    pub touch: &'a dyn Fn(&Act) -> Touch,
    /// Where the switch is, 0 to 1 and a little beyond.
    pub knob: f64,
    /// Seconds, for what turns.
    pub time: f64,
    /// 0 to 1: how much of the card is there.
    pub there: f64,
}

/// A circle that fills up and empties, over and over.
fn filling(r: Rect, c: u32, back: u32, time: f64) {
    disc(r.x, r.y, r.w, mix(back, c, 0.25));
    let t = (time * 1.4).fract();
    let turn = |t: f64| 90.0 - 360.0 * (t * std::f64::consts::PI / 2.0).sin();
    let (from, to) = if t < 0.6 { (90.0, turn(t / 0.6)) } else { (turn((t - 0.6) / 0.4), -270.0) };
    if from - to > 1.0 {
        draw::set_draw_color(color(c));
        draw::draw_pie(r.x, r.y, r.w, r.h, to, from);
    }
}

pub fn card(p: &Palette, r: Rect) {
    round(r, 10, p.line);
    round(inset(r, 1), 9, p.card);
}

/// Draws a block with its corner at x, y.
pub fn block(p: &Palette, b: &Block, x: i32, y: i32, now: &Now) {
    let back = if b.bare { p.bg } else { p.card };
    let fade = |c: u32| mix(back, c, now.there);
    let at = |r: &Rect| Rect::new(r.x + x, r.y + y, r.w, r.h);
    let ring = |r: Rect, radius: i32, t: Touch| {
        if t.focus {
            round(inset(r, -3), radius + 3, fade(p.accent));
            round(inset(r, -1), radius + 1, back);
        }
    };
    for op in &b.ops {
        match op {
            Op::Text { x: tx, y: ty, text, face, size, ink } => {
                draw::set_font(font(*face), *size);
                draw::set_draw_color(color(fade(p.ink(*ink))));
                draw::draw_text_n(text, x + tx, y + ty);
            }
            Op::Dot { r, tone: Tone::Busy } => filling(at(r), fade(p.accent), back, now.time),
            Op::Dot { r, tone } => {
                let r = at(r);
                disc(r.x, r.y, r.w, fade(p.tone(*tone)));
            }
            Op::Switch { r } => {
                let (r, t) = (at(r), (now.touch)(&Act::Toggle));
                ring(r, 10, t);
                let on = mix(p.good, p.fg, 0.1 * t.hover);
                round(r, 10, fade(mix(mix(p.track, p.fg, 0.12 * t.hover), on, now.knob)));
                // Pressed, the knob stretches towards where it will go.
                let d = r.h - 4;
                let wide = d + if t.press { 4 } else { 0 };
                let room = f64::from(r.w - 4 - wide);
                let left = r.x + 2 + (now.knob.clamp(-0.08, 1.08) * room).round() as i32;
                round(Rect::new(left, r.y + 2, wide, d), d / 2, fade(p.knob));
            }
            Op::Button { r, label, look, act, busy } => {
                let (r, t) = (at(r), (now.touch)(act));
                ring(r, 7, t);
                let (fill, ink) = match look {
                    Look::Primary => (p.accent, p.on_accent),
                    Look::Plain => (p.button, p.fg),
                    Look::Danger => (mix(p.button, p.bad, 0.18), p.bad),
                };
                let fill = mix(fill, p.fg, if t.press { 0.2 } else { 0.1 * t.hover });
                round(if t.press { inset(r, 1) } else { r }, 7, fade(fill));
                // Under the mouse it says what a click does.
                if *busy && t.hover < 0.5 {
                    let d = 10;
                    filling(Rect::new(r.x + (r.w - d) / 2, r.y + (r.h - d) / 2, d, d), fade(p.accent), fade(fill), now.time);
                } else {
                    middle(label, r, Face::Text, crate::view::BODY, fade(ink));
                }
            }
            Op::Chip { r, text, act } => {
                let (r, t) = (at(r), (now.touch)(act));
                ring(r, 6, t);
                let fill = mix(back, p.fg, if t.press { 0.2 } else { 0.05 + 0.07 * t.hover });
                round(r, 6, fade(fill));
                middle(text, r, Face::Mono, crate::view::BODY, fade(p.fg));
            }
            Op::Icon { r, icon, act } => {
                let (r, t) = (at(r), (now.touch)(act));
                ring(r, 6, t);
                round(r, 6, fade(mix(back, p.fg, if t.press { 0.2 } else { 0.1 * t.hover })));
                sign(*icon, r, fade(mix(p.muted, p.fg, t.hover)));
            }
            Op::Field { r } => {
                let r = at(r);
                round(r, 7, fade(p.line));
                round(inset(r, 1), 6, fade(p.field));
            }
        }
    }
}

fn sign(icon: Icon, r: Rect, c: u32) {
    use fltk::draw::LineStyle;
    let (x, y) = (r.x + r.w / 2, r.y + r.h / 2);
    draw::set_draw_color(color(c));
    match icon {
        Icon::Dots => (-1..=1).for_each(|i| disc(x - 1 + 5 * i, y - 1, 3, c)),
        Icon::Fold(open) => {
            draw::set_line_style(LineStyle::Solid, 2);
            let d = if open { -2 } else { 2 };
            draw::draw_line(x - 4, y - d, x, y + d);
            draw::draw_line(x, y + d, x + 4, y - d);
        }
        Icon::Close => {
            draw::set_line_style(LineStyle::Solid, 2);
            draw::draw_line(x - 3, y - 3, x + 3, y + 3);
            draw::draw_line(x - 3, y + 3, x + 3, y - 3);
        }
        Icon::Pencil => {
            draw::set_line_style(LineStyle::Solid, 2);
            draw::draw_line(x - 3, y + 2, x + 3, y - 4);
            draw::draw_line(x - 4, y + 5, x + 4, y + 5);
        }
    }
    draw::set_line_style(LineStyle::Solid, 0);
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::model::Row;
    use crate::model::tests::{saved, status};
    use crate::view::{self, Pen};
    use fltk::prelude::*;
    use fltk::surface::ImageSurface;
    use kild_tcp::tunnel::State;
    use kild_tcp::{Fault, Kind};

    #[test]
    fn mixing() {
        assert_eq!((mix(0x10_20_30, 0xff_ff_ff, 0.0), mix(0x10_20_30, 0xf0_e0_d0, 1.0)), (0x10_20_30, 0xf0_e0_d0));
        assert_eq!((mix(0, 0xff_ff_ff, 0.5), mix(0, 0xff_00_00, 7.0)), (0x80_80_80, 0xff_00_00));
    }

    #[test]
    fn a_thin_card_has_no_empty_discs() {
        for (h, discs) in [(1, 0), (2, 4), (3, 4), (40, 4)] {
            let r = Rect::new(12, 60, 396, h);
            let all: Vec<Rect> = corners(r, 10.min(h / 2)).collect();
            assert_eq!(all.len(), discs, "a card {h} high");
            assert!(all.iter().all(|c| c.w > 0 && c.h > 0 && c.y >= r.y && c.y + c.h <= r.y + h), "{all:?}");
        }
    }

    /// Draws every kind of card into a picture in memory; no window opens.
    /// With KILD_TCP_PICTURES=<directory> the pictures are kept, as PPM.
    #[test]
    // Without a display Linux has nothing to draw with, and AppKit wants the main thread.
    #[cfg_attr(not(windows), ignore = "needs a display and the main thread")]
    fn everything_draws() {
        let _app = fltk::app::App::default();
        fonts();
        let pen = Pen(&measure);
        let f = |k| Fault::new("Port 5432 is in use on this machine", "Another program listens there.", "x --port 5433").kind(k);
        let mut rows = Vec::new();
        for (i, (name, state)) in [
            ("main db", State::Listening),
            ("cache", State::Opening),
            ("a very long name that does not fit into the window at all", State::Down(f(Kind::Retry))),
            ("broker", State::Failed(f(Kind::Stop))),
            ("private", State::SignInNeeded(Fault::new("Sign in first", "This service lets in only people its access policy names.", "").kind(Kind::SignIn))),
        ]
        .into_iter()
        .enumerate()
        {
            let mut r = Row::new(i as u32, saved("https://pg-7k2xq6ab.apps.example.com", name, 5432 + i as u16));
            r.status = status(state);
            r.traffic.sample(0.0, (0, 0));
            r.traffic.sample(1.0, (12_400, 1_230_000));
            r.offer = Some(5435);
            rows.push(r);
        }
        rows[0].status.as_mut().unwrap().open = 3;
        rows[0].more = true;
        rows[1].saved.bind = "0.0.0.0".parse().unwrap();
        rows.push(Row::new(9, saved("https://pg-7k2xq6ab.apps.example.com", "off", 1883)));
        rows.last_mut().unwrap().switch(false);
        rows.last_mut().unwrap().knob.at = 0.0;

        for (name, p, w) in [("dark", DARK, 420), ("light", LIGHT, 420), ("narrow", DARK, 360)] {
            let inner = w - 24;
            let mut blocks = vec![view::closing(2, 3, inner, &pen)];
            blocks.extend(rows.iter().map(|r| view::row(r, inner, &pen, None)));
            blocks.push(view::forgetting(2, inner, &pen));
            blocks.push(view::news("1.4.0", true, inner, &pen));
            blocks.push(view::empty(inner, &pen));
            let h = view::HEAD + blocks.iter().map(|b| b.h + 8).sum::<i32>();
            let s = ImageSurface::new(w, h, false);
            ImageSurface::push_current(&s);
            draw::draw_rect_fill(0, 0, w, h, color(p.bg));
            let touch = |a: &Act| Touch { hover: 0.0, press: false, focus: *a == Act::EditPort };
            let mut y = 0;
            for (i, b) in std::iter::once(view::head(w, &pen, false, true)).chain(blocks).enumerate() {
                let x = if i == 0 { 0 } else { 12 };
                if !b.bare {
                    card(&p, Rect::new(x, y, inner, b.h));
                }
                block(&p, &b, x, y, &Now { touch: &touch, knob: if i == 7 { 0.0 } else { 1.0 }, time: 0.3, there: 1.0 });
                y += b.h + if i == 0 { 0 } else { 8 };
            }
            let img = s.image().unwrap();
            ImageSurface::pop_current();
            let data = img.to_rgb_data();
            assert_eq!(data.len(), (w * h * 3) as usize);
            let px = |x: i32, y: i32| data[((y * w + x) * 3) as usize..][..3].to_vec();
            assert_eq!(px(1, h - 1), [(p.bg >> 16) as u8, (p.bg >> 8) as u8, p.bg as u8]);
            assert_eq!(px(16, view::HEAD + 20), [(p.card >> 16) as u8, (p.card >> 8) as u8, p.card as u8]);
            if let Some(dir) = std::env::var_os("KILD_TCP_PICTURES") {
                let mut out = format!("P6 {w} {h} 255\n").into_bytes();
                out.extend(&data);
                std::fs::write(std::path::Path::new(&dir).join(format!("{name}.ppm")), out).unwrap();
            }
        }
    }
}
