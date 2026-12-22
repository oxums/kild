//! What the Go component sends: the process's settings (the first line on
//! stdin) and the functions to run. Every limit is set there, none here.

use ipnet::IpNet;
use serde::Deserialize;
use std::collections::BTreeMap;
use std::path::PathBuf;

#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct Config {
    /// The only directory the process may write to.
    pub state_dir: PathBuf,
    pub listen: Listen,
    /// Signs invocations: 64 hex characters.
    pub key: String,
    pub max_age_ms: u64,
    pub pool_slots: u32,
    pub memory_bytes: u64,
    pub max_memory_total: u64,
    /// Percent of the slots, memory, lookups and waiting log lines that one
    /// project's functions may take together.
    pub project_share: u32,
    pub table_elements: usize,
    pub epoch_tick_ms: u64,
    pub compile_jobs: usize,
    pub cache_bytes: u64,
    pub log_lines_per_call: u64,
    pub log_line_bytes: usize,
    pub outbound_concurrency: usize,
    pub connect_timeout_ms: u64,
    pub drain_ms: u64,
    pub wasi03: bool,
    pub sandbox: Sandbox,
    pub node: Node,
}

#[derive(Clone, Debug, Deserialize)]
pub struct Listen {
    /// "unix" (Linux) or "tcp" (loopback: Windows and tests).
    pub network: String,
    pub address: String,
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "kebab-case")]
pub enum Sandbox {
    /// Refuse to start without the full sandbox.
    Strict,
    /// Take what the kernel offers and say what is missing.
    BestEffort,
}

/// The node's network rules, the same as net/bridge's: they hold for every
/// function, whatever its project's policy says.
#[derive(Clone, Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct Node {
    pub deny: Vec<IpNet>,
    /// Exceptions to `deny` (the admin's list).
    pub allow: Vec<IpNet>,
    /// This machine's own networks: refused except for `host_ports`.
    pub host: Vec<IpNet>,
    pub host_ports: Vec<u16>,
}

#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct FunctionSpec {
    pub id: String,
    #[serde(default)]
    pub project: String,
    pub version: String,
    /// The component on disk and what its bytes must hash to ("sha256:...").
    pub path: PathBuf,
    pub digest: String,
    #[serde(default)]
    pub env: BTreeMap<String, String>,
    pub memory_bytes: u64,
    pub timeout_ms: u64,
    pub concurrency: usize,
    #[serde(default)]
    pub trigger_token: String,
    #[serde(default)]
    pub egress: Egress,
}

#[derive(Clone, Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase", default, deny_unknown_fields)]
pub struct Egress {
    /// Only `cidrs` and `domains` may be reached.
    pub allowlist: bool,
    pub cidrs: Vec<IpNet>,
    pub domains: Vec<String>,
    /// The interface every connection must leave through.
    pub device: String,
    /// The function's own ceiling (permissions.net); None: no ceiling.
    pub net: Option<Vec<String>>,
}
