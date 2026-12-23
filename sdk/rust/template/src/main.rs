//! Hello egress: a Kild component in Rust, the smallest useful one.
//!
//! Every project gets an l7 path: its TCP is redirected to `port` on the network's gateway, where a
//! real component would run its proxy. The paths are kept in the instance's state folder, so a project
//! keeps its path across restarts. As WebAssembly it has no folder and keeps them in memory: Kild asks for
//! every path again after a start, and a project's id is always the same.

use std::collections::BTreeMap;
use std::net::IpAddr;
use std::path::PathBuf;
use std::sync::{Arc, Mutex};
use std::{fs, io};

use kild_component::egress::v1::*;
use kild_component::network::v1::EgressPath;
use kild_component::{Component, ConnectError, Env, Info, Issue, RequestContext, Response, Result, Router, ServiceRequest, ServiceResult};
use serde::Deserialize;
use serde_json::json;

fn main() {
    kild_component::main(Hello::new)
}

#[derive(Clone, Deserialize)]
#[serde(default, rename_all = "camelCase")]
struct Config {
    port: u16,
    public_address: String,
}

impl Default for Config {
    fn default() -> Self {
        Self { port: 3128, public_address: String::new() }
    }
}

struct Hello {
    env: Env,
    config: Mutex<Config>,
    paths: Mutex<Paths>,
}

impl Hello {
    fn new(env: Env) -> Result<Self> {
        let folder = Some(&env.state_dir).filter(|d| !d.as_os_str().is_empty()); // WebAssembly has none
        let paths = Paths::open(folder.map(|d| d.join("paths.json")))?;
        Ok(Self { env, config: Mutex::default(), paths: Mutex::new(paths) })
    }
}

impl Component for Hello {
    type Config = Config;

    fn info(&self) -> Info {
        let default = Config::default();
        Info {
            id: "e/hello-egress",
            kind: "egress",
            version: env!("CARGO_PKG_VERSION"),
            display_name: "Hello egress",
            description: "Example egress component written in Rust.",
            icon: "globe",
            contracts: &[("egress", &["1.0"])],
            stability: "experimental",
            live_reload: true,
            instance_schema: json!({
                "type": "object",
                "properties": {
                    "port": {"type": "integer", "title": "Proxy port", "description": "Where project TCP is redirected.", "minimum": 1, "maximum": 65535, "default": default.port},
                    "publicAddress": {"type": "string", "title": "Public address", "description": "The address the outside sees, if known.", "default": default.public_address},
                },
            }),
            ..Info::default()
        }
    }

    async fn configure(&self, config: Config) -> Result<()> {
        self.env.log.info("configured", json!({"port": config.port}));
        *self.config.lock().unwrap() = config;
        Ok(())
    }

    async fn validate(&self, config: &Config) -> Vec<Issue> {
        if config.public_address.is_empty() || config.public_address.parse::<IpAddr>().is_ok() {
            return vec![];
        }
        vec![Issue::new("/publicAddress", "must be an IP address, like 203.0.113.7", "format")]
    }

    fn services(self: Arc<Self>, router: Router) -> Router {
        router.add_service(self)
    }
}

// The methods you leave out answer `unimplemented`.
impl EgressService for Hello {
    async fn get_capabilities(&self, _: RequestContext, _: ServiceRequest<'_, GetCapabilitiesRequest>) -> ServiceResult<GetCapabilitiesResponse> {
        let stable_ip = !self.config.lock().unwrap().public_address.is_empty();
        let capabilities = Capabilities { kinds: vec![PathKind::PATH_KIND_L7.into()], stable_ip, ..Default::default() };
        Response::ok(GetCapabilitiesResponse { capabilities: capabilities.into(), ..Default::default() })
    }

    async fn ensure(&self, _: RequestContext, request: ServiceRequest<'_, EnsureRequest>) -> ServiceResult<EnsureResponse> {
        if request.project_id.is_empty() {
            return Err(ConnectError::invalid_argument("project_id is required"));
        }
        let id = self.paths.lock().unwrap().ensure(request.project_id)?;
        let config = self.config.lock().unwrap().clone();
        let path = EgressPath { id, redirect_tcp_port: config.port.into(), ..Default::default() };
        Response::ok(EnsureResponse { path: path.into(), public_address: config.public_address, ..Default::default() })
    }

    async fn release(&self, _: RequestContext, request: ServiceRequest<'_, ReleaseRequest>) -> ServiceResult<ReleaseResponse> {
        self.paths.lock().unwrap().release(request.project_id)?;
        Response::ok(ReleaseResponse::default())
    }

    async fn get_status(&self, _: RequestContext, _: ServiceRequest<'_, GetStatusRequest>) -> ServiceResult<GetStatusResponse> {
        let public_address = self.config.lock().unwrap().public_address.clone();
        let status = |(project, id): (&String, &String)| PathStatus {
            project_id: project.clone(),
            path_id: id.clone(),
            ready: true,
            public_address: public_address.clone(),
            ..Default::default()
        };
        let paths = self.paths.lock().unwrap().ids.iter().map(status).collect();
        Response::ok(GetStatusResponse { paths, ..Default::default() })
    }
}

/// Each project's path id, kept in a file when there is one.
struct Paths {
    file: Option<PathBuf>,
    ids: BTreeMap<String, String>,
}

impl Paths {
    fn open(file: Option<PathBuf>) -> Result<Self> {
        let Some(path) = &file else { return Ok(Self { file, ids: BTreeMap::new() }) };
        let ids = match fs::read(path) {
            Ok(b) => serde_json::from_slice(&b).map_err(|e| format!("{} is damaged: {e}. Delete it, and every project gets a new path", path.display()))?,
            Err(e) if e.kind() == io::ErrorKind::NotFound => BTreeMap::new(),
            Err(e) => return Err(format!("cannot read {}: {e}", path.display()).into()),
        };
        Ok(Self { file, ids })
    }

    fn ensure(&mut self, project: &str) -> io::Result<String> {
        if !self.ids.contains_key(project) {
            self.ids.insert(project.into(), format!("hello-{project}"));
            self.save()?;
        }
        Ok(self.ids[project].clone())
    }

    fn release(&mut self, project: &str) -> io::Result<()> {
        self.ids.remove(project);
        self.save()
    }

    /// Through a second file, so a crash never leaves half of one.
    fn save(&self) -> io::Result<()> {
        let Some(file) = &self.file else { return Ok(()) };
        let new = file.with_extension("new");
        fs::write(&new, serde_json::to_vec(&self.ids)?)?;
        fs::rename(new, file)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_project_keeps_its_path() {
        let file = std::env::temp_dir().join(format!("hello-egress-{}.json", std::process::id()));
        let open = || Paths::open(Some(file.clone())).unwrap();
        let id = open().ensure("shop").unwrap();
        let mut again = open();
        assert_eq!(again.ids["shop"], id);
        again.release("shop").unwrap();
        assert!(open().ids.is_empty());
        assert_eq!(Paths::open(None).unwrap().ensure("shop").unwrap(), id, "the same without a folder");
        fs::remove_file(file).unwrap();
    }
}
