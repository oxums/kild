use f_wasm::config::Config;
use f_wasm::control::{Command, Event, Events, Loaded, Op};
use f_wasm::egress::{self, Client};
use f_wasm::server::{self, Runner};
use f_wasm::{VERSION, engine, sandbox, sign};
use std::io::BufRead;
use std::process::exit;
use std::sync::Arc;
use std::time::Duration;
use tokio::sync::mpsc;

fn main() {
    if std::env::args().any(|a| a == "--version") {
        println!("f-wasm {VERSION}");
        return;
    }
    if std::env::args().nth(1).as_deref() == Some("compile") {
        if let Err(error) = compile() {
            eprintln!("f-wasm compile: {error}");
            exit(1);
        }
        return;
    }
    if std::env::args().nth(1).as_deref() == Some("precompile") {
        if let Err(error) = f_wasm::cache::precompile() {
            eprintln!("{error}");
            exit(1);
        }
        return;
    }
    if std::env::args().nth(1).as_deref() == Some("component") {
        f_wasm::component::main();
    }
    if let Err(error) = start() {
        println!("{}", serde_json::to_string(&Event::fatal(&error)).expect("events serialize"));
        exit(1);
    }
}

/// Makes the .cwasm this very program loads: for this processor, with its
/// Wasmtime and its settings.
fn compile() -> Result<(), String> {
    let args: Vec<String> = std::env::args().skip(2).collect();
    let (flags, files): (Vec<&str>, Vec<&str>) = args.iter().map(String::as_str).partition(|a| a.starts_with("--"));
    let ([from, to], true) = (&files[..], flags.iter().all(|f| ["--fuel", "--wasi03"].contains(f))) else {
        return Err("usage: f-wasm compile [--fuel] [--wasi03] app.wasm app.cwasm (--fuel for a function with a fuel limit, --wasi03 when the runner has it on)".into());
    };
    let bytes = std::fs::read(from).map_err(|e| format!("reading {from}: {e}"))?;
    let has = |flag| flags.contains(&flag);
    let compiled = engine::compile_ahead(&bytes, has("--wasi03"), has("--fuel"))?;
    std::fs::write(to, &compiled).map_err(|e| format!("writing {to}: {e}"))?;
    let digest = sign::hex(ring::digest::digest(&ring::digest::SHA256, &compiled).as_ref());
    println!("{to}: sha256:{digest}");
    Ok(())
}

fn start() -> Result<(), String> {
    let mut first = String::new();
    std::io::stdin().lock().read_line(&mut first).map_err(|e| format!("reading the settings: {e}"))?;
    let cfg: Config = serde_json::from_str(&first).map_err(|e| {
        format!("the settings on stdin do not match this f-wasm ({VERSION}): {e}. Kild starts this program itself; its version must be the one Kild was released with")
    })?;

    // The compiler works on as many threads as the machine has processors, and
    // guests would wait for it: compileJobs bounds it as a whole.
    // SAFETY: no other thread runs yet.
    unsafe { std::env::set_var("RAYON_NUM_THREADS", cfg.compile_jobs.to_string()) };

    // Everything the sandbox forbids comes first.
    let mut roots = egress::roots();
    std::fs::create_dir_all(cfg.state_dir.join("cache"))
        .map_err(|e| format!("creating {}: {e}", cfg.state_dir.display()))?;
    raise_open_files();
    let listener = Listener::bind(&cfg.listen.network, &cfg.listen.address)
        .map_err(|e| format!("listening on {}: {e}", cfg.listen.address))?;
    let mut warnings = sandbox::enter(&cfg)?;

    let (engine, more) = engine::engine(&cfg, false)?;
    warnings.extend(more);
    let events = Events::start(std::io::stdout());
    let client = Client::new(
        std::mem::replace(&mut roots, rustls::RootCertStore::empty()),
        Duration::from_millis(cfg.connect_timeout_ms),
        cfg.node.clone(),
    );
    let runner = Runner::new(cfg, engine, client, events.clone())?;
    let runtime = server::runtime().map_err(|e| format!("starting threads: {e}"))?;
    runtime.block_on(serve(runner, listener, warnings))
}

