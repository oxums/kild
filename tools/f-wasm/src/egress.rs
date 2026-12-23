//! Outbound wasi:http. The runner makes every request itself: it checks the
//! name against the project's egress policy and the function's own list,
//! resolves it once, checks every address it got (so a name cannot point
//! inside: DNS rebinding) and connects to those addresses only. It follows no
//! redirect: the answer goes back to the guest, whose next request is checked
//! like the first. One place needs no rule: Kild's data API (data_api.rs).

use crate::config::{Egress, Node};
use crate::data_api::DataApi;
use crate::held::{BODY_CHUNK, FIELDS, Open, sent};
use crate::limits::{LOOKUPS, Project, Stats, size};
use crate::logs::CallLog;
use bytes::Bytes;
use http::uri::Scheme;
use http::{HeaderValue, Request, Response, Uri, header};
use http_body::{Body, Frame, SizeHint};
use http_body_util::BodyExt;
use ipnet::IpNet;
use std::fmt;
use std::future::Future;
use std::io;
use std::net::{IpAddr, Ipv4Addr, SocketAddr, ToSocketAddrs};
use std::pin::Pin;
use std::sync::atomic::Ordering::Relaxed;
use std::sync::{Arc, RwLock};
use std::task::{Context, Poll};
use std::time::Duration;
use tokio::net::{TcpSocket, TcpStream};
use tokio::sync::{AcquireError, OwnedSemaphorePermit, Semaphore};
use tokio::time::{Instant, Sleep};
use wasmtime_wasi_http::io::TokioIo;
use wasmtime_wasi_http::{Error, RequestOptions, WasiBody, WasiHttpHooks};

/// Why a request was refused; the text goes to the function's log.
#[derive(Debug, PartialEq, Eq)]
pub enum Refusal {
    /// By name or port: nothing was looked up.
    Name(String),
    /// By the address the name has.
    Address(String),
}

impl fmt::Display for Refusal {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        let (Refusal::Name(why) | Refusal::Address(why)) = self;
        f.write_str(why)
    }
}

const ALLOWLIST: &str = "the project's egress policy is an allow-list";
const ADD: &str = "Add it in Project → Egress if the function should reach it";

/// A function's rules, parsed.
pub struct Policy {
    spec: Egress,
    /// It is a Kild component's, whose rules are in its manifest (component.rs).
    component: bool,
    net: Option<Vec<(Dest, Option<u16>)>>,
}

enum Dest {
    Any,
    Net(IpNet),
    /// "api.example.com", or "*.example.com" for any name below it.
    Name(String),
}

impl Policy {
    pub fn new(spec: Egress) -> Policy {
        let net = spec.net.as_ref().map(|l| l.iter().map(|e| parse_net(e)).collect());
        Policy { spec, component: false, net }
    }

    /// A component's: the hosts its package declares, or any public one.
    pub fn component(hosts: Vec<String>) -> Policy {
        let net = (!hosts.is_empty()).then_some(hosts);
        Policy { component: true, ..Policy::new(Egress { net, ..Egress::default() }) }
    }

    fn not_in_net(&self, what: &str) -> String {
        if self.component {
            return format!(
                "its package declares the hosts it needs (permissions, internet, in manifest.yaml), and {what} is not one of them. Its publisher has to add it there"
            );
        }
        format!(
            "the function's own list of hosts (Permissions, net) does not have {what}. Add it there, or empty the list to use the runner's default"
        )
    }

    /// What can be decided from the name and port alone. Names that cannot be
    /// allowed are never looked up, so a lookup cannot carry data out.
    fn check_name(&self, host: &str, port: u16) -> Result<(), Refusal> {
        if host.parse::<IpAddr>().is_ok() {
            return Ok(()); // check_address decides
        }
        if let Some(net) = &self.net {
            let possible = net.iter().any(|(d, p)| {
                p.is_none_or(|p| p == port)
                    && match d {
                        Dest::Any | Dest::Net(_) => true,
                        Dest::Name(n) => name_matches(n, host),
                    }
            });
            if !possible {
                return Err(Refusal::Name(self.not_in_net(&format!("{host}:{port}"))));
            }
        }
        if self.spec.allowlist && self.spec.cidrs.is_empty() && !self.named(host) {
            return Err(Refusal::Name(format!("{ALLOWLIST} and {host} is not on it. {ADD}")));
        }
        Ok(())
    }

    fn named(&self, host: &str) -> bool {
        self.spec.domains.iter().any(|d| name_matches(d, host))
    }

