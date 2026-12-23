//! What the Go component sends: the process's settings (the first line on
//! stdin) and the functions to run. Every limit is set there, none here.

use ipnet::IpNet;
use serde::Deserialize;
use std::collections::BTreeMap;
use std::fmt;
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
    /// How long a call waits for a place before the answer is "busy".
    pub pool_wait_ms: u64,
    /// When a warm instance that nobody calls is thrown away, after how many
    /// calls in any case, and from how many percent of its memory limit on.
    pub reuse_idle_ms: u64,
    pub reuse_max_requests: u32,
    pub reuse_memory_percent: u32,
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
    /// What one call may compute, in Wasmtime's units; 0: only time counts.
    #[serde(default)]
    pub fuel: u64,
    /// Later calls may find the memory of earlier ones.
    #[serde(default)]
    pub reuse: bool,
    /// The file is native code, and an admin trusts exactly this digest.
    #[serde(default)]
    pub precompiled: bool,
    /// The component compiled already, by another runner (cache.rs).
    #[serde(default)]
    pub compiled: Option<Compiled>,
    #[serde(default)]
    pub trigger_token: String,
    #[serde(default)]
    pub egress: Egress,
}

/// Compiled code signed by Kild's server. Nothing in it is believed before the
/// signature matches.
#[derive(Clone, Debug, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Compiled {
    pub path: PathBuf,
    pub target: String,
    /// The server's Ed25519 key and its signature, in hex.
    pub key: String,
    pub signature: String,
}

/// A function's way to Kild's data API (data_api.rs).
#[derive(Debug, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Access {
    /// Empty: it has none.
    pub token: Token,
    /// When the token ends, Unix milliseconds.
    pub ends: u64,
    /// The address its variables name, "https://kild.example.com"; empty: none.
    pub origin: String,
}

/// A secret: it does not print itself.
#[derive(Deserialize)]
pub struct Token(pub String);

impl fmt::Debug for Token {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("***")
    }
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
