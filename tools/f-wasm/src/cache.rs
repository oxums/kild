//! Compiled code that comes from another runner (docs/10, "A shared compile
//! cache"). It is native code and loading it is running it with this process's
//! rights, so nothing here believes a file: Kild's server signs what its own
//! machine compiled, together with the component it was compiled from and the
//! target it was compiled for, and the signature is checked over the very bytes
//! that are then loaded.

use crate::config::{Compiled, Sandbox};
use crate::engine::{native, one_line, recognise, tuned};
use crate::{WASMTIME, sandbox, sign};
use ring::digest::{Context, SHA256, digest};
use ring::signature::{ED25519, UnparsedPublicKey};
use serde::Deserialize;
use std::hash::{Hash, Hasher};
use std::io::{BufRead, Read, Write};
use wasmtime::{Engine, Precompiled};

/// The first line of what is signed: another format gets another name.
const FORMAT: &str = "kild-wasm-compiled-v1";

/// What decides about compiled code besides the processor and the version.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Settings {
    pub wasi03: bool,
    pub fuel: bool,
    /// Memory slots of this size with bounds checks (engine::engine); None:
    /// the full 4 GiB.
    pub slot: Option<u64>,
}

impl Settings {
    /// The name of code that loads here with these settings, such as
    /// "fuel.slot134217728.<64 hex>": the settings, for whoever is to compile it,
    /// and a hash of all Wasmtime compares: its version, its settings and the
    /// features of this processor.
    pub fn target(self) -> Result<String, String> {
        self.name(&self.engine()?)
    }

    /// The settings `engine` was built with (engine::engine), found by comparing:
    /// a name that a process with the same settings does not get as well would
    /// be of no use.
    pub fn found(engine: &Engine, wasi03: bool, fuel: bool, slot: u64) -> Option<(Settings, String)> {
        [None, Some(slot)].into_iter().find_map(|slot| {
            let settings = Settings { wasi03, fuel, slot };
            let name = settings.name(engine).ok()?;
            (settings.target().ok()? == name).then_some((settings, name))
        })
    }

    fn engine(self) -> Result<Engine, String> {
        Engine::new(&tuned(self)).map_err(|e| format!("Wasmtime did not start: {}", one_line(&e)))
    }

    fn name(self, engine: &Engine) -> Result<String, String> {
        let mut hash = Sha256(Context::new(&SHA256));
        engine.precompile_compatibility_hash().hash(&mut hash);
        // Its own hash has the version we give it, which is the patch release.
        (WASMTIME, std::env::consts::ARCH, std::env::consts::OS).hash(&mut hash);
        let mut name = String::new();
        if self.wasi03 {
            name += "wasi03.";
        }
        if self.fuel {
            name += "fuel.";
        }
        if let Some(bytes) = self.slot {
            name += &format!("slot{bytes}.");
        }
        Ok(name + &sign::hex(hash.0.finish().as_ref()))
    }

    /// The settings a target's name begins with. Whether this machine is of
    /// that target shows only when its own name comes out the same.
    fn of(target: &str) -> Option<Settings> {
        let mut found = Settings { wasi03: false, fuel: false, slot: None };
        let (settings, _) = target.rsplit_once('.').unwrap_or(("", target));
        for word in settings.split('.').filter(|w| !w.is_empty()) {
            match word {
                "wasi03" => found.wasi03 = true,
                "fuel" => found.fuel = true,
                _ => found.slot = Some(word.strip_prefix("slot")?.parse().ok()?),
            }
        }
        Some(found)
    }
}

/// SHA-256 as a Hasher: std's own has 64 bits and may change with the compiler.
struct Sha256(Context);

impl Hasher for Sha256 {
    fn write(&mut self, bytes: &[u8]) {
        self.0.update(bytes);
    }
    fn finish(&self) -> u64 {
        unreachable!("only the whole digest is used")
    }
}

/// What the server signs: no part can contain a line feed.
fn signed(component: &str, target: &str, digest: &str, size: usize) -> String {
    format!("{FORMAT}\n{component}\n{target}\n{digest}\n{size}")
}

