//! The Rust SDK's component for test/sdkcheck. What it does is written down in sdk/BEHAVIOUR.md
//! ("The component the test drives"): the other SDKs have the same one.

use std::io::Write;
use std::sync::{Arc, Mutex};
use std::time::Duration;
use std::{env, fs, thread};

use futures::{StreamExt, stream};
use kild_component::buildcache::v1::*;
use kild_component::component::v1::ResolveOptionsRequest;
use kild_component::egress::v1::*;
use kild_component::function::v1::*;
use kild_component::{
    Component, ConnectError, Env, InboundStream, Info, Issue, RequestContext, Response, Result, Router, ServiceRequest, ServiceResult, ServiceStream,
    TestConfigResponse, TestStep,
};
use serde::Deserialize;
use serde_json::{Value, json};
use tokio::time::sleep;

fn main() {
    match env::var("SDK_CHECK_NOISE").as_deref() {
        Ok("line") => println!("hello from the component"),
        Ok("partial") => {
            print!("hello");
            std::io::stdout().flush().unwrap();
        }
        _ => {}
    }
    kild_component::main(|env| Ok(Check { env, config: Mutex::default() }))
}

#[derive(Clone, Default, Deserialize)]
struct Config {
    name: String,
    #[serde(default)]
    port: u16,
}

struct Check {
    env: Env,
    config: Mutex<Config>,
}

impl Component for Check {
    type Config = Config;

    fn info(&self) -> Info {
        let contract: &str = env::var("SDK_CHECK_CONTRACT").ok().filter(|v| !v.is_empty()).unwrap_or("1.0".into()).leak();
        Info {
            id: "e/sdk-check",
            kind: "egress",
            version: "0.1.0",
            display_name: "SDK check",
            config_version: 2,
            live_reload: true,
            contracts: vec![("egress", &*vec![contract].leak())].leak(),
            instance_schema: json!({"type": "object", "additionalProperties": false, "required": ["name"], "properties": {
                "name": {"type": "string", "minLength": 2, "maxLength": 20, "default": "check"},
                "port": {"type": "integer", "minimum": 1, "maximum": 65535, "default": 1},
                "mode": {"type": "string", "enum": ["a", "b"], "default": "a"},
                "tags": {"type": "array", "maxItems": 2, "items": {"type": "string"}, "default": []},
                "sub": {"type": "object", "required": ["q"], "properties": {"q": {"type": "string", "default": ""}}}}}),
            ..Info::default()
        }
    }

    async fn configure(&self, config: Config) -> Result<()> {
        self.env.log.debug("configuring", None);
        if config.name == "reject" {
            return Err("the name reject is reserved".into());
        }
        self.env.log.info("configured", json!({"name": config.name}));
        *self.config.lock().unwrap() = config;
        Ok(())
    }

    fn services(self: Arc<Self>, router: Router) -> Router {
        router.add_service(Arc::new(Egress(self))).add_service(Arc::new(Cache)).add_service(Arc::new(Function))
    }

    async fn validate(&self, config: &Config) -> Vec<Issue> {
        if config.name == "taken" { vec![Issue::new("/name", "is taken", "unavailable")] } else { vec![] }
    }

    async fn test(&self, config: Config) -> TestConfigResponse {
        let ok = config.name != "offline";
        let message = if ok { "reached" } else { "cannot reach it" };
        let step = TestStep { name: "Reach it".into(), ok, message: message.into(), ..Default::default() };
        TestConfigResponse { ok, message: message.into(), steps: vec![step], ..Default::default() }
    }

    async fn resolve_options(&self, request: ResolveOptionsRequest) -> Result<Vec<kild_component::component::v1::Option>> {
        Ok(vec![kild_component::component::v1::Option { value: request.query.clone(), label: request.query, ..Default::default() }])
    }

    async fn migrate(&self, _from: u32, _config: Value) -> Result<(Value, Vec<String>)> {
        Ok((json!({"name": "migrated"}), vec!["renamed".into()]))
    }

