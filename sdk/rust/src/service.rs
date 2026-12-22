//! kild.component.v1 and the health check, from the author's hooks.

use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering};
use std::time::Instant;

use buffa_types::google::protobuf::{Int32Value, StringValue};
use connectrpc::handler_fn;
use serde_json::{Value, json};
use tokio::sync::Mutex;

use crate::component::v1::*;
use crate::{Component, ConnectError, Error, ErrorCode, Info, Issue, Logger, RequestContext, Response, Router, ServiceRequest, ServiceResult, schema};

pub(crate) struct Core<C> {
    component: Arc<C>,
    info: Info,
    log: Logger,
    configuring: Mutex<()>,
    configured: AtomicBool,
}

pub(crate) fn router<C: Component>(component: Arc<C>, log: Logger) -> Router {
    let mut info = component.info();
    info.config_version = info.config_version.max(1);
    if info.instance_schema.is_null() {
        info.instance_schema = json!({"type": "object"});
    }
    let core = Arc::new(Core { component: component.clone(), info, log, configuring: Mutex::new(()), configured: AtomicBool::new(false) });
    let health = core.clone();
    // grpc.health.v1's request is one string and its answer one enum, so on the wire they are these two types.
    // (The crate connectrpc-health brings gzip and zstd with it, which are C code.)
    let check = handler_fn(move |_: RequestContext, _: StringValue| {
        let core = health.clone();
        async move { Response::ok(Int32Value { value: if core.healthy().await { 1 } else { 2 }, ..Default::default() }) }
    });
    component.services(Router::new()).add_service(core).route("grpc.health.v1.Health", "Check", check)
}

impl<C: Component> Core<C> {
    async fn healthy(&self) -> bool {
        if !self.configured.load(Ordering::Acquire) {
            return false;
        }
        match self.component.health().await {
            Ok(()) => true,
            Err(e) => {
                self.log.warn("unhealthy", json!({"err": text(&e)}));
                false
            }
        }
    }

    async fn check(&self, config: &[u8]) -> Result<C::Config, Vec<Issue>> {
        let value = checked(&self.info.instance_schema, config)?;
        let config = serde_json::from_value(value).map_err(|e| {
            let why = format!("passes the schema, but does not fit the component's Config type: {e}. This is a bug in the component: make the schema require the field, or give it #[serde(default)]");
            vec![Issue::new("", why, "type")]
        })?;
        some(self.component.validate(&config).await)?;
        Ok(config)
    }
}

fn checked(schema: &Value, config: &[u8]) -> Result<Value, Vec<Issue>> {
    let value = schema::parse(config).map_err(|e| vec![e])?;
    some(schema::check(schema, &value))?;
    Ok(value)
}

fn some(problems: Vec<Issue>) -> Result<(), Vec<Issue>> {
    if problems.is_empty() { Ok(()) } else { Err(problems) }
}

fn join(problems: &[Issue]) -> String {
    problems.iter().map(|p| format!("{} {}", p.path, p.message).trim().to_owned()).collect::<Vec<_>>().join("; ")
}

/// The error's own words, and its causes' where it does not repeat them.
fn text(err: &Error) -> String {
    if let Some(e) = err.downcast_ref::<ConnectError>() {
        return e.message.clone().unwrap_or_default();
    }
    let mut out = err.to_string();
    let mut cause = err.source();
    while let Some(c) = cause {
        let words = c.to_string();
        if !out.contains(&words) {
            out += &format!(": {words}");
        }
        cause = c.source();
    }
    out
}

/// An author's error for the wire: a ConnectError as it is, everything else as `unknown`.
fn wire(err: Error) -> ConnectError {
    match err.downcast::<ConnectError>() {
        Ok(e) => *e,
        Err(e) => ConnectError::unknown(text(&e)),
    }
}

