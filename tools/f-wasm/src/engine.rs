//! The Wasmtime engine and the functions loaded into it.

use crate::config::{Access, Config, FunctionSpec};
use crate::data_api;
use crate::egress::{Outbound, Policy};
use crate::held::Held;
use crate::limits::{Limits, Project};
use crate::logs::{CallLog, Output};
use crate::world::World;
use crate::{WASMTIME, cache, sign, spin, unix_ms};
use std::sync::atomic::{AtomicBool, AtomicU64, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;
use tokio::sync::Semaphore;
use wasmtime::component::types::ComponentItem;
use wasmtime::component::{Component, InstancePre, Linker, ResourceTable};
use wasmtime::{
    Cache, CacheConfig, Engine, InstanceAllocationStrategy, ModuleVersionStrategy, PoolingAllocationConfig,
    Precompiled, WasmBacktraceDetails,
};
use wasmtime_wasi::{WasiCtx, WasiCtxView, WasiView};
use wasmtime_wasi_config::{WasiConfig, WasiConfigVariables};
use wasmtime_wasi_http::p2::bindings::ProxyIndices;
use wasmtime_wasi_http::p3::bindings::ServiceIndices;
use wasmtime_wasi_http::{WasiHttpCtx, WasiHttpCtxView, WasiHttpView};

/// What a store holds: the instance's own things, then the running call's.
pub struct Host {
    pub of: Arc<Function>,
    pub wasi: WasiCtx,
    pub table: ResourceTable,
    pub http: WasiHttpCtx,
    /// What wasi:config answered last.
    pub vars: Arc<WasiConfigVariables>,
    pub limits: Limits,
    pub prints: [Output; 2],
    pub held: Held,
    pub out: Outbound,
}

impl Host {
    /// wasi:config, asked again for every read: a token is replaced while a
    /// call runs, and in instances that started with the one before.
    fn config(&mut self) -> WasiConfig<'_> {
        self.vars = self.of.vars(self.out.client.data_api.of(&self.of.id));
        WasiConfig::new(&self.vars)
    }
}

impl WasiView for Host {
    fn ctx(&mut self) -> WasiCtxView<'_> {
        WasiCtxView { ctx: &mut self.wasi, table: &mut self.table }
    }
}

impl WasiHttpView for Host {
    fn http(&mut self) -> WasiHttpCtxView<'_> {
        WasiHttpCtxView { hooks: &mut self.out, table: &mut self.table, ctx: &mut self.http }
    }
}

/// A function ready to run. Replaced as a whole; calls keep the one they
/// started with.
pub struct Function {
    pub id: Arc<str>,
    pub version: String,
    pub digest: String,
    precompiled: bool,
    component: Component,
    pub machine: Arc<Machine>,
    pub pre: InstancePre<Host>,
    pub http: Http,
    pub world: World,
    /// Pool slots one call takes, for its memories and tables.
    pub weight: u32,
    pub env: Vec<(String, String)>,
    /// What wasi:config answers: `env`, and what is in it of this access.
    vars: Mutex<(Option<Arc<Access>>, Arc<WasiConfigVariables>)>,
    pub memory: u64,
    pub timeout: Duration,
    pub concurrency: usize,
    pub fuel: u64,
    pub reuse: bool,
    pub slots: Arc<Semaphore>,
    pub trigger_token: String,
    pub policy: Arc<Policy>,
    pub outbound: Arc<Semaphore>,
    pub project: Arc<Project>,
    /// Log lines lost since that was last told.
    pub lost: Arc<AtomicU64>,
    /// When a full pool was last told in its log.
    pub told_full: AtomicU64,
    /// Its log says why it gets no warm instance.
    told_cold: AtomicBool,
}