    /// Whether `ip`, which `host` resolved to (or is), may be connected to.
    fn check_address(&self, node: &Node, host: &str, ip: IpAddr, port: u16) -> Result<(), Refusal> {
        let at = if host.parse() == Ok(ip) { ip.to_string() } else { format!("{host} ({ip})") };
        // An IPv6 address can carry an IPv4 one that a router would reach.
        for a in std::iter::once(ip.to_canonical()).chain(embedded(ip)) {
            if node.allow.iter().any(|n| n.contains(&a)) {
                continue;
            }
            if self.component && node.host.iter().chain(&node.deny).any(|n| n.contains(&a)) {
                return Err(Refusal::Address(format!(
                    "{at} is a private, metadata or special-purpose address, or this server's own. An admin can allow a range with component.wasm.allow_cidrs"
                )));
            }
            if node.host.iter().any(|n| n.contains(&a)) && !loopback(a) {
                if node.host_ports.contains(&port) {
                    continue;
                }
                return Err(Refusal::Address(format!(
                    "{at} is this server's own address or network. An admin can open port {port} on it with hostPorts in the runner's settings, or a range with allowCidrs"
                )));
            }
            if let Some(n) = node.deny.iter().find(|n| n.contains(&a)) {
                return Err(Refusal::Address(format!(
                    "{at} is in {n}: functions may not reach private, metadata and special-purpose addresses. An admin can allow a range with allowCidrs in the runner's settings"
                )));
            }
        }
        if let Some(net) = &self.net {
            let ok = net.iter().any(|(d, p)| {
                p.is_none_or(|p| p == port)
                    && match d {
                        Dest::Any => true,
                        Dest::Net(n) => n.contains(&ip.to_canonical()),
                        Dest::Name(n) => name_matches(n, host),
                    }
            });
            if !ok {
                return Err(Refusal::Address(self.not_in_net(&format!("{at} port {port}"))));
            }
        }
        if self.spec.allowlist && !self.named(host) && !self.spec.cidrs.iter().any(|n| n.contains(&ip.to_canonical())) {
            return Err(Refusal::Address(format!("{ALLOWLIST} and {at} is not on it. {ADD}")));
        }
        Ok(())
    }

    /// The addresses to try, in order. One bad address refuses the name: a
    /// name that has both a public and a private one is an attack or a mistake.
    fn check(&self, node: &Node, host: &str, port: u16, ips: &[IpAddr]) -> Result<Vec<SocketAddr>, Refusal> {
        ips.iter()
            .map(|ip| self.check_address(node, host, *ip, port).map(|()| SocketAddr::new(ip.to_canonical(), port)))
            .collect()
    }
}

fn parse_net(entry: &str) -> (Dest, Option<u16>) {
    let e = entry.trim().to_ascii_lowercase();
    let dest = |s: &str| match s.trim_matches(['[', ']']) {
        "*" => Dest::Any,
        s => match (s.parse::<IpNet>(), s.parse::<IpAddr>()) {
            (Ok(n), _) => Dest::Net(n),
            (_, Ok(ip)) => Dest::Net(ip.into()),
            _ => Dest::Name(s.trim_end_matches('.').to_string()),
        },
    };
    if e.parse::<IpNet>().is_err()
        && e.parse::<IpAddr>().is_err()
        && let Some((host, port)) = e.rsplit_once(':')
        && let Ok(port) = port.parse()
    {
        return (dest(host), Some(port));
    }
    (dest(&e), None)
}

fn name_matches(pattern: &str, name: &str) -> bool {
    match pattern.strip_prefix("*.") {
        Some(rest) => name.strip_suffix(rest).is_some_and(|p| p.len() > 1 && p.ends_with('.')),
        None => name == pattern,
    }
}

fn loopback(ip: IpAddr) -> bool {
    ip.is_loopback() || ip.is_unspecified()
}

/// The IPv4 address inside an IPv6 one that translates to it: IPv4-compatible,
/// NAT64 (RFC 6052), 6to4 (RFC 3056) and Teredo (RFC 4380, stored inverted).
fn embedded(ip: IpAddr) -> Option<IpAddr> {
    let IpAddr::V6(v6) = ip else { return None };
    let o = v6.octets();
    let v4 = |a: [u8; 4]| Some(IpAddr::V4(Ipv4Addr::from(a)));
    match v6.segments() {
        [0, 0, 0, 0, 0, 0, hi, lo] if (hi, lo) != (0, 0) && (hi, lo) != (0, 1) => v4([o[12], o[13], o[14], o[15]]),
        [0x64, 0xff9b, 0, 0, 0, 0, ..] => v4([o[12], o[13], o[14], o[15]]),
        [0x2002, ..] => v4([o[2], o[3], o[4], o[5]]),
        [0x2001, 0, ..] => v4([!o[12], !o[13], !o[14], !o[15]]),
        _ => None,
    }
}

