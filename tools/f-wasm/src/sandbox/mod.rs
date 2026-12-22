//! What the process gives up before it reads its first component: this is the
//! second wall, for the day a guest finds a hole in Wasmtime.

#[cfg(target_os = "linux")]
mod linux;
#[cfg(target_os = "linux")]
pub use linux::enter;

/// Other systems run functions for development only.
#[cfg(not(target_os = "linux"))]
pub fn enter(_: &crate::config::Config) -> Result<Vec<String>, String> {
    Ok(vec!["This system has no sandbox for the function runner (it needs Linux): use it for development only.".into()])
}