impl Function {
    /// What it answers, for its page.
    pub fn exports(&self) -> Vec<&'static str> {
        let typed = [("schedule", self.world.schedule.is_some()), ("queue", self.world.queue.is_some())];
        std::iter::once("http").chain(typed.into_iter().filter(|(_, has)| *has).map(|(name, _)| name)).collect()
    }

    pub fn vars(&self, access: Option<Arc<Access>>) -> Arc<WasiConfigVariables> {
        let mut vars = self.vars.lock().unwrap();
        if vars.0.as_ref().map(Arc::as_ptr) != access.as_ref().map(Arc::as_ptr) {
            let ours = access.iter().flat_map(|a| [("kild.token", a.token.0.as_str()), ("kild.api", data_api::URL)]);
            let env = self.env.iter().map(|(k, v)| (k.as_str(), v.as_str()));
            vars.1 = Arc::new(env.chain(ours).collect());
            vars.0 = access;
        }
        vars.1.clone()
    }

    /// Whether a call that starts now is over before a token ends.
    pub fn over_before(&self, ends: u64) -> bool {
        unix_ms().saturating_add(self.timeout.as_millis() as u64) < ends
    }

    /// Says why it gets no warm instance, once.
    pub fn cold(&self, log: &CallLog, why: &str) {
        if !self.told_cold.swap(true, Ordering::Relaxed) {
            log.line("warn", format!("Kild cannot reuse this function's instance: {why}. It starts a new one for each call. This is said once per version."));
        }
    }
}

/// How it answers HTTP.
pub enum Http {
    P2(ProxyIndices),
    P3(ServiceIndices),
}

/// An engine with its clock. Counting fuel is compiled into the code, so the
/// functions that ask for it have a second one.
pub struct Machine {
    pub engine: Engine,
    pub ticker: Arc<Ticker>,
    /// What compiled code must be for to load here (cache.rs); None: none may.
    pub target: Option<(cache::Settings, String)>,
}

impl Machine {
    pub fn start(engine: Engine, cfg: &Config, fuel: bool) -> Arc<Machine> {
        let target = cache::Settings::found(&engine, cfg.wasi03, fuel, cfg.memory_bytes);
        let ticker = Ticker::start(engine.clone(), Duration::from_millis(cfg.epoch_tick_ms));
        Arc::new(Machine { ticker, engine, target })
    }
}

/// Core instances of one component (Python's dynamic linking makes dozens);
/// they cost only their own size.
const CORE_INSTANCES: u32 = 256;
/// Tables that come with one pool slot; a component with more takes more slots.
const TABLES: u32 = 4;

/// What a component is compiled with. `compile` below uses the same, or its
/// files would not load.
pub(crate) fn base(wasi03: bool, fuel: bool) -> wasmtime::Config {
    let mut c = wasmtime::Config::new();
    c.epoch_interruption(true)
        .consume_fuel(fuel)
        // Another tenant's stack is never handed over as it was.
        .async_stack_zeroing(true)
        .wasm_backtrace_details(WasmBacktraceDetails::Disable)
        // Proposals with most of the engine's 2026 advisories, and which no
        // launch language needs.
        .gc_support(false)
        .wasm_threads(false)
        .shared_memory(false)
        .concurrency_support(wasi03)
        // Its own check compares 48 only, and a fix in the compiler must also
        // reach what was compiled before it.
        .module_version(ModuleVersionStrategy::Custom(WASMTIME.into()))
        .expect("a short version");
    if wasi03 {
        c.wasm_component_model_async(true);
    }
    c
}

/// `base` with memory slots of the size `engine` found room for.
pub(crate) fn tuned(s: cache::Settings) -> wasmtime::Config {
    let mut c = base(s.wasi03, s.fuel);
    if let Some(bytes) = s.slot {
        c.memory_reservation(bytes).memory_guard_size(64 << 10);
    }
    c
}

/// Compiles a component ahead of time, for `f-wasm compile`.
pub fn compile_ahead(bytes: &[u8], wasi03: bool, fuel: bool) -> Result<Vec<u8>, String> {
    if native(bytes) {
        return Err("this file is compiled already".into());
    }
    recognise(bytes)?;
    let engine = Engine::new(&base(wasi03, fuel)).map_err(|e| format!("Wasmtime did not start: {}", one_line(&e)))?;
    engine.precompile_component(bytes).map_err(|e| format!("the component does not compile: {}", one_line(&e)))
}

