#![cfg_attr(feature = "egress", doc = include_str!("../README.md"))] // its example needs the feature

mod log;
#[cfg(not(target_family = "wasm"))]
mod run;
mod schema;
mod service;
#[cfg(target_family = "wasm")]
mod wasm;

#[allow(clippy::all, dead_code, rustdoc::all, unused, non_camel_case_types)]
mod proto {
    connectrpc::include_generated!("kild.rs");
}

use std::path::PathBuf;
use std::sync::Arc;
use std::time::Duration;

use serde::de::DeserializeOwned;
use serde_json::Value;

pub use buffa;
pub use connectrpc::{self, ConnectError, ErrorCode, InboundStream, RequestContext, Response, Router, ServiceRequest, ServiceResult, ServiceStream};

pub use component::v1::{FieldError as Issue, Requirement, TestConfigResponse, TestStep};
pub use log::Logger;
/// The contracts of the selected features: `kild_component::egress::v1::EgressService`.
pub use proto::kild::*;
#[cfg(not(target_family = "wasm"))]
pub use run::main;
#[cfg(target_family = "wasm")]
pub use wasm::main;

/// Any error. `?` turns every error type into it, and so does `Err("what happened".into())`.
pub type Error = Box<dyn std::error::Error + Send + Sync>;
pub type Result<T, E = Error> = std::result::Result<T, E>;

/// A component. Write the methods as plain `async fn`; all but the first three have a default.
pub trait Component: Send + Sync + 'static {
    /// The instance's configuration. It is read from JSON after the schema's checks have passed.
    type Config: DeserializeOwned + Send + Sync;

    /// What the component is. Asked once, before any configuration.
    fn info(&self) -> Info;

    /// Applies a configuration that passed every check. On an error the host keeps the old one in use, so change nothing before the last thing that can fail.
    fn configure(&self, config: Self::Config) -> impl Future<Output = Result<()>> + Send;

    /// Adds the services of the component's kind: `router.add_service(self)`.
    fn services(self: Arc<Self>, router: Router) -> Router;

    /// The checks a schema cannot express. It runs after the schema's.
    fn validate(&self, _config: &Self::Config) -> impl Future<Output = Vec<Issue>> + Send {
        async { Vec::new() }
    }

    /// The same for the configuration of a binding (`Info::binding_schema`).
    fn validate_binding(&self, _config: &Value) -> impl Future<Output = Vec<Issue>> + Send {
        async { Vec::new() }
    }

    /// The "Test connection" button. It must not change anything.
    fn test(&self, _config: Self::Config) -> impl Future<Output = TestConfigResponse> + Send {
        async { TestConfigResponse { ok: true, message: "Config is valid".into(), ..Default::default() } }
    }

    /// The choices of a field with `x-options`.
    fn resolve_options(&self, _request: component::v1::ResolveOptionsRequest) -> impl Future<Output = Result<Vec<component::v1::Option>>> + Send {
        async { Err(ConnectError::unimplemented("this component has no dynamic options").into()) }
    }

    /// Upgrades a configuration from an older `config_version`, and returns it with notes for the admin.
    fn migrate(&self, from: u32, _config: Value) -> impl Future<Output = Result<(Value, Vec<String>)>> + Send {
        async move { Err(ConnectError::unimplemented(format!("cannot migrate config from version {from}")).into()) }
    }

    /// Called after every start with the core's desired state as JSON (empty when there is none). Returns what it changed.
    fn reconcile(&self, _desired: &[u8]) -> impl Future<Output = Result<Vec<String>>> + Send {
        async { Ok(Vec::new()) }
    }

    /// Asked by the host's health checks once the component is configured. An error is unhealthy.
    fn health(&self) -> impl Future<Output = Result<()>> + Send {
        async { Ok(()) }
    }

    /// Runs on a stop, after the running calls have ended or `grace` is over. It has one second.
    fn close(&self) -> impl Future<Output = ()> + Send {
        async {}
    }

    /// How long a stop waits for running calls. Keep it below the host's `component.stop.timeout` (5 seconds).
    fn grace(&self) -> Duration {
        Duration::from_secs(3)
    }
}

/// What GetInfo answers. The `component` contract is added for you.
#[derive(Clone, Default)]
pub struct Info {
    /// `"e/hello-egress"`: the kind's prefix and a name.
    pub id: &'static str,
    /// `"egress"`
    pub kind: &'static str,
    /// Ingress only: `"router"` or `"exposure"`.
    pub role: &'static str,
    pub version: &'static str,
    pub display_name: &'static str,
    pub description: &'static str,
    pub icon: &'static str,
    pub docs_url: &'static str,
    /// The kind's contract and the versions this component speaks: `&[("egress", &["1.0"])]`.
    pub contracts: &'static [(&'static str, &'static [&'static str])],
    /// JSON Schema 2020-12, the part the form can show. Give every field a default.
    pub instance_schema: Value,
    pub binding_schema: Value,
    /// Raise it when a stored configuration needs `Component::migrate`. 0 counts as 1.
    pub config_version: u32,
    /// `configure` may be called again while the component runs. Otherwise the host restarts it.
    pub live_reload: bool,
    pub provides: &'static [&'static str],
    /// `"stable"` (or empty), `"beta"` or `"experimental"`.
    pub stability: &'static str,
    /// The programs it needs on its host, with complete install commands.
    pub requirements: Vec<Requirement>,
}

/// What a component gets from the host.
#[derive(Clone)]
pub struct Env {
    pub instance_id: String,
    /// The instance's own folder. It survives restarts and updates. Empty in WebAssembly, where there are no files.
    pub state_dir: PathBuf,
    pub log: Logger,
}

impl Issue {
    /// A problem at `path`, a JSON pointer (`"/token"`; `""` is the whole configuration). `code` is for machines: `"format"`, `"unreachable"`.
    pub fn new(path: impl Into<String>, message: impl Into<String>, code: impl Into<String>) -> Self {
        Self { path: path.into(), message: message.into(), code: code.into(), ..Default::default() }
    }
}