    async fn reconcile(&self, desired: &[u8]) -> Result<Vec<String>> {
        Ok(vec![format!("saw {} bytes", desired.len())])
    }

    async fn health(&self) -> Result<()> {
        if self.config.lock().unwrap().port == 13 { Err("port 13 is unlucky".into()) } else { Ok(()) }
    }

    async fn close(&self) {
        self.env.log.info("closing", None);
        let _ = fs::write(self.env.state_dir.join("closed"), "");
        if env::var("SDK_CHECK_CLOSE").is_ok_and(|v| v == "hang") {
            thread::sleep(Duration::from_secs(60));
        }
    }
}

struct Egress(Arc<Check>);

impl EgressService for Egress {
    async fn ensure(&self, _: RequestContext, request: ServiceRequest<'_, EnsureRequest>) -> ServiceResult<EnsureResponse> {
        let (what, arg) = request.project_id.split_once(':').unwrap_or((request.project_id, ""));
        let n = arg.parse().unwrap_or(0);
        let mut public_address = request.project_id.len().to_string();
        match what {
            "panic" => panic!("the handler crashed on purpose"),
            "missing" => return Err(ConnectError::not_found("no such project")),
            "block" => thread::sleep(Duration::from_millis(n)),
            "wait" => sleep(Duration::from_millis(n)).await,
            "print" => println!("noise from a handler"),
            "size" => public_address = "x".repeat(n as usize),
            "name" => public_address = self.0.config.lock().unwrap().name.clone(),
            _ => {}
        }
        Response::ok(EnsureResponse { public_address, ..Default::default() })
    }
}

struct Cache;

impl BuildCacheService for Cache {
    async fn blob_get(&self, _: RequestContext, request: ServiceRequest<'_, BlobGetRequest>) -> ServiceResult<ServiceStream<BlobGetResponse>> {
        let chunk = |s: String| BlobGetResponse { part: Some(blob_get_response::Part::Chunk(s.into_bytes())), ..Default::default() };
        let info = BlobGetResponse { part: Some(blob_get_response::Part::Info(Box::default())), ..Default::default() };
        let first = stream::iter([Ok(info)]);
        match request.key.key {
            "panic" => Response::stream_ok(first.chain(stream::once(async { panic!("the stream crashed on purpose") }))),
            "endless" => Response::stream_ok(first.chain(stream::repeat(()).then(move |()| async move {
                sleep(Duration::from_millis(50)).await;
                Ok(chunk("x".into()))
            }))),
            n => {
                let n: u32 = n.parse().unwrap_or(0);
                Response::stream_ok(first.chain(stream::iter((0..n).map(move |i| Ok(chunk(i.to_string()))))))
            }
        }
    }

    async fn blob_put(&self, _: RequestContext, mut requests: InboundStream<BlobPutRequest>) -> ServiceResult<BlobPutResponse> {
        let mut size = 0;
        while let Some(request) = requests.next().await {
            if let Some(blob_put_request::Part::Chunk(chunk)) = request?.to_owned_message().part {
                size += chunk.len() as u64;
            }
        }
        Response::ok(BlobPutResponse { info: BlobInfo { size, ..Default::default() }.into(), ..Default::default() })
    }
}

struct Function;

impl FunctionService for Function {
    async fn socket(&self, _: RequestContext, requests: InboundStream<SocketRequest>) -> ServiceResult<ServiceStream<SocketResponse>> {
        Response::stream_ok(requests.filter_map(|request| async {
            match request.map(|r| r.to_owned_message().msg) {
                Ok(Some(socket_request::Msg::Frame(frame))) => Some(Ok(SocketResponse { msg: Some(socket_response::Msg::Frame(frame)), ..Default::default() })),
                Ok(_) => None,
                Err(e) => Some(Err(e)),
            }
        }))
    }
}