/// `fuel`: code that counts what it computes, which is slower.
pub fn engine(cfg: &Config, fuel: bool) -> Result<(Engine, Vec<String>), String> {
    let mut warnings = Vec::new();
    let build = |reserve_all: bool| -> wasmtime::Result<Engine> {
        let mut pool = PoolingAllocationConfig::new();
        let slots = cfg.pool_slots;
        pool.total_component_instances(slots)
            .total_memories(slots)
            .total_stacks(if cfg.wasi03 { slots.saturating_mul(4) } else { slots })
            // A component is several modules and tables around one memory.
            // What one call may take of each is bounded, so that a call with a
            // slot always finds them: nobody can use up what others need.
            .max_core_instances_per_component(CORE_INSTANCES)
            .total_core_instances(slots.saturating_mul(CORE_INSTANCES))
            .total_tables(slots.saturating_mul(TABLES))
            .table_elements(cfg.table_elements)
            .max_memory_size(cfg.memory_bytes as usize);
        let slot = (!reserve_all).then_some(cfg.memory_bytes);
        let mut c = tuned(cache::Settings { wasi03: cfg.wasi03, fuel, slot });
        c.allocation_strategy(InstanceAllocationStrategy::Pooling(pool));
        let mut cache = CacheConfig::new();
        cache.with_directory(cfg.state_dir.join("cache")).with_files_total_size_soft_limit(cfg.cache_bytes);
        c.cache(Some(Cache::new(cache)?));
        Engine::new(&c)
    };
    let engine = build(true).or_else(|first| {
        // Kernels with 39-bit addresses (some arm64 boards) have no room for
        // 4 GiB per slot: smaller slots work with bounds checks.
        let engine = build(false).map_err(|_| format!("Wasmtime did not start: {first:#}. If this is about address space, lower poolSlots in the runner's settings"))?;
        warnings.push(format!("This system has too little address space for {} full slots, so functions run with explicit bounds checks (slower). Lower poolSlots to avoid it.", cfg.pool_slots));
        Ok::<_, String>(engine)
    })?;
    Ok((engine, warnings))
}

/// Moves the engine's clock while calls run, so a guest in a loop gives its
/// thread back every tick; sleeps when nothing runs.
pub struct Ticker {
    running: AtomicUsize,
    thread: std::thread::Thread,
}

impl Ticker {
    pub fn start(engine: Engine, tick: Duration) -> Arc<Ticker> {
        let (tx, rx) = std::sync::mpsc::channel::<Arc<Ticker>>();
        let handle = std::thread::spawn(move || {
            let Ok(ticker) = rx.recv() else { return };
            loop {
                while ticker.running.load(Ordering::SeqCst) == 0 {
                    std::thread::park();
                }
                std::thread::sleep(tick);
                engine.increment_epoch();
            }
        });
        let ticker = Arc::new(Ticker { running: AtomicUsize::new(0), thread: handle.thread().clone() });
        let _ = tx.send(ticker.clone());
        ticker
    }

    pub fn enter(self: &Arc<Ticker>) -> Running {
        if self.running.fetch_add(1, Ordering::SeqCst) == 0 {
            self.thread.unpark();
        }
        Running(self.clone())
    }
}

pub struct Running(Arc<Ticker>);

impl Drop for Running {
    fn drop(&mut self) {
        self.0.running.fetch_sub(1, Ordering::SeqCst);
    }
}

/// What a component may import: "namespace:package", or one interface of it.
const PROVIDED: [&str; 12] = [
    "fermyon:spin/key-value",
    "fermyon:spin/postgres",
    "fermyon:spin/rdbms-types",
    "fermyon:spin/variables",
    "wasi:cli",
    "wasi:clocks",
    "wasi:config",
    "wasi:filesystem",
    "wasi:http",
    "wasi:io",
    "wasi:random",
    "wasi:sockets",
];

