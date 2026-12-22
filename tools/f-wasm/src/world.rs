//! Kild's own world, `kild:function` (wit/kild-function): a component that
//! exports `schedule` or `queue` gets its schedules and queue batches as typed
//! calls instead of HTTP requests. The Go side knows nothing of it: it sends
//! the same signed POST either way, and what comes back has the same form.

use crate::engine::Host;
use bytes::Bytes;
use http::Response;
use serde::Deserialize;
use serde_json::value::RawValue;
use std::fmt::{self, Write as _};
use wasmtime::component::types::{ComponentFunc, ComponentItem, Type};
use wasmtime::component::{Component, ComponentExportIndex, ComponentType, Instance, Lower};
use wasmtime::{Engine, Store};

const PACKAGE: &str = "kild:function/";
/// The version this runner has: major, minor, patch.
const VERSION: [u64; 3] = [0, 1, 0];
const SCHEDULED: &str = "func(event: record { cron: string, scheduled-at: u64 }) -> result<_, string>";
const QUEUE: &str = "func(batch: record { queue: string, messages: list<record { id: string, body: string, attempts: u32, sent-at: u64 }> }) -> result<list<string>, string>";

/// The typed functions a component exports.
#[derive(Clone, Default)]
pub struct World {
    pub schedule: Option<ComponentExportIndex>,
    pub queue: Option<ComponentExportIndex>,
}

impl World {
    /// Finds them, and refuses what this runner could not call later.
    pub fn of(engine: &Engine, component: &Component) -> Result<World, String> {
        let mut world = World::default();
        for (name, item) in component.component_type().exports(engine) {
            let Some(rest) = name.strip_prefix(PACKAGE) else { continue };
            let (interface, version) = rest.split_once('@').unwrap_or((rest, "no version"));
            let ours = VERSION.map(|n| n.to_string()).join(".");
            if !serves(version) {
                return Err(format!(
                    "the component is built for {PACKAGE}{interface} {version} and this runner has {ours}: update Kild if yours is newer, or build the component with the kild-function WIT files of {ours}"
                ));
            }
            let (func, want, slot) = match interface {
                "schedule" => ("scheduled", SCHEDULED, &mut world.schedule),
                "queue" => ("queue", QUEUE, &mut world.queue),
                _ => {
                    return Err(format!(
                        "the component exports {name}, which kild:function {ours} does not have: it has schedule and queue. Take that export out of its world"
                    ));
                }
            };
            let got = match &item.ty {
                ComponentItem::ComponentInstance(i) => match i.get_export(engine, func).map(|e| e.ty) {
                    Some(ComponentItem::ComponentFunc(f)) => signature(&f),
                    _ => "nothing".into(),
                },
                _ => "something that is no interface".into(),
            };
            if got != want {
                return Err(format!(
                    "the component exports {name} with another {func}() than Kild calls. It must be `{want}`, and the component has `{got}`. Generate its bindings again from Kild's wit/kild-function files"
                ));
            }
            *slot = component.get_export_index(None, name).and_then(|i| component.get_export_index(Some(&i), func));
        }
        Ok(world)
    }
}

/// Whether a component of this version runs here: the same 0.x, not newer.
fn serves(version: &str) -> bool {
    let parts: Option<Vec<u64>> = version.split('.').map(|p| p.parse().ok()).collect();
    matches!(parts.as_deref(), Some([major, minor, patch])
        if [*major, *minor] == VERSION[..2] && *patch <= VERSION[2])
}

/// A function's type as WIT, with its records written out. It stops far beyond
/// what Kild calls: a small component can describe a type of many gigabytes.
fn signature(f: &ComponentFunc) -> String {
    let mut out = Short(String::new());
    match func(f, &mut out) {
        Ok(()) => out.0,
        Err(_) => "a much longer type".into(),
    }
}

struct Short(String);

impl fmt::Write for Short {
    fn write_str(&mut self, s: &str) -> fmt::Result {
        if self.0.len() + s.len() > 1024 {
            return Err(fmt::Error);
        }
        self.0.push_str(s);
        Ok(())
    }
}

fn func(f: &ComponentFunc, out: &mut Short) -> fmt::Result {
    out.write_str(if f.async_() { "async func(" } else { "func(" })?;
    fields(f.params(), out)?;
    out.write_str(")")?;
    if let Some(ty) = f.results().next() {
        out.write_str(" -> ")?;
        wit(&ty, out)?;
    }
    Ok(())
}

fn fields<'a>(all: impl Iterator<Item = (&'a str, Type)>, out: &mut Short) -> fmt::Result {
    for (i, (name, ty)) in all.enumerate() {
        write!(out, "{}{name}: ", if i > 0 { ", " } else { "" })?;
        wit(&ty, out)?;
    }
    Ok(())
}