/// What every function's requests share.
pub struct Client {
    tls: Arc<rustls::ClientConfig>,
    connect_timeout: Duration,
    /// The node's rules; replaced when its addresses change.
    pub node: RwLock<Arc<Node>>,
    pub data_api: DataApi,
    lookups: Arc<Semaphore>,
}

impl Client {
    /// `roots` is loaded before the sandbox closes the file system.
    pub fn new(roots: rustls::RootCertStore, connect_timeout: Duration, node: Node) -> Client {
        // Deprecated for lacking post-quantum key exchange; the alternative
        // (aws-lc-rs) needs cmake and a C++ compiler for every target.
        #[allow(deprecated)]
        let provider = Arc::new(rustls::crypto::ring::default_provider());
        let tls = rustls::ClientConfig::builder_with_provider(provider)
            .with_safe_default_protocol_versions()
            .expect("ring supports the default TLS versions")
            .with_root_certificates(roots)
            .with_no_client_auth();
        Client {
            tls: Arc::new(tls),
            connect_timeout,
            node: RwLock::new(Arc::new(node)),
            data_api: DataApi::default(),
            lookups: Arc::new(Semaphore::new(LOOKUPS as usize)),
        }
    }
}

/// The system's certificate authorities, or Mozilla's when it has none.
pub fn roots() -> rustls::RootCertStore {
    let mut store = rustls::RootCertStore::empty();
    store.add_parsable_certificates(rustls_native_certs::load_native_certs().certs);
    if store.is_empty() {
        store.extend(webpki_roots::TLS_SERVER_ROOTS.iter().cloned());
    }
    store
}

/// One call's way out.
#[derive(Clone)]
pub struct Outbound {
    pub client: Arc<Client>,
    pub policy: Arc<Policy>,
    /// Requests at once, for the whole function.
    pub slots: Arc<Semaphore>,
    pub project: Arc<Project>,
    pub stats: Arc<Stats>,
    pub log: Arc<CallLog>,
}

/// Where a request goes: over TLS or not, to which name or address, which port.
pub type Place = (bool, String, u16);

/// None: not an address to send to.
pub fn place(uri: &Uri) -> Option<Place> {
    let tls = uri.scheme() == Some(&Scheme::HTTPS);
    let authority = uri.authority()?;
    // No name is longer (RFC 1035), and a refusal prints it.
    if authority.as_str().contains('@') || authority.host().is_empty() || authority.host().len() > 255 {
        return None;
    }
    let port = match (authority.port_u16(), authority.port()) {
        (Some(p), _) => p,
        (None, Some(_)) => return None,
        (None, None) => {
            if tls {
                443
            } else {
                80
            }
        }
    };
    Some((tls, authority.host().trim_matches(['[', ']']).trim_end_matches('.').to_ascii_lowercase(), port))
}

pub type Sent = (Response<WasiBody>, Box<dyn Future<Output = Result<(), Error>> + Send>);

impl WasiHttpHooks for Outbound {
    fn send_request(
        &mut self,
        request: Request<WasiBody>,
        options: Option<RequestOptions>,
        _: Box<dyn Future<Output = Result<(), Error>> + Send>,
    ) -> Box<dyn Future<Output = Result<Sent, Error>> + Send> {
        let (out, open) = (self.clone(), Open::new(self.stats.clone()));
        Box::new(async move {
            let res = out.send(request, options.unwrap_or_default(), open).await?;
            Ok((res, Box::new(async { Ok(()) }) as Box<dyn Future<Output = _> + Send>))
        })
    }

    // What a guest writes waits in the runner's memory until it is sent.
    fn p2_outgoing_body_buffer_chunks(&mut self) -> usize {
        1
    }
    fn p2_outgoing_body_chunk_size(&mut self) -> usize {
        BODY_CHUNK
    }
    fn p3_outgoing_body_chunk_size(&mut self) -> usize {
        BODY_CHUNK
    }
}