impl<C: Component> ComponentService for Core<C> {
    async fn get_info(&self, _: RequestContext, _: ServiceRequest<'_, GetInfoRequest>) -> ServiceResult<GetInfoResponse> {
        let i = &self.info;
        let strings = |list: &[&str]| list.iter().map(|s| (*s).to_owned()).collect::<Vec<_>>();
        let contract = |(name, versions): &(&str, &[&str])| ContractVersion { name: (*name).to_owned(), versions: strings(versions), ..Default::default() };
        Response::ok(GetInfoResponse {
            id: i.id.into(),
            kind: i.kind.into(),
            role: i.role.into(),
            version: i.version.into(),
            display_name: i.display_name.into(),
            description: i.description.into(),
            icon: i.icon.into(),
            docs_url: i.docs_url.into(),
            contracts: std::iter::once(&("component", &["1.0"][..])).chain(i.contracts).map(contract).collect(),
            instance_schema: i.instance_schema.to_string().into(),
            binding_schema: if i.binding_schema.is_null() { Vec::new() } else { i.binding_schema.to_string().into() },
            config_version: i.config_version,
            config_reload: if i.live_reload { ConfigReload::CONFIG_RELOAD_LIVE } else { ConfigReload::CONFIG_RELOAD_RESTART }.into(),
            provides: strings(i.provides),
            stability: i.stability.into(),
            requirements: i.requirements.clone(),
            ..Default::default()
        })
    }

    async fn validate_config(&self, _: RequestContext, r: ServiceRequest<'_, ValidateConfigRequest>) -> ServiceResult<ValidateConfigResponse> {
        let errors = if r.binding {
            match checked(&self.info.binding_schema, r.config) {
                Ok(value) => self.component.validate_binding(&value).await,
                Err(problems) => problems,
            }
        } else {
            self.check(r.config).await.err().unwrap_or_default()
        };
        Response::ok(ValidateConfigResponse { diagnostics: Diagnostics { errors, ..Default::default() }.into(), ..Default::default() })
    }

    async fn configure(&self, _: RequestContext, r: ServiceRequest<'_, ConfigureRequest>) -> ServiceResult<ConfigureResponse> {
        let _one_at_a_time = self.configuring.lock().await;
        let (got, want) = (r.config_version, self.info.config_version);
        if got != 0 && got != want {
            return Err(ConnectError::failed_precondition(format!("config version {got}, want {want}: migrate first")));
        }
        let config = self.check(r.config).await.map_err(|p| ConnectError::invalid_argument(join(&p)))?;
        self.component.configure(config).await.map_err(|e| ConnectError::failed_precondition(text(&e)))?;
        self.configured.store(true, Ordering::Release);
        Response::ok(ConfigureResponse::default())
    }

    async fn test_config(&self, _: RequestContext, r: ServiceRequest<'_, TestConfigRequest>) -> ServiceResult<TestConfigResponse> {
        let start = Instant::now();
        let checked = self.check(r.config).await;
        let mut step = TestStep { name: "Config is valid".into(), ok: checked.is_ok(), duration_ms: start.elapsed().as_millis() as i64, ..Default::default() };
        Response::ok(match checked {
            Ok(config) => {
                let mut answer = self.component.test(config).await;
                answer.steps.insert(0, step);
                answer
            }
            Err(problems) => {
                step.message = join(&problems);
                TestConfigResponse { message: step.message.clone(), steps: vec![step], ..Default::default() }
            }
        })
    }

    async fn resolve_options(&self, _: RequestContext, r: ServiceRequest<'_, ResolveOptionsRequest>) -> ServiceResult<ResolveOptionsResponse> {
        let options = self.component.resolve_options(r.to_owned_message()).await.map_err(wire)?;
        Response::ok(ResolveOptionsResponse { options, ..Default::default() })
    }

    async fn migrate_config(&self, _: RequestContext, r: ServiceRequest<'_, MigrateConfigRequest>) -> ServiceResult<MigrateConfigResponse> {
        let (from, config_version) = (r.from_version, self.info.config_version);
        if from == config_version {
            return Response::ok(MigrateConfigResponse { config: r.config.to_vec(), config_version, ..Default::default() });
        }
        if from > config_version {
            return Err(ConnectError::failed_precondition(format!("config version {from} is newer than this component ({config_version})")));
        }
        let old = schema::parse(r.config).map_err(|e| ConnectError::failed_precondition(e.message))?;
        let (config, notes) = self.component.migrate(from, old).await.map_err(|e| match e.downcast_ref::<ConnectError>() {
            Some(e) if e.code == ErrorCode::Unimplemented => e.clone(),
            _ => ConnectError::failed_precondition(text(&e)),
        })?;
        Response::ok(MigrateConfigResponse { config: config.to_string().into(), config_version, notes, ..Default::default() })
    }

    async fn reconcile(&self, _: RequestContext, r: ServiceRequest<'_, ReconcileRequest>) -> ServiceResult<ReconcileResponse> {
        let actions = self.component.reconcile(r.desired).await.map_err(wire)?;
        Response::ok(ReconcileResponse { actions, ..Default::default() })
    }
}
