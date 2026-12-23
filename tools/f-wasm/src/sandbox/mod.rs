//! What the process gives up before it reads its first component: this is the
//! second wall, for the day a guest finds a hole in Wasmtime.

#[cfg(target_os = "linux")]
mod linux;
#[cfg(target_os = "linux")]
pub use linux::{component, enter};

/// Other systems run functions for development only.
#[cfg(not(target_os = "linux"))]
pub fn enter(_: &crate::config::Config) -> Result<Vec<String>, String> {
    Ok(vec!["This system has no sandbox for the function runner (it needs Linux): use it for development only.".into()])
}
#[cfg(not(target_os = "linux"))]
pub fn component(_: crate::config::Sandbox, _: bool, _: u64, _: &str) -> Result<Vec<String>, String> {
    Ok(vec!["This system has no second wall around a component in WebAssembly (it needs Linux), so only Wasmtime holds it: use it for development only.".into()])
}