impl Outbound {
    /// Sends a request with a whole body and reads the whole answer, up to
    /// `max` bytes, for what a guest asks through spin.rs.
    pub async fn whole(
        &self,
        req: http::request::Builder,
        body: Vec<u8>,
        max: usize,
        mut hold: impl FnMut(usize) -> Result<(), String>,
    ) -> Result<(http::StatusCode, Vec<u8>), String> {
        let away = |e: Error| format!("Kild's data API could not be reached: {e}");
        let len = body.len();
        let body = http_body_util::Full::new(Bytes::from(body)).map_err(|never| match never {}).boxed_unsync();
        let req = req.header(header::CONTENT_LENGTH, len).body(body).map_err(|e| e.to_string())?;
        let res =
            self.clone().send(req, RequestOptions::default(), Open::new(self.stats.clone())).await.map_err(away)?;
        let status = res.status();
        let (mut body, mut all) = (http_body_util::Limited::new(res.into_body(), max), Vec::new());
        while let Some(frame) = body.frame().await {
            let frame = frame.map_err(|e| {
                format!(
                    "the answer of Kild's data API did not arrive or is over {}, the function's memory limit: {e}",
                    size(max as u64)
                )
            })?;
            let Ok(data) = frame.into_data() else { continue };
            hold(all.len() + data.len())?;
            all.extend_from_slice(&data);
        }
        Ok((status, all))
    }

    fn refuse(&self, host: &str, why: &Refusal) -> Error {
        let whose = if self.policy.component { "component" } else { "function" };
        self.log.line("warn", format!("Kild refused this {whose}'s request to {host}: {why}."));
        match why {
            Refusal::Name(_) => Error::HttpRequestDenied,
            Refusal::Address(_) => Error::DestinationIpProhibited,
        }
    }

    async fn send(
        self,
        mut req: Request<WasiBody>,
        options: RequestOptions,
        open: Open,
    ) -> Result<Response<WasiBody>, Error> {
        // The longest registered one has 17 letters, and this waits for a slot.
        if req.method().as_str().len() > 64 {
            return Err(Error::HttpRequestMethodInvalid);
        }
        if sent(req.headers()) > FIELDS {
            return Err(Error::HttpRequestHeaderSectionSize(Some(FIELDS as u32)));
        }
        let slot = self.slots.clone().acquire_owned().await.map_err(|_| Error::ConnectionLimitReached)?;
        let to = place(req.uri()).ok_or(Error::HttpRequestUriInvalid)?;
        let authority = req.uri().authority().ok_or(Error::HttpRequestUriInvalid)?.clone();
        self.stats.requests.fetch_add(1, Relaxed);

        let until = Instant::now()
            + options.connect_timeout.unwrap_or(self.client.connect_timeout).min(self.client.connect_timeout);
        let data_api = if self.policy.component {
            None
        } else {
            let route = self.client.data_api.route(&self.log.function, &to, req.uri().path());
            route.map_err(|why| self.refuse(&to.1, &why))?
        };
        let (tls, host, port) = to;
        let (tls, addrs, device, slot, key) = if let Some((address, key)) = data_api {
            (false, vec![address], "", slot, Some(key))
        } else {
            self.policy.check_name(&host, port).map_err(|why| self.refuse(&host, &why))?;
            let places = [self.project.lookups.clone(), self.client.lookups.clone()];
            let (ips, slot) = lookup(&host, until, places, slot).await?;
            let node = self.client.node.read().unwrap().clone();
            let addrs = self.policy.check(&node, &host, port, &ips).map_err(|why| self.refuse(&host, &why))?;
            (tls, addrs, self.policy.spec.device.as_str(), slot, None)
        };
        let tcp = connect(&addrs, device, until).await.inspect_err(|e| {
            if let (Error::Connect(e), false) = (e, device.is_empty()) {
                self.log.line("warn", format!(
                    "The request to {host} did not leave: the project's egress goes through {device}, and connecting through it failed ({e}). Check that the egress gateway is up."
                ));
            }
        })?;
        let _ = tcp.set_nodelay(true);
        let stream: Box<dyn Stream> = if tls {
            let name = match host.parse::<IpAddr>() {
                Ok(ip) => rustls::pki_types::ServerName::from(ip),
                Err(_) => host.clone().try_into().map_err(|_| Error::HttpRequestUriInvalid)?,
            };
            let connector = tokio_rustls::TlsConnector::from(self.client.tls.clone());
            let shake = tokio::time::timeout_at(until, connector.connect(name, tcp)).await;
            Box::new(shake.map_err(|_| Error::ConnectionTimeout)?.map_err(Error::Tls)?)
        } else {
            Box::new(tcp)
        };

        // The Host a server sees is the one that was checked, always.
        let shown = HeaderValue::from_str(authority.as_str()).map_err(|_| Error::HttpRequestUriInvalid)?;
        req.headers_mut().insert(header::HOST, shown);
        // The data API takes a function's token only from that function: these are never the guest's own.
        if let Some(key) = key {
            let id = HeaderValue::from_str(&self.log.function).map_err(|_| Error::HttpProtocolError)?;
            req.headers_mut().insert("x-kild-door", key);
            req.headers_mut().insert("x-kild-function", id);
        }
        let path = req.uri().path_and_query().map_or("/", |p| p.as_str());
        *req.uri_mut() = path.parse().map_err(|_| Error::HttpRequestUriInvalid)?;
        let (stats, log, to) = (self.stats.clone(), self.log.clone(), host.clone());
        let req = req.map(|b| {
            b.map_frame(move |mut f| {
                if let Some(t) = f.trailers_mut().filter(|t| sent(t) > FIELDS) {
                    t.clear();
                    log.line("warn", format!("The trailers of the request to {to} were left out: they take more than {} when sent. A name counts again for each of its values.", size(FIELDS as u64)));
                }
                stats.tx.fetch_add(f.data_ref().map_or(0, |d| d.len() as u64), Relaxed);
                f
            })
            .boxed_unsync()
        });

        let (mut sender, conn) =
            hyper::client::conn::http1::Builder::new().max_buf_size(FIELDS).handshake(TokioIo::new(stream)).await?;
        let conn = AbortOnDrop(tokio::spawn(async move { _ = conn.await }));
        let first = options.first_byte_timeout.unwrap_or(Duration::MAX);
        let mut res = match tokio::time::timeout(first, sender.send_request(req)).await {
            Ok(res) => res?,
            Err(_) => return Err(Error::ConnectionReadTimeout),
        };
        // Each is a piece of the connection's buffer and would keep all of it.
        for v in res.headers_mut().values_mut() {
            *v = HeaderValue::from_bytes(v.as_bytes()).map_err(|_| Error::HttpProtocolError)?;
        }
        let gap = options.between_bytes_timeout;
        Ok(res.map(|inner| {
            Answer { inner, gap, timer: None, stats: self.stats, _conn: conn, _slot: slot, _open: open }.boxed_unsync()
        }))
    }
}

