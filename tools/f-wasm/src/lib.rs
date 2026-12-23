//! f-wasm runs Kild's WebAssembly functions (docs/10, "WASM functions"). The Go
//! component plugins/function/wasm starts one per node and talks to it over
//! stdin and stdout (control.rs); calls arrive over HTTP (server.rs).
//!
//! Every project's functions share this process, so Wasmtime is the wall
//! between them: nothing here may let one function's failure, output or
//! appetite reach another.

pub mod cache;
pub mod call;
pub mod component;
pub mod config;
pub mod control;
pub mod data_api;
pub mod egress;
pub mod engine;
pub mod held;
pub mod limits;
pub mod logs;
pub mod result;
pub mod reuse;
pub mod sandbox;
pub mod server;
pub mod sign;
pub mod spin;
pub mod world;

macro_rules! wasmtime_version {
    () => {
        "48.0.12"
    };
}
pub const WASMTIME: &str = wasmtime_version!();
/// This runner and the Wasmtime it is built with.
pub const VERSION: &str = concat!(env!("CARGO_PKG_VERSION"), " (Wasmtime ", wasmtime_version!(), ")");

/// The first `max` bytes of a text, or fewer: no character is split.
pub fn cut(text: &str, max: usize) -> &str {
    let mut end = text.len().min(max);
    while !text.is_char_boundary(end) {
        end -= 1;
    }
    &text[..end]
}

pub fn unix_ms() -> u64 {
    std::time::SystemTime::now().duration_since(std::time::UNIX_EPOCH).map_or(0, |d| d.as_millis() as u64)
}