async fn serve(runner: Arc<Runner>, listener: Listener, warnings: Vec<String>) -> Result<(), String> {
    let (tx, mut commands) = mpsc::channel::<Result<Command, String>>(64);
    std::thread::spawn(move || {
        for line in std::io::stdin().lock().lines() {
            let Ok(line) = line else { break };
            let command = serde_json::from_str(&line).map_err(|e| e.to_string());
            if tx.blocking_send(command).is_err() {
                break;
            }
        }
        exit(0); // the component is gone: so are its functions
    });
    let (network, address, accept) = listener.start(runner.clone()).map_err(|e| format!("listening: {e}"))?;
    let events = runner.events.clone();
    let targets = runner.targets.clone();
    events.send(Event::Ready { network, address, version: VERSION, warnings, targets }).await;
    while let Some(command) = commands.recv().await {
        let Command { id, op } = command?;
        let (runner, events) = (runner.clone(), events.clone());
        let mut done = Ok(Loaded::default());
        match op {
            Op::Deploy { function } => {
                let deployed = runner.deploy(*function);
                tokio::spawn(async move {
                    let done = deployed.await;
                    events.send(Event::reply(id, done)).await;
                });
                continue;
            }
            Op::Remove { function } => runner.remove(&function),
            Op::Node { node } => *runner.client.node.write().unwrap() = Arc::new(node),
            Op::Api { address, key, functions } => {
                done = runner.client.data_api.set(address, key, functions).map(|()| Loaded::default())
            }
            Op::Drain => {
                accept.abort();
                tokio::spawn(async move {
                    runner.drain().await;
                    exit(0);
                });
                continue;
            }
        }
        events.send(Event::reply(id, done)).await;
    }
    Ok(())
}

/// Every outbound request takes a file: take as many as the system gives.
fn raise_open_files() {
    #[cfg(target_os = "linux")]
    // SAFETY: reads and sets this process's own limit through a valid struct.
    unsafe {
        let mut limit = libc::rlimit { rlim_cur: 0, rlim_max: 0 };
        if libc::getrlimit(libc::RLIMIT_NOFILE, &mut limit) == 0 {
            limit.rlim_cur = limit.rlim_max;
            libc::setrlimit(libc::RLIMIT_NOFILE, &limit);
        }
    }
}

enum Listener {
    #[cfg(unix)]
    Unix(std::os::unix::net::UnixListener, String),
    Tcp(std::net::TcpListener),
}

impl Listener {
    fn bind(network: &str, address: &str) -> std::io::Result<Listener> {
        let invalid = |m| Err(std::io::Error::new(std::io::ErrorKind::InvalidInput, m));
        match network {
            #[cfg(unix)]
            "unix" => {
                use std::os::unix::fs::PermissionsExt;
                _ = std::fs::remove_file(address);
                let l = std::os::unix::net::UnixListener::bind(address)?;
                // The directory is private already; this holds if it is not.
                std::fs::set_permissions(address, std::fs::Permissions::from_mode(0o600))?;
                l.set_nonblocking(true)?;
                Ok(Listener::Unix(l, address.into()))
            }
            "tcp" => {
                let at: std::net::SocketAddr = match address.parse() {
                    Ok(at) => at,
                    Err(_) => return invalid("the address must be ip:port"),
                };
                if !at.ip().is_loopback() {
                    return invalid("only a loopback address may be used");
                }
                let l = std::net::TcpListener::bind(at)?;
                l.set_nonblocking(true)?;
                Ok(Listener::Tcp(l))
            }
            _ => invalid("this system serves functions over tcp only"),
        }
    }

    fn start(self, runner: Arc<Runner>) -> std::io::Result<(String, String, tokio::task::JoinHandle<()>)> {
        macro_rules! accept {
            ($l:expr) => {
                tokio::spawn(async move {
                    loop {
                        match $l.accept().await {
                            Ok((stream, _)) => _ = tokio::spawn(runner.clone().serve(stream)),
                            // Out of files, most likely: some call will end soon.
                            Err(_) => tokio::time::sleep(Duration::from_millis(100)).await,
                        }
                    }
                })
            };
        }
        match self {
            #[cfg(unix)]
            Listener::Unix(l, path) => {
                let l = tokio::net::UnixListener::from_std(l)?;
                Ok(("unix".into(), path, accept!(l)))
            }
            Listener::Tcp(l) => {
                let address = l.local_addr()?.to_string();
                let l = tokio::net::TcpListener::from_std(l)?;
                Ok(("tcp".into(), address, accept!(l)))
            }
        }
    }
}