/// Looks a name up. The system's resolver cannot be stopped: a lookup given
/// up goes on on its thread, for as long as the name servers keep it
/// waiting. It keeps its places until then, so that one project cannot take
/// every thread that others need for theirs (and for deploys).
async fn lookup(
    host: &str,
    until: Instant,
    [mine, all]: [Arc<Semaphore>; 2],
    slot: OwnedSemaphorePermit,
) -> Result<(Vec<IpAddr>, OwnedSemaphorePermit), Error> {
    if let Ok(ip) = host.parse() {
        return Ok((vec![ip], slot));
    }
    let places = async move { Ok::<_, AcquireError>((mine.acquire_owned().await?, all.acquire_owned().await?)) };
    let places = match tokio::time::timeout_at(until, places).await {
        Ok(Ok(places)) => places,
        _ => return Err(Error::DnsTimeout),
    };
    let name = host.to_string();
    let work = tokio::task::spawn_blocking(move || {
        let found = (name.as_str(), 0).to_socket_addrs().map(|all| all.map(|a| a.ip()).collect::<Vec<_>>());
        drop(places);
        (found, slot)
    });
    let failed = |e: String| Error::DnsError { rcode: Some(e), info_code: None };
    let (found, slot) = match tokio::time::timeout_at(until, work).await {
        Err(_) => return Err(Error::DnsTimeout),
        Ok(Err(e)) => return Err(failed(e.to_string())),
        Ok(Ok(done)) => done,
    };
    let mut ips = Vec::new();
    for ip in found.map_err(|e| failed(e.to_string()))? {
        if !ips.contains(&ip) {
            ips.push(ip);
        }
    }
    if ips.is_empty() {
        return Err(Error::DestinationNotFound);
    }
    Ok((ips, slot))
}