const HOW_TO_BUILD: &str = "Build a component that answers HTTP (the wasi:http/proxy world), for example with `cargo build --release --target wasm32-wasip2` in Rust, `tinygo build -target=wasip2` in Go, `componentize-js` or `componentize-py`";

const NO_WASI03: &str = "the component is built for WASI 0.3, which is off because Wasmtime still calls its support experimental. Build it for WASI 0.2 (wasi:http/incoming-handler), or turn on wasi03 in the runner's settings";

/// Compiles (or takes from a cache) and links a function. Everything that can be
/// wrong with the file is found here, before it serves. The text says why the
/// compiled code it came with was not used.
pub fn load(
    machine: Arc<Machine>,
    cfg: &Config,
    spec: FunctionSpec,
    project: Arc<Project>,
    old: Option<&Function>,
) -> Result<(Function, String), String> {
    let engine = &machine.engine;
    let (component, unused) = match old {
        Some(f)
            if f.digest == spec.digest && f.precompiled == spec.precompiled && Arc::ptr_eq(&f.machine, &machine) =>
        {
            (f.component.clone(), String::new())
        }
        _ => match shared(&machine, &spec) {
            Ok(Some(component)) => (component, String::new()),
            Ok(None) => (compile(engine, cfg, &spec)?, String::new()),
            Err(why) => (compile(engine, cfg, &spec)?, why),
        },
    };
    let (pre, http) = link(engine, cfg, &component)?;
    let world = World::of(engine, &component)?;
    let need = component.resources_required();
    if let Some(r) = &need {
        // Wasm pages are 64 KiB.
        let first = r.max_initial_memory_size.unwrap_or(0).saturating_mul(64 << 10);
        if first > spec.memory_bytes {
            return Err(format!(
                "the component needs {} of memory to start and the function may use {}: raise its memory limit (limits.memoryMb, up to the runner's memoryBytes)",
                crate::limits::size(first),
                crate::limits::size(spec.memory_bytes)
            ));
        }
        if r.max_initial_table_size.unwrap_or(0) > cfg.table_elements as u64 {
            return Err(format!(
                "the component needs a table of {} elements and the runner allows {}: raise tableElements in the runner's settings",
                r.max_initial_table_size.unwrap_or(0),
                cfg.table_elements
            ));
        }
    }
    let Some(need) = need else {
        return Err(format!("the component imports a core module, which this runner does not provide. {HOW_TO_BUILD}"));
    };
    let weight = need.num_memories.max(need.num_tables.div_ceil(TABLES)).max(1);
    if weight > project.max_slots {
        return Err(format!(
            "the component has {} memories and {} tables, which takes {weight} of the {} slots its project may use on this runner: raise poolSlots or projectShare in the runner's settings, or build it from fewer modules",
            need.num_memories, need.num_tables, project.max_slots
        ));
    }
    let vars = spec.env.iter().map(|(k, v)| (k.clone(), v.clone())).collect();
    // A new policy or variable keeps the counts of the running version.
    let same = old.filter(|f| f.concurrency == spec.concurrency);
    let function = Function {
        id: spec.id.into(),
        version: spec.version,
        digest: spec.digest,
        precompiled: spec.precompiled,
        component,
        machine,
        pre,
        http,
        world,
        weight,
        env: spec.env.into_iter().collect(),
        vars: Mutex::new((None, Arc::new(vars))),
        memory: spec.memory_bytes,
        timeout: Duration::from_millis(spec.timeout_ms),
        concurrency: spec.concurrency,
        fuel: spec.fuel,
        reuse: spec.reuse,
        slots: same.map_or_else(|| Arc::new(Semaphore::new(spec.concurrency)), |f| f.slots.clone()),
        trigger_token: spec.trigger_token,
        policy: Arc::new(Policy::new(spec.egress)),
        outbound: old.map_or_else(|| Arc::new(Semaphore::new(cfg.outbound_concurrency)), |f| f.outbound.clone()),
        project,
        lost: old.map_or_else(Arc::default, |f| f.lost.clone()),
        told_full: AtomicU64::new(0),
        told_cold: AtomicBool::new(false),
    };
    Ok((function, unused))
}