/// Reads compiled code and makes sure that it is the server's, from this very
/// component and for this very target. The bytes returned are the ones that
/// were checked: the file is not read again. None: it is not there, which is
/// nothing to tell.
pub fn read(c: &Compiled, component: &str, target: &str) -> Result<Option<Vec<u8>>, String> {
    if c.target != target {
        return Err("it was compiled for another processor, version or settings".into());
    }
    let bytes = match std::fs::read(&c.path) {
        Ok(bytes) => bytes,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(None),
        Err(e) => return Err(format!("it cannot be read: {e}")),
    };
    let found = format!("sha256:{}", sign::hex(digest(&SHA256, &bytes).as_ref()));
    let (Some(key), Some(signature)) = (sign::unhex(&c.key), sign::unhex(&c.signature)) else {
        return Err("its signature is not one".into());
    };
    UnparsedPublicKey::new(&ED25519, key)
        .verify(signed(component, target, &found, bytes.len()).as_bytes(), &signature)
        .map_err(|_| "its signature by Kild's server does not match: the file was changed, or somebody else made it")?;
    if Engine::detect_precompiled(&bytes) != Some(Precompiled::Component) {
        return Err("it is not a compiled component".into());
    }
    Ok(Some(bytes))
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
struct Order {
    target: String,
    max_bytes: u64,
    memory_bytes: u64,
    threads: usize,
    sandbox: Sandbox,
}

/// `f-wasm precompile`: a line of JSON and then a component on stdin, its
/// compiled code on stdout. In a process of its own, which runs no function,
/// knows no secret, and gives up files, sockets and most memory before it reads
/// the component: what one project uploads is compiled here for all runners.
pub fn precompile() -> Result<(), String> {
    let mut stdin = std::io::stdin().lock();
    let mut first = String::new();
    stdin.read_line(&mut first).map_err(|e| format!("reading the order: {e}"))?;
    let order: Order = serde_json::from_str(&first).map_err(|e| {
        format!(
            "the order on stdin does not match this f-wasm ({}): {e}. Kild starts this program itself",
            crate::VERSION
        )
    })?;
    // SAFETY: no other thread runs yet.
    unsafe { std::env::set_var("RAYON_NUM_THREADS", order.threads.max(1).to_string()) };
    let fix = "set sandbox to best-effort in the runner's settings if only you deploy functions here";
    for warning in sandbox::component(order.sandbox, false, order.memory_bytes, fix)? {
        eprintln!("{warning}");
    }

    let settings = Settings::of(&order.target).ok_or("the target has settings this f-wasm does not know")?;
    let engine = settings.engine()?;
    if settings.name(&engine)? != order.target {
        return Err("this machine is of another target: other processor features, or another f-wasm".into());
    }
    let mut bytes = Vec::new();
    stdin
        .take(order.max_bytes.saturating_add(1))
        .read_to_end(&mut bytes)
        .map_err(|e| format!("reading the component: {e}"))?;
    if bytes.len() as u64 > order.max_bytes {
        return Err(format!(
            "the component is over {} bytes (maxArtifactBytes in the runner's settings)",
            order.max_bytes
        ));
    }
    if native(&bytes) {
        return Err("this file is compiled already".into());
    }
    recognise(&bytes)?;
    let compiled =
        engine.precompile_component(&bytes).map_err(|e| format!("the component does not compile: {}", one_line(&e)))?;
    let mut out = std::io::stdout().lock();
    out.write_all(&compiled).and_then(|()| out.flush()).map_err(|e| format!("writing the compiled code: {e}"))
}

#[cfg(test)]
mod tests {
    use super::*;

    /// The same compiler and settings for a processor with nothing but the
    /// architecture's oldest instructions.
    #[test]
    fn other_processor_features_are_another_target() {
        let settings = Settings { wasi03: false, fuel: false, slot: None };
        let system = if cfg!(windows) { "pc-windows-msvc" } else { "unknown-linux-gnu" };
        let name = |features: &str| {
            let mut c = tuned(settings);
            c.target(&format!("{}-{system}", std::env::consts::ARCH)).unwrap();
            if !features.is_empty() {
                // SAFETY: nothing is compiled or run with it.
                unsafe { c.cranelift_flag_enable(features) };
            }
            settings.name(&Engine::new(&c).unwrap()).unwrap()
        };
        let feature = if cfg!(target_arch = "x86_64") { "has_sse41" } else { "has_lse" };
        assert_ne!(name(""), name(feature));
        assert_eq!(name(""), name(""));
    }

    #[test]
    fn a_target_names_its_settings_and_everything_that_was_compiled_in() {
        let mut names = std::collections::HashSet::new();
        for wasi03 in [false, true] {
            for fuel in [false, true] {
                for slot in [None, Some(64 << 20), Some(128 << 20)] {
                    let settings = Settings { wasi03, fuel, slot };
                    let name = settings.target().unwrap();
                    assert_eq!(name, settings.target().unwrap(), "the same twice");
                    assert_eq!(Settings::of(&name), Some(settings), "{name}");
                    assert!(names.insert(name.rsplit('.').next().unwrap().to_string()), "{name} is there already");
                }
            }
        }
        for not in ["gc.00", "slot.00", "slotx.00"] {
            assert_eq!(Settings::of(not), None, "{not}");
        }
    }
}