/// Tries the addresses in the resolver's order, each with a fair share of the
/// time left.
async fn connect(addrs: &[SocketAddr], device: &str, until: Instant) -> Result<TcpStream, Error> {
    let mut last = Error::DestinationNotFound;
    for (i, addr) in addrs.iter().enumerate() {
        let left = until.saturating_duration_since(Instant::now()) / (addrs.len() - i) as u32;
        let socket = if addr.is_ipv4() { TcpSocket::new_v4() } else { TcpSocket::new_v6() }.map_err(Error::Connect)?;
        if !device.is_empty() {
            bind_device(&socket, device).map_err(Error::Connect)?;
        }
        match tokio::time::timeout(left, socket.connect(*addr)).await {
            Ok(Ok(stream)) => return Ok(stream),
            Ok(Err(e)) => last = Error::Connect(e),
            Err(_) => last = Error::ConnectionTimeout,
        }
    }
    Err(last)
}

#[cfg(target_os = "linux")]
fn bind_device(socket: &TcpSocket, device: &str) -> io::Result<()> {
    socket.bind_device(Some(device.as_bytes()))
}

/// Without a way to choose the interface nothing may leave.
#[cfg(not(target_os = "linux"))]
fn bind_device(_: &TcpSocket, device: &str) -> io::Result<()> {
    Err(io::Error::new(io::ErrorKind::Unsupported, format!("this system cannot send through {device}")))
}

trait Stream: tokio::io::AsyncRead + tokio::io::AsyncWrite + Send + Unpin {}
impl<T: tokio::io::AsyncRead + tokio::io::AsyncWrite + Send + Unpin> Stream for T {}

struct AbortOnDrop(tokio::task::JoinHandle<()>);
impl Drop for AbortOnDrop {
    fn drop(&mut self) {
        self.0.abort();
    }
}

/// A response body that keeps its connection and its slot until it is done.
struct Answer {
    inner: hyper::body::Incoming,
    gap: Option<Duration>,
    timer: Option<Pin<Box<Sleep>>>,
    stats: Arc<Stats>,
    _conn: AbortOnDrop,
    _slot: OwnedSemaphorePermit,
    _open: Open,
}

impl Body for Answer {
    type Data = Bytes;
    type Error = Error;