/// What another runner compiled, if the function came with it and all of it is right.
fn shared(machine: &Machine, spec: &FunctionSpec) -> Result<Option<Component>, String> {
    let Some(compiled) = &spec.compiled else { return Ok(None) };
    let target = machine.target.as_ref().map_or("", |(_, name)| name);
    let Some(bytes) = cache::read(compiled, &spec.digest, target)? else { return Ok(None) };
    // SAFETY: these are the bytes, not a file that could change meanwhile, that
    // Kild's server signed as what a runner on its own machine compiled from the
    // component with this digest (cache::read). Wasmtime compares version,
    // processor and settings once more.
    unsafe { Component::deserialize(&machine.engine, &bytes) }
        .map(Some)
        .map_err(|e| format!("Wasmtime does not take it: {}", one_line(&e)))
}

fn compile(engine: &Engine, cfg: &Config, spec: &FunctionSpec) -> Result<Component, String> {
    let bytes = std::fs::read(&spec.path)
        .map_err(|e| format!("reading the function's artifact: {e}. Deploy the function again"))?;
    let got = format!("sha256:{}", sign::hex(ring::digest::digest(&ring::digest::SHA256, &bytes).as_ref()));
    if got != spec.digest {
        return Err(format!(
            "the function's artifact on disk changed: it hashes to {got}, not {}. Deploy the function again",
            spec.digest
        ));
    }
    if native(&bytes) && spec.precompiled {
        return deserialize(engine, spec.fuel > 0, &bytes);
    }
    recognise(&bytes)?;
    Component::from_binary(engine, &bytes).map_err(|e| {
        let why = one_line(&e);
        // 0.3 has types of its own, which the parser stops at when it is off.
        if !cfg.wasi03 && why.contains("component model async") {
            return NO_WASI03.into();
        }
        format!("the component does not compile: {why}")
    })
}

/// Loads a .cwasm whose digest an admin trusts.
fn deserialize(engine: &Engine, fuel: bool, bytes: &[u8]) -> Result<Component, String> {
    let how = format!(
        "make it again with `f-wasm compile{} app.wasm app.cwasm` on a machine like this one, or upload the .wasm, which runs everywhere",
        if fuel { " --fuel" } else { "" }
    );
    if Engine::detect_precompiled(bytes) != Some(Precompiled::Component) {
        return Err(format!(
            "this file is native code, but not a component that Wasmtime precompiled: Kild never runs it. {how}"
        ));
    }
    // SAFETY: none against a bad file. It is machine code that runs with this
    // process's rights, so it gets here only when its digest, just checked
    // above, is one that somebody who may change this server's settings put on
    // the list of trusted ones. Wasmtime itself refuses another version, another
    // processor and other settings.
    unsafe { Component::deserialize(engine, bytes) }.map_err(|e| {
        format!(
            "the precompiled component does not fit this runner (Wasmtime {WASMTIME}, {}): {}. {how}",
            std::env::consts::ARCH,
            one_line(&e)
        )
    })
}

pub(crate) fn native(bytes: &[u8]) -> bool {
    bytes.starts_with(b"\x7fELF") || bytes.starts_with(b"\xcf\xfa\xed\xfe") || bytes.starts_with(b"MZ")
}

/// Only components are ever compiled.
pub(crate) fn recognise(bytes: &[u8]) -> Result<(), String> {
    if native(bytes) {
        return Err("this file is native code (a precompiled .cwasm or a program). It would run outside the sandbox, with access to every function on this server, so Kild refuses it. Upload the .wasm it was compiled from. If you made this .cwasm yourself, an admin can trust exactly this file: Settings → functions.wasm.allow_precompiled".into());
    }
    match bytes.get(..8) {
        Some([0, b'a', b's', b'm', _, _, 1, 0]) => Ok(()),
        Some([0, b'a', b's', b'm', ..]) => {
            Err(format!("this file is a core WebAssembly module, not a component. {HOW_TO_BUILD}"))
        }
        _ => Err(format!("this file is not WebAssembly. {HOW_TO_BUILD}")),
    }
}