fn wit(ty: &Type, out: &mut Short) -> fmt::Result {
    let mut around = |name: &str, all: &[Option<Type>]| {
        write!(out, "{name}<")?;
        for (i, ty) in all.iter().enumerate() {
            out.write_str(if i > 0 { ", " } else { "" })?;
            match ty {
                Some(ty) => wit(ty, out)?,
                None => out.write_str("_")?,
            }
        }
        out.write_str(">")
    };
    match ty {
        Type::List(l) => return around("list", &[Some(l.ty())]),
        Type::Option(o) => return around("option", &[Some(o.ty())]),
        Type::Result(r) => return around("result", &[r.ok(), r.err()]),
        Type::Record(r) => {
            out.write_str("record { ")?;
            fields(r.fields().map(|f| (f.name, f.ty)), out)?;
            return out.write_str(" }");
        }
        _ => {}
    }
    out.write_str(match ty {
        Type::Bool => "bool",
        Type::S8 => "s8",
        Type::U8 => "u8",
        Type::S16 => "s16",
        Type::U16 => "u16",
        Type::S32 => "s32",
        Type::U32 => "u32",
        Type::S64 => "s64",
        Type::U64 => "u64",
        Type::Float32 => "f32",
        Type::Float64 => "f64",
        Type::Char => "char",
        Type::String => "string",
        Type::Tuple(_) => "tuple",
        Type::Variant(_) => "variant",
        Type::Enum(_) => "enum",
        Type::Flags(_) => "flags",
        _ => "another type",
    })
}

/// What a call is for, once its function has a typed export for it.
pub enum Typed {
    Schedule(ComponentExportIndex),
    Queue(ComponentExportIndex),
}

#[derive(ComponentType, Lower, Deserialize)]
#[component(record)]
struct Event {
    cron: String,
    #[component(name = "scheduled-at")]
    #[serde(rename = "scheduledTime")]
    scheduled_at: u64,
}

#[derive(ComponentType, Lower)]
#[component(record)]
struct Message {
    id: String,
    body: String,
    attempts: u32,
    #[component(name = "sent-at")]
    sent_at: u64,
}

#[derive(ComponentType, Lower)]
#[component(record)]
struct Batch {
    queue: String,
    messages: Vec<Message>,
}

/// What core/functions/triggers.go sends for a batch. A message's body goes on
/// as the JSON it is.
#[derive(Deserialize)]
struct Posted<'a> {
    queue: String,
    #[serde(borrow)]
    messages: Vec<PostedMessage<'a>>,
}

#[derive(Deserialize)]
struct PostedMessage<'a> {
    id: String,
    #[serde(borrow)]
    body: &'a RawValue,
    attempts: u32,
    timestamp: u64,
}

/// An error in words of its own: the function's, or one about its call.
#[derive(Debug)]
pub struct Said(pub String);

impl fmt::Display for Said {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(&self.0)
    }
}

impl std::error::Error for Said {}

fn unreadable(e: &serde_json::Error) -> Said {
    Said(format!("the runner cannot read what it was sent for this call ({e}): kild and f-wasm must be of one release"))
}

/// Calls the typed export with what the request's body says, and answers the
/// way the function would have over HTTP.
pub async fn call(
    store: &mut Store<Host>,
    instance: &Instance,
    typed: Typed,
    body: &[u8],
) -> wasmtime::Result<Response<Bytes>> {
    let (status, body) = match typed {
        Typed::Schedule(at) => {
            let event: Event = serde_json::from_slice(body).map_err(|e| unreadable(&e))?;
            let f = instance.get_typed_func::<(Event,), (Result<(), String>,)>(&mut *store, at)?;
            let (done,) = f.call_async(&mut *store, (event,)).await?;
            done.map_err(|why| Said(format!("scheduled() answered with an error: {why}")))?;
            (204, Bytes::new())
        }
        Typed::Queue(at) => {
            let posted: Posted = serde_json::from_slice(body).map_err(|e| unreadable(&e))?;
            let messages = posted.messages.into_iter().map(|m| Message {
                id: m.id,
                body: m.body.get().into(),
                attempts: m.attempts,
                sent_at: m.timestamp,
            });
            let batch = Batch { queue: posted.queue, messages: messages.collect() };
            let f = instance.get_typed_func::<(Batch,), (Result<Vec<String>, String>,)>(&mut *store, at)?;
            let (done,) = f.call_async(&mut *store, (batch,)).await?;
            let retry = done.map_err(|why| Said(format!("queue() answered with an error: {why}")))?;
            (200, serde_json::json!({ "retry": retry }).to_string().into())
        }
    };
    let res = Response::builder().status(status).header(http::header::CONTENT_TYPE, "application/json");
    Ok(res.body(body)?)
}

#[cfg(test)]
mod tests {
    #[test]
    fn only_this_minor_version_and_no_newer_one() {
        assert!(super::serves("0.1.0"));
        for v in ["0.1.1", "0.2.0", "1.1.0", "0.0.9", "0.1", "0.1.0-rc.1", "no version", ""] {
            assert!(!super::serves(v), "{v}");
        }
    }
}