    fn poll_frame(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<Option<Result<Frame<Bytes>, Error>>> {
        if let Poll::Ready(frame) = Pin::new(&mut self.inner).poll_frame(cx) {
            self.timer = None;
            if let Some(Ok(f)) = &frame {
                self.stats.rx.fetch_add(f.data_ref().map_or(0, |d| d.len() as u64), Relaxed);
            }
            return Poll::Ready(frame.map(|f| f.map_err(Error::from)));
        }
        let Some(gap) = self.gap else { return Poll::Pending };
        let timer = self.timer.get_or_insert_with(|| Box::pin(tokio::time::sleep(gap)));
        timer.as_mut().poll(cx).map(|()| Some(Err(Error::ConnectionReadTimeout)))
    }
    fn is_end_stream(&self) -> bool {
        self.inner.is_end_stream()
    }
    fn size_hint(&self) -> SizeHint {
        self.inner.size_hint()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn nets(l: &[&str]) -> Vec<IpNet> {
        l.iter().map(|s| s.parse().unwrap()).collect()
    }

    /// The lists the Go component sends (plugins/egress/direct), shortened.
    fn node() -> Node {
        Node {
            deny: nets(&[
                "0.0.0.0/8",
                "10.0.0.0/8",
                "100.64.0.0/10",
                "127.0.0.0/8",
                "169.254.0.0/16",
                "172.16.0.0/12",
                "192.168.0.0/16",
                "224.0.0.0/4",
                "::/128",
                "::1/128",
                "64:ff9b:1::/48",
                "fc00::/7",
                "fe80::/10",
            ]),
            allow: nets(&["10.9.0.0/16"]),
            host: nets(&["8.8.4.4/32", "127.0.0.0/8"]),
            host_ports: vec![443],
        }
    }

    fn check(p: &Policy, host: &str, port: u16, ips: &[&str]) -> Result<usize, Refusal> {
        p.check_name(host, port)?;
        let ips: Vec<IpAddr> = ips.iter().map(|s| s.parse().unwrap()).collect();
        p.check(&node(), host, port, &ips).map(|a| a.len())
    }

    #[test]
    fn an_open_policy_still_refuses_inside_addresses() {
        let p = Policy::new(Egress::default());
        assert_eq!(check(&p, "example.com", 443, &["1.1.1.1", "2606:4700::1111"]), Ok(2));
        for ip in [
            "127.0.0.1",
            "0.0.0.0",
            "10.0.0.5",
            "169.254.169.254",
            "192.168.1.1",
            "100.100.100.200",
            "::1",
            "::",
            "fd00:ec2::254",
            "fe80::1",
            // The same addresses in IPv6 clothes.
            "::ffff:127.0.0.1",
            "::ffff:169.254.169.254",
            "::10.0.0.5",
            "64:ff9b::a9fe:a9fe",
            "2002:a9fe:a9fe::1",
            "2001:0:1:2:3:4:5601:5601",
        ] {
            assert!(matches!(check(&p, "rebind.example.com", 80, &[ip]), Err(Refusal::Address(_))), "{ip} by name");
            assert!(matches!(check(&p, ip, 80, &[ip]), Err(Refusal::Address(_))), "{ip} itself");
        }
        assert!(check(&p, "both.example.com", 80, &["1.1.1.1", "127.0.0.1"]).is_err(), "one bad address refuses all");
        assert_eq!(check(&p, "db.internal", 80, &["10.9.1.1"]), Ok(1), "the admin's exception");
    }

    #[test]
    fn this_server_is_reachable_on_open_ports_only() {
        let p = Policy::new(Egress::default());
        assert_eq!(check(&p, "app.example.com", 443, &["8.8.4.4"]), Ok(1));
        assert!(check(&p, "app.example.com", 22, &["8.8.4.4"]).unwrap_err().to_string().contains("hostPorts"));
        assert!(check(&p, "localhost", 443, &["127.0.0.1"]).is_err(), "loopback never, whatever the port");
    }

    #[test]
    fn the_allow_list_holds_by_name_and_by_range() {
        let list = |cidrs: &[&str]| {
            Policy::new(Egress {
                allowlist: true,
                cidrs: nets(cidrs),
                domains: vec!["api.stripe.com".into(), "*.github.com".into()],
                ..Egress::default()
            })
        };
        let p = list(&[]);
        assert_eq!(check(&p, "api.stripe.com", 443, &["1.1.1.1"]), Ok(1));
        assert_eq!(check(&p, "a.b.github.com", 443, &["1.1.1.1"]), Ok(1));
        for host in ["github.com", "evilgithub.com", "api.stripe.com.evil.com", "x.api.stripe.com"] {
            let why = check(&p, host, 443, &["1.1.1.1"]).unwrap_err();
            assert!(matches!(&why, Refusal::Name(w) if w.contains("egress policy") && w.contains(host)), "{why}");
        }
        assert!(
            matches!(check(&p, "1.1.1.1", 443, &["1.1.1.1"]), Err(Refusal::Address(_))),
            "an address is not a name"
        );
        assert!(check(&p, "api.stripe.com", 443, &["10.0.0.1"]).is_err(), "an allowed name cannot point inside");
        let p = list(&["9.9.9.0/24"]);
        assert_eq!(check(&p, "dns.example.com", 443, &["9.9.9.9"]), Ok(1));
        assert!(check(&p, "other.example.com", 443, &["1.1.1.1"]).is_err());
        let none = Policy::new(Egress { allowlist: true, ..Egress::default() });
        assert!(check(&none, "example.com", 443, &["1.1.1.1"]).is_err(), "an empty list allows nothing");
    }

    #[test]
    fn the_functions_own_list_only_narrows() {
        let own = |l: &[&str]| {
            Policy::new(Egress { net: Some(l.iter().map(|s| s.to_string()).collect()), ..Egress::default() })
        };
        let p = own(&["api.example.com:443", "9.9.9.9", "[2620:fe::fe]:53", "*.cdn.example.com"]);
        assert_eq!(check(&p, "api.example.com", 443, &["1.1.1.1"]), Ok(1));
        assert_eq!(check(&p, "a.cdn.example.com", 80, &["1.1.1.1"]), Ok(1));
        assert_eq!(check(&p, "9.9.9.9", 853, &["9.9.9.9"]), Ok(1));
        assert_eq!(check(&p, "2620:fe::fe", 53, &["2620:fe::fe"]), Ok(1));
        assert!(check(&p, "2620:fe::fe", 54, &["2620:fe::fe"]).is_err());
        let why = check(&p, "api.example.com", 80, &["1.1.1.1"]).unwrap_err().to_string();
        assert!(why.contains("Permissions, net"), "{why}");
        assert!(check(&own(&[]), "example.com", 80, &["1.1.1.1"]).is_err(), "an empty list allows nothing");
        assert_eq!(check(&own(&["*"]), "example.com", 80, &["1.1.1.1"]), Ok(1));
        assert!(check(&own(&["*"]), "example.com", 80, &["10.0.0.1"]).is_err());
    }

    #[test]
    fn a_component_reaches_the_hosts_it_declares() {
        let of = |hosts: &[&str]| Policy::component(hosts.iter().map(|h| h.to_string()).collect());
        let p = of(&["api.example.com", "*.example.org"]);
        assert_eq!(check(&p, "api.example.com", 443, &["1.1.1.1"]), Ok(1));
        assert_eq!(check(&p, "a.example.org", 443, &["1.1.1.1"]), Ok(1));
        let why = check(&p, "evil.com", 443, &["1.1.1.1"]).unwrap_err();
        assert!(matches!(&why, Refusal::Name(w) if w.contains("manifest.yaml")), "never looked up: {why}");
        assert!(check(&p, "1.1.1.1", 443, &["1.1.1.1"]).is_err());
        assert_eq!(check(&of(&[]), "evil.com", 443, &["1.1.1.1"]), Ok(1), "without hosts: any public one");
        // Declared or not: nothing inside, and not this server on any port.
        for p in [&p, &of(&[])] {
            for ip in ["127.0.0.1", "8.8.4.4", "169.254.169.254", "::ffff:10.0.0.1", "64:ff9b::a9fe:a9fe"] {
                let why = check(p, "api.example.com", 443, &[ip]).unwrap_err().to_string();
                assert!(why.contains("component.wasm.allow_cidrs"), "{ip}: {why}");
            }
        }
        assert_eq!(check(&p, "api.example.com", 443, &["10.9.0.1"]), Ok(1), "the admin's exception");
    }

    #[tokio::test]
    async fn the_data_api_is_never_looked_up() {
        let client = Arc::new(Client::new(rustls::RootCertStore::empty(), Duration::from_secs(5), node()));
        client.lookups.close(); // every lookup fails from here on
        let (events, mut lines) = crate::control::Events::channel();
        let project = Arc::new(Project::new(100, 1, 1, 1));
        let out = Outbound {
            client: client.clone(),
            policy: Arc::new(Policy::new(Egress::default())),
            slots: Arc::new(Semaphore::new(1)),
            project: project.clone(),
            stats: Arc::default(),
            log: Arc::new(CallLog {
                events,
                function: "f".into(),
                invocation: "i".into(),
                trace: "".into(),
                span: "".into(),
                max_lines: 10,
                max_line: 1000,
                lines: Default::default(),
                project,
                lost: Arc::default(),
            }),
        };
        let ask = |url: &str| {
            let body = http_body_util::Empty::new().map_err(|e| match e {}).boxed_unsync();
            let options =
                RequestOptions { first_byte_timeout: Some(Duration::from_millis(50)), ..RequestOptions::default() };
            out.clone().send(Request::get(url).body(body).unwrap(), options, Open::new(out.stats.clone()))
        };
        assert!(matches!(ask("http://other.internal/").await, Err(Error::DnsTimeout)));
        assert!(matches!(ask("http://kild.internal/").await, Err(Error::HttpRequestDenied)));
        let Ok(crate::control::Event::Log(line)) = lines.try_recv() else { panic!("it says nothing") };
        assert!(line.text.contains("kild.internal") && line.text.contains("Settings → Components"), "{}", line.text);
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let access = serde_json::json!({"f": {"token": "kdt_x", "ends": 1, "origin": ""}});
        client
            .data_api
            .set(
                listener.local_addr().unwrap(),
                crate::config::Token("key".into()),
                serde_json::from_value(access).unwrap(),
            )
            .unwrap();
        // It got there, and nobody answers.
        assert!(matches!(ask("http://kild.internal/").await, Err(Error::ConnectionReadTimeout)));
    }

    #[tokio::test]
    async fn a_lookup_given_up_keeps_its_slot_until_it_ends() {
        // A resolver that answers at once is not given up: then the next round tells.
        for _ in 0..200 {
            let all = [1; 3].map(|n| Arc::new(Semaphore::new(n)));
            let [slots, project, client] = all.clone();
            let slot = slots.clone().acquire_owned().await.unwrap();
            let got = lookup("name.invalid", Instant::now(), [project, client], slot).await;
            let held = all.each_ref().map(|s| s.available_permits()) == [0; 3];
            for s in all {
                let back = tokio::time::timeout(Duration::from_secs(60), s.acquire()).await;
                assert!(back.is_ok(), "given back");
            }
            if matches!(got, Err(Error::DnsTimeout)) && held {
                return;
            }
        }
        panic!("no lookup that was given up held its places while its thread still ran");
    }
}