/// Whether an import only names types (componentize-py's init/types): Wasmtime links it to nothing.
fn only_types(engine: &Engine, item: &ComponentItem) -> bool {
    match item {
        ComponentItem::Type(_) => true,
        ComponentItem::ComponentInstance(i) => i.exports(engine).all(|(_, e)| only_types(engine, &e.ty)),
        _ => false,
    }
}

fn link(engine: &Engine, cfg: &Config, component: &Component) -> Result<(InstancePre<Host>, Http), String> {
    let ty = component.component_type();
    let exports: Vec<String> = ty.exports(engine).map(|(name, _)| name.to_string()).collect();
    let has = |prefix: &str| exports.iter().any(|e| e.starts_with(prefix));
    let (p2, p3) = (has("wasi:http/incoming-handler@0.2"), has("wasi:http/handler@0.3"));
    if !p2 && !p3 {
        let list = if exports.is_empty() { "nothing".to_string() } else { exports.join(", ") };
        return Err(format!(
            "the component does not answer HTTP: it exports {list}, and a function must export wasi:http/incoming-handler. {HOW_TO_BUILD}"
        ));
    }
    if !p2 && !cfg.wasi03 {
        return Err(NO_WASI03.into());
    }
    let missing: Vec<String> = ty
        .imports(engine)
        .filter(|(name, item)| {
            let interface = name.split('@').next().unwrap_or(name);
            let package = interface.split('/').next().unwrap_or(interface);
            !PROVIDED.contains(&package) && !PROVIDED.contains(&interface) && !only_types(engine, &item.ty)
        })
        .map(|(name, _)| name.to_string())
        .collect();
    if !missing.is_empty() {
        return Err(format!(
            "the component imports {}, which this runner does not provide: it has {}. Build it without that import, or compose the missing part into it (`wac plug`)",
            missing.join(", "),
            PROVIDED.join(", ")
        ));
    }
    let fail = |e: wasmtime::Error| {
        format!("the component cannot be linked: {}. Build it against WASI 0.2 with a current toolchain", one_line(&e))
    };
    let mut linker = Linker::<Host>::new(engine);
    // The whole of WASI, so that every toolchain's imports resolve; the context
    // gives it no files and no sockets (call.rs).
    wasmtime_wasi::p2::add_to_linker_async(&mut linker).map_err(fail)?;
    wasmtime_wasi_http::p2::add_only_http_to_linker_async(&mut linker).map_err(fail)?;
    wasmtime_wasi_config::add_to_linker(&mut linker, Host::config).map_err(fail)?;
    spin::add_to_linker(&mut linker).map_err(fail)?;
    if cfg.wasi03 {
        wasmtime_wasi::p3::add_to_linker(&mut linker).map_err(fail)?;
        wasmtime_wasi_http::p3::add_to_linker(&mut linker).map_err(fail)?;
    }
    let pre = linker.instantiate_pre(component).map_err(fail)?;
    let http = if p2 { ProxyIndices::new(&pre).map(Http::P2) } else { ServiceIndices::new(&pre).map(Http::P3) };
    Ok((pre, http.map_err(fail)?))
}

/// An error with its causes, on one line.
pub fn one_line(e: &wasmtime::Error) -> String {
    format!("{e:#}").split_whitespace().collect::<Vec<_>>().join(" ")
}

#[cfg(test)]
mod tests {
    use super::recognise;

    #[test]
    fn only_components_are_recognised() {
        assert!(recognise(b"\0asm\x0d\0\x01\0rest").is_ok());
        for (bytes, says) in [
            (&b"\x7fELF\x02\x01\x01"[..], "precompiled .cwasm"),
            (b"MZ\x90\0", "native code"),
            (b"\0asm\x01\0\0\0", "core WebAssembly module"),
            (b"export default {}", "not WebAssembly"),
            (b"", "not WebAssembly"),
        ] {
            assert!(recognise(bytes).unwrap_err().contains(says), "{says}");
        }
    }
}
