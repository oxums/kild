//! The way to an address: TCP (through an HTTP proxy where the machine has
//! one), TLS, and just enough HTTP/1.1 for the info document, the sign-in and
//! the WebSocket upgrade. The only redirect it follows is from http to https on
//! the same host and path (`reach`): the sign-in must not reach a host nobody
//! typed.

use crate::address::Address;
use crate::proxy::{self, Proxy};
use crate::store::{Settings, Token};
use crate::{Fault, Kind, Service, clean, version, wire};
use std::io;
use std::net::SocketAddr;
use std::path::Path;
use std::sync::{Arc, OnceLock};
use std::time::Duration;
use tokio::io::{AsyncRead, AsyncReadExt, AsyncWrite, AsyncWriteExt};
use tokio::net::TcpStream;
use tokio::time::timeout;
use tokio_rustls::TlsConnector;
use tokio_rustls::rustls::pki_types::pem::PemObject;
use tokio_rustls::rustls::pki_types::{CertificateDer, ServerName};
use tokio_rustls::rustls::{self, CertificateError, ClientConfig, RootCertStore};
use tokio_tungstenite::WebSocketStream;
use tokio_tungstenite::tungstenite::handshake::{client::generate_key, derive_accept_key};
use tokio_tungstenite::tungstenite::protocol::{Role, WebSocketConfig};

/// The most a response's head and body may take.
const MAX_HEAD: usize = 32 << 10;
const MAX_BODY: usize = 64 << 10;

/// RFC 8305: how long one address gets before the next is tried beside it.
const STAGGER: Duration = Duration::from_millis(250);

pub trait Io: AsyncRead + AsyncWrite + Send + Unpin {}
impl<T: AsyncRead + AsyncWrite + Send + Unpin> Io for T {}
pub type Stream = Box<dyn Io>;

/// What an address says about itself, checked.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Info {
    /// The service's name.
    pub name: String,
    /// The service's own port, the one to open locally.
    pub port: u16,
    /// That is a UDP port.
    pub udp: bool,
    pub sign_in: bool,
    /// The paths of the device grant; None: only a machine token gets in.
    pub grant: Option<Grant>,
    pub up: Up,
}

/// Whether the service takes connections, as Kild says.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Up {
    /// Kild did not say: an older one, or it wants a sign-in first.
    Unknown,
    /// It runs, or sleeps until the next connection.
    Yes,
    /// Not now, and why.
    No(Fault),
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Grant {
    pub device: String,
    pub token: String,
}

/// The way to one address.
#[derive(Clone)]
pub struct Net {
    pub address: Address,
    pub settings: Settings,
    proxies: proxy::Settings,
    tls: Option<TlsConnector>,
    /// The same address over https, once the http one has sent us there.
    https: OnceLock<Address>,
}

/// Finds the way to an address and asks what it is. An http address that only
/// sends its visitors to https becomes the https one, so use and save
/// `net.address` from here on, not the one given.
pub async fn reach(address: &Address, ca: Option<&Path>, settings: &Settings) -> Result<(Net, Info), Fault> {
    async fn find(a: Address, ca: Option<&Path>, settings: &Settings) -> Result<Net, Fault> {
        let (ca, s) = (ca.map(Path::to_owned), settings.clone());
        tokio::task::spawn_blocking(move || Net::new(&a, ca.as_deref(), &s))
            .await
            .unwrap_or_else(|e| Err(Fault::new("kild-tcp could not start", format!("{e}."), "Report this as a bug in kild-tcp.")))
    }
    let mut net = find(address.clone(), ca, settings).await?;
    let mut info = net.info(None).await;
    if let Some(https) = net.https.get().cloned() {
        net = find(https, ca, settings).await?;
        info = net.info(None).await;
    }
    info.map(|i| (net, i))
}

struct Head {
    status: u16,
    headers: Vec<(String, String)>,
}

impl Head {
    fn get(&self, name: &str) -> Option<&str> {
        self.headers.iter().find(|(n, _)| n.eq_ignore_ascii_case(name)).map(|(_, v)| v.as_str())
    }
}

/// An HTTP answer.
pub struct Response {
    pub status: u16,
    pub body: Vec<u8>,
}

impl Net {
    /// Finds this machine's proxy and certificates. It reads files, the
    /// certificate store and, on Windows and macOS, runs a system program:
    /// call it off the async threads.
    pub fn new(address: &Address, ca: Option<&Path>, settings: &Settings) -> Result<Net, Fault> {
        // shortcut: read once per tunnel; a laptop whose system proxy changes needs the address switched off and on.
        Net::with(address, ca, proxy::detect(address.secure)?, settings)
    }

    pub fn with(address: &Address, ca: Option<&Path>, proxies: proxy::Settings, settings: &Settings) -> Result<Net, Fault> {
        let tls = if address.secure { Some(tls(ca)?) } else { None };
        Ok(Net { address: address.clone(), settings: settings.clone(), proxies, tls, https: OnceLock::new() })
    }

    /// Opens a connection to the address's host, ready for HTTP.
    pub async fn connect(&self) -> Result<Stream, Fault> {
        let limit = Settings::secs(self.settings.connect_timeout);
        let a = &self.address;
        let tcp = match self.proxies.for_host(&a.host) {
            None => dial(&a.host, a.port, limit).await.map_err(|e| self.unreachable(e, limit))?,
            Some(p) => {
                let mut s = dial(&p.host, p.port, limit).await.map_err(|e| proxy_unreachable(p, e, limit))?;
                timeout(limit, through(&mut s, p, a)).await.unwrap_or_else(|_| Err(proxy_unreachable(p, Dial::Timeout, limit)))?;
                s
            }
        };
        let Some(tls) = &self.tls else { return Ok(Box::new(tcp)) };
        let name = ServerName::try_from(a.host.clone())
            .map_err(|_| Fault::new(format!("{:?} is not a host name", a.host), "TLS needs a real host name or IP address.", "Check the address for typos."))?;
        match timeout(limit, tls.connect(name, tcp)).await {
            Ok(Ok(s)) => Ok(Box::new(s)),
            Ok(Err(e)) => Err(self.tls_fault(&e)),
            Err(_) => Err(self.unreachable(Dial::Timeout, limit)),
        }
    }

    fn unreachable(&self, e: Dial, limit: Duration) -> Fault {
        let at = self.address.authority();
        let online = "Check that this machine is online and the address is spelled right.";
        match e {
            Dial::Dns(e) => Fault::new(format!("Can't find {}", self.address.host), format!("Its name did not resolve: {e}."), online),
            Dial::Timeout => Fault::new(
                format!("{at} does not answer"),
                format!("Nothing came back within {} seconds. A firewall may drop the traffic.", limit.as_secs()),
                "Check your network. Where only a proxy leads out, set HTTPS_PROXY=http://proxy:port.",
            ),
            Dial::Io(e) if e.kind() == io::ErrorKind::ConnectionRefused => Fault::new(
                format!("{at} refused the connection"),
                "The machine is there, but nothing listens on that port.",
                "Check the address, or ask its owner whether Kild runs.",
            ),
            Dial::Io(e) => Fault::new(format!("Can't reach {at}"), format!("The system says: {e}."), online),
        }
        .kind(Kind::Retry)
    }

    fn tls_fault(&self, e: &io::Error) -> Fault {
        let host = &self.address.host;
        let why = e.get_ref().and_then(|e| e.downcast_ref::<rustls::Error>());
        let cert = match why {
            Some(rustls::Error::InvalidCertificate(c)) => c,
            Some(rustls::Error::InvalidMessage(_)) => {
                return Fault::new(
                    format!("{} does not speak HTTPS", self.address.authority()),
                    "Something else answered where TLS was expected: a plain HTTP server, or a network login page.",
                    "Open the address in a browser to see what answers. An address without TLS starts with http://.",
                );
            }
            Some(rustls::Error::AlertReceived(a)) => {
                return Fault::new(
                    format!("{host} refused the TLS connection"),
                    format!("It answered with the alert {a:?}: it probably has no certificate for this name yet."),
                    "Try again in a few minutes. If it stays, ask the address's owner to check its certificate.",
                );
            }
            _ => {
                return Fault::new(
                    format!("The TLS connection to {host} broke off"),
                    format!("The system says: {e}."),
                    "Try again. If it stays, a firewall may be cutting it.",
                )
                .kind(Kind::Retry);
            }
        };
        let days = |a: rustls::pki_types::UnixTime, b: rustls::pki_types::UnixTime| a.as_secs().saturating_sub(b.as_secs()).div_ceil(86_400);
        let expired = |ago: String| {
            Fault::new(
                format!("The certificate of {host} has expired"),
                format!("By this machine's clock it ended{ago}."),
                "Check this machine's date and time. If they are right, ask the address's owner to renew the certificate.",
            )
        };
        let early = |ahead: String| {
            Fault::new(
                format!("The certificate of {host} is not valid yet"),
                format!("By this machine's clock it starts{ahead}. The clock is probably behind."),
                "Set this machine's date and time (turn on automatic time), then try again.",
            )
        };
        match cert {
            CertificateError::Expired => expired(String::new()),
            CertificateError::ExpiredContext { time, not_after } => expired(format!(" {} days ago", days(*time, *not_after))),
            CertificateError::NotValidYet => early(String::new()),
            CertificateError::NotValidYetContext { time, not_before } => early(format!(" in {} days", days(*not_before, *time))),
            CertificateError::NotValidForName | CertificateError::NotValidForNameContext { .. } => {
                let names = match cert {
                    CertificateError::NotValidForNameContext { presented, .. } if !presented.is_empty() => {
                        format!("It is for {}.", clean(&presented.join(", "), 200))
                    }
                    _ => "It names other hosts.".to_owned(),
                };
                Fault::new(
                    format!("The certificate is not for {host}"),
                    names,
                    "Check the address for typos. If it is right, its owner has to add this name to the certificate.",
                )
            }
            CertificateError::UnknownIssuer => Fault::new(
                format!("The certificate of {host} is not trusted"),
                "This machine does not know who issued it: a private certificate authority, or a proxy that opens HTTPS traffic.",
                "Get that authority's certificate (PEM) from the address's owner or your IT, and pass it: --ca <file>",
            ),
            c => Fault::new(
                format!("The certificate of {host} can't be used"),
                format!("{c}."),
                "Ask the address's owner to check it. For a private certificate authority pass its certificate: --ca <file>",
            ),
        }
    }

    /// One request, its answer's head, and what came after the head.
    async fn exchange(&self, request: String) -> Result<(Stream, Head, Vec<u8>), Fault> {
        let mut s = self.connect().await?;
        let limit = Settings::secs(self.settings.request_timeout);
        let answer = async {
            s.write_all(request.as_bytes()).await?;
            s.flush().await?;
            read_head(&mut s).await
        };
        let (head, rest) = match timeout(limit, answer).await {
            Ok(r) => r.map_err(|e| self.broken(&e))?,
            Err(_) => {
                return Err(Fault::new(
                    format!("{} did not answer in time", self.address.authority()),
                    format!("It took the request but said nothing for {} seconds.", limit.as_secs()),
                    "Try again. If it stays, ask the address's owner to check Kild.",
                )
                .kind(Kind::Retry));
            }
        };
        if (300..400).contains(&head.status) {
            let to = clean(head.get("location").unwrap_or("somewhere else"), 200);
            let own = |a: &Address| a.secure && !self.address.secure && a.host == self.address.host && a.base == self.address.base;
            let fix = match head.get("location").and_then(|l| Address::parse(l).ok()).filter(own) {
                Some(a) => format!("Use the https address: {}", self.https.get_or_init(|| a)),
                None => "Open that page in a browser to see what it wants, or copy the address again from Kild.".to_owned(),
            };
            return Err(Fault::new(
                format!("{} sends visitors elsewhere", self.address),
                format!("It redirects to {to}. kild-tcp does not follow, so your sign-in stays with this address."),
                fix,
            ));
        }
        Ok((s, head, rest))
    }

    fn broken(&self, e: &io::Error) -> Fault {
        if e.kind() == io::ErrorKind::InvalidData {
            return Fault::new(format!("{} does not speak HTTP", self.address.authority()), format!("{e}."), "Check the address and its port.");
        }
        Fault::new(format!("The connection to {} broke off", self.address.authority()), format!("The system says: {e}."), "Try again.").kind(Kind::Retry)
    }

    /// The first lines of a request to a path of the address's own origin.
    fn request(&self, method: &str, path: &str) -> String {
        format!("{method} {path} HTTP/1.1\r\nHost: {}\r\nUser-Agent: kild-tcp/{}\r\n", self.address.authority(), version())
    }

    async fn answer(&self, request: String) -> Result<Response, Fault> {
        let (mut s, head, rest) = self.exchange(request).await?;
        let body = timeout(Settings::secs(self.settings.request_timeout), read_body(&mut s, &head, rest)).await;
        let body = body.unwrap_or_else(|_| Err(io::ErrorKind::TimedOut.into())).map_err(|e| self.broken(&e))?;
        Ok(Response { status: head.status, body })
    }

    pub async fn get(&self, path: &str) -> Result<Response, Fault> {
        self.ask(path, None).await
    }

    async fn ask(&self, path: &str, token: Option<&Token>) -> Result<Response, Fault> {
        self.answer(self.request("GET", path) + &bearer(token) + "Accept: application/json, text/plain\r\nConnection: close\r\n\r\n").await
    }

    /// Posts a form. The names and values are encoded here.
    pub async fn post(&self, path: &str, form: &[(&str, &str)]) -> Result<Response, Fault> {
        let body = form.iter().map(|(k, v)| format!("{}={}", encode(k), encode(v))).collect::<Vec<_>>().join("&");
        self.answer(format!(
            "{}Accept: application/json\r\nContent-Type: application/x-www-form-urlencoded\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
            self.request("POST", path),
            body.len()
        ))
        .await
    }

    fn root(&self) -> &str {
        if self.address.base.is_empty() { "/" } else { &self.address.base }
    }

    /// Asks the address what it is. How the service is, a protected one tells
    /// only to who may connect.
    pub async fn info(&self, token: Option<&Token>) -> Result<Info, Fault> {
        let r = self.ask(self.root(), token).await?;
        match r.status {
            200 => read_info(&r.body, self.address.id()).map_err(|why| {
                Fault::new(
                    format!("{} is not a Kild address this kild-tcp can open", self.address),
                    why,
                    "Copy the address again from Kild: the service's Settings › Networking, HTTP address next to the port.",
                )
            }),
            401 | 403 | 404 | 410 | 429 | 500..=599 => Err(wire::refused(r.status, &r.body)),
            s => Err(Fault::new(
                format!("{} is not a Kild address this kild-tcp can open", self.address),
                format!("It answered {s} to a question every such address answers."),
                "Copy the address again from Kild.",
            )),
        }
    }

    /// Opens the WebSocket that carries one TCP connection, or the datagrams of one socket.
    pub async fn upgrade(&self, token: Option<&Token>, udp: bool) -> Result<WebSocketStream<Stream>, Fault> {
        let key = generate_key();
        let protocol = if udp { wire::SUBPROTOCOL_UDP } else { wire::SUBPROTOCOL };
        let mut req = self.request("GET", self.root());
        req += &format!(
            "Connection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: {key}\r\nSec-WebSocket-Protocol: {protocol}\r\n"
        );
        req += &bearer(token);
        req += "\r\n";
        let (mut s, head, rest) = self.exchange(req).await?;
        if head.status != 101 {
            let body = timeout(Settings::secs(self.settings.request_timeout), read_body(&mut s, &head, rest)).await;
            let body = body.ok().and_then(Result::ok).unwrap_or_default();
            // It names the protocol it wants instead. An address never changes from UDP to TCP.
            if udp && head.status == 426 && body.windows(wire::SUBPROTOCOL.len()).any(|w| w == wire::SUBPROTOCOL.as_bytes()) {
                return Err(wire::older());
            }
            return Err(wire::refused(head.status, &body));
        }
        if head.get("sec-websocket-accept") != Some(&derive_accept_key(key.as_bytes())) || head.get("sec-websocket-protocol") != Some(protocol) {
            return Err(Fault::new(
                format!("{} answered as something else", self.address),
                format!("A WebSocket opened, but it does not speak {protocol}."),
                "Update kild-tcp, or copy the address again from Kild.",
            ));
        }
        let limits = WebSocketConfig::default().max_message_size(Some(wire::MAX_MESSAGE)).max_frame_size(Some(wire::MAX_MESSAGE));
        Ok(WebSocketStream::from_partially_read(s, rest, Role::Client, Some(limits)).await)
    }
}

fn bearer(token: Option<&Token>) -> String {
    token.filter(|t| t.secret.fits_header()).map_or(String::new(), |t| format!("Authorization: Bearer {}\r\n", t.secret.expose()))
}

/// Reads the info document; the error says what is wrong with it.
fn read_info(body: &[u8], id: &str) -> Result<Info, String> {
    #[derive(serde::Deserialize)]
    #[serde(rename_all = "camelCase")]
    struct Raw {
        protocol: String,
        #[serde(default)]
        name: String,
        port: u16,
        #[serde(default)]
        sign_in: bool,
        device: Option<String>,
        token: Option<String>,
        #[serde(default)]
        state: String,
        #[serde(default)]
        title: String,
        #[serde(default)]
        detail: String,
    }
    let r: Raw = serde_json::from_slice(body).map_err(|_| "Another web page answers there.".to_owned())?;
    let udp = r.protocol == wire::SUBPROTOCOL_UDP;
    if !udp && r.protocol != wire::SUBPROTOCOL {
        return Err(format!(
            "It speaks {:?}, this kild-tcp speaks {} and {}. Updating kild-tcp may help.",
            clean(&r.protocol, 40),
            wire::SUBPROTOCOL,
            wire::SUBPROTOCOL_UDP
        ));
    }
    if r.port == 0 {
        return Err("It names port 0, which is no port.".into());
    }
    let grant = match (r.device, r.token) {
        (Some(device), Some(token)) if r.sign_in => {
            if !own_path(&device) || !own_path(&token) {
                return Err("It names a sign-in outside its own address.".into());
            }
            Some(Grant { device, token })
        }
        _ => None,
    };
    let name = Some(clean(&r.name, 60)).filter(|n| !n.is_empty()).unwrap_or_else(|| id.to_owned());
    let up = match wire::service(&r.state, &r.title, &r.detail) {
        // A connection wakes a sleeping service, a datagram does not: then Kild says so.
        Up::Yes if udp && r.state == "asleep" && !r.title.is_empty() => Up::No(wire::down(Service::Asleep, &r.title, &r.detail)),
        up => up,
    };
    Ok(Info { name, port: r.port, udp, sign_in: r.sign_in, grant, up })
}

/// A path that stays on its origin and in its request line.
pub(crate) fn own_path(p: &str) -> bool {
    p.starts_with('/') && !p.starts_with("//") && p.len() <= 1024 && p.bytes().all(|b| b.is_ascii_graphic() && !b"\"'<>\\^`{|}#".contains(&b))
}

fn encode(s: &str) -> String {
    s.bytes().map(|b| if b.is_ascii_alphanumeric() || b"-._~".contains(&b) { char::from(b).to_string() } else { format!("%{b:02X}") }).collect()
}

// ---- TCP and proxies ----

enum Dial {
    Dns(io::Error),
    Timeout,
    Io(io::Error),
}

/// Connects to the first of a name's addresses that answers.
async fn dial(host: &str, port: u16, limit: Duration) -> Result<TcpStream, Dial> {
    let race = async {
        let addrs: Vec<SocketAddr> = tokio::net::lookup_host((host, port)).await.map_err(Dial::Dns)?.take(8).collect();
        let mut tries = tokio::task::JoinSet::new();
        for (i, a) in (0u32..).zip(addrs) {
            tries.spawn(async move {
                tokio::time::sleep(STAGGER * i).await;
                TcpStream::connect(a).await
            });
        }
        let mut last = Dial::Dns(io::Error::other("it has no addresses"));
        while let Some(r) = tries.join_next().await {
            match r {
                Ok(Ok(s)) => {
                    let _ = s.set_nodelay(true);
                    return Ok(s);
                }
                Ok(Err(e)) => last = Dial::Io(e),
                Err(_) => {}
            }
        }
        Err(last)
    };
    timeout(limit, race).await.unwrap_or(Err(Dial::Timeout))
}

fn proxy_unreachable(p: &Proxy, e: Dial, limit: Duration) -> Fault {
    let why = match e {
        Dial::Dns(e) => format!("Its name did not resolve: {e}."),
        Dial::Timeout => format!("It did not answer within {} seconds.", limit.as_secs()),
        Dial::Io(e) => format!("The system says: {e}."),
    };
    Fault::new(
        format!("Can't reach the proxy {}:{}", p.host, p.port),
        why,
        "It comes from HTTPS_PROXY or this machine's proxy setting. Correct it there, or name the address's host in NO_PROXY to go around it.",
    )
    .kind(Kind::Retry)
}

/// Asks a proxy for a tunnel (RFC 9110 §9.3.6).
async fn through(s: &mut TcpStream, p: &Proxy, a: &Address) -> Result<(), Fault> {
    let host = if a.host.contains(':') { format!("[{}]", a.host) } else { a.host.clone() };
    let to = format!("{host}:{}", a.port);
    let mut req = format!("CONNECT {to} HTTP/1.1\r\nHost: {to}\r\nUser-Agent: kild-tcp/{}\r\n", version());
    if let Some(auth) = &p.auth {
        req += &format!("Proxy-Authorization: {}\r\n", auth.expose());
    }
    req += "\r\n";
    let name = format!("{}:{}", p.host, p.port);
    let head = async {
        s.write_all(req.as_bytes()).await?;
        read_head(s).await
    };
    let (head, rest) = head.await.map_err(|e| {
        Fault::new(
            format!("The proxy {name} hung up"),
            format!("It gave no answer to CONNECT {to}: {e}."),
            "Check that it is an HTTP proxy (not SOCKS) and that its port is right.",
        )
        .kind(Kind::Retry)
    })?;
    match head.status {
        200..=299 if rest.is_empty() => Ok(()),
        407 => {
            let ways: Vec<&str> =
                head.headers.iter().filter(|(n, _)| n.eq_ignore_ascii_case("proxy-authenticate")).filter_map(|(_, v)| v.split_whitespace().next()).collect();
            let basic = ways.is_empty() || ways.iter().any(|w| w.eq_ignore_ascii_case("basic"));
            Err(if !basic {
                Fault::new(
                    format!("The proxy {name} wants a sign-in kild-tcp can't do"),
                    format!("It takes only {}.", clean(&ways.join(", "), 80)),
                    "Run a helper that signs in for you (px or cntlm) and point HTTPS_PROXY at it, e.g. HTTPS_PROXY=http://127.0.0.1:3128.",
                )
            } else if p.auth.is_some() {
                Fault::new(
                    format!("The proxy {name} refused the sign-in"),
                    "The user or the password is wrong.",
                    "Correct them in HTTPS_PROXY=http://user:password@proxy:port. Write special characters as %XX (@ is %40).",
                )
            } else {
                Fault::new(format!("The proxy {name} wants a sign-in"), "It answered 407 without one.", format!("Set HTTPS_PROXY=http://user:password@{name}"))
            })
        }
        s @ 500..=599 => Err(Fault::new(
            format!("The proxy {name} could not reach {to}"),
            format!("It answered {s}."),
            "Check the address for typos and that its server runs.",
        )
        .kind(Kind::Retry)),
        s => Err(Fault::new(
            format!("The proxy {name} does not allow {to}"),
            format!("It answered {s} to CONNECT. Many proxies only allow port 443."),
            "Ask whoever runs the proxy to allow this host, or name it in NO_PROXY if it can be reached directly.",
        )),
    }
}

// ---- TLS ----

fn tls(ca: Option<&Path>) -> Result<TlsConnector, Fault> {
    static NATIVE: OnceLock<Vec<CertificateDer<'static>>> = OnceLock::new();
    let mut roots = RootCertStore::empty();
    roots.add_parsable_certificates(NATIVE.get_or_init(|| rustls_native_certs::load_native_certs().certs).iter().cloned());
    if let Some(file) = ca {
        let bad = |why: String| {
            Fault::new(
                format!("The certificate file {} can't be used", file.display()),
                why,
                "Pass a PEM file: text that starts with -----BEGIN CERTIFICATE-----.",
            )
        };
        let certs: Vec<_> = CertificateDer::pem_file_iter(file).and_then(Iterator::collect).map_err(|e| bad(format!("{e}.")))?;
        if certs.is_empty() || roots.add_parsable_certificates(certs).0 == 0 {
            return Err(bad("There is no certificate in it.".into()));
        }
    }
    if roots.is_empty() {
        return Err(Fault::new(
            "This machine has no certificate authorities",
            "Without them nobody can tell whether an https address is genuine.",
            "Install them (Debian, Ubuntu, Alpine: the package ca-certificates), or pass one: --ca <file>",
        ));
    }
    // shortcut: ring has no post-quantum key exchange (hence the deprecation); aws-lc-rs has, once every
    // release target has the C toolchain (and Windows the NASM) it builds with.
    #[expect(deprecated)]
    let crypto = rustls::crypto::ring::default_provider();
    let mut config = ClientConfig::builder_with_provider(Arc::new(crypto))
        .with_safe_default_protocol_versions()
        .map_err(|e| Fault::new("TLS could not start", format!("{e}."), "Report this as a bug in kild-tcp."))?
        .with_root_certificates(roots)
        .with_no_client_auth();
    config.alpn_protocols = vec![b"http/1.1".to_vec()];
    Ok(TlsConnector::from(Arc::new(config)))
}

// ---- HTTP/1.1 ----

fn bad(why: &str) -> io::Error {
    io::Error::new(io::ErrorKind::InvalidData, why)
}

/// Reads more into buf; the end of the stream is an error. TLS peers that
/// close without saying so count as an end.
async fn more(s: &mut (impl AsyncRead + Unpin), buf: &mut Vec<u8>) -> io::Result<()> {
    if s.read_buf(buf).await? == 0 { Err(io::Error::new(io::ErrorKind::UnexpectedEof, "it was closed in the middle of the answer")) } else { Ok(()) }
}

/// Reads a response's head, past interim ones; what came after it is kept.
async fn read_head(s: &mut (impl AsyncRead + Unpin)) -> io::Result<(Head, Vec<u8>)> {
    let mut buf = Vec::with_capacity(4096);
    loop {
        let mut raw = [httparse::EMPTY_HEADER; 100];
        let mut r = httparse::Response::new(&mut raw);
        let done = match r.parse(&buf).map_err(|e| bad(&format!("the answer is not HTTP ({e})")))? {
            httparse::Status::Complete(n) if n <= MAX_HEAD => {
                let headers = r.headers.iter().map(|h| (h.name.to_owned(), String::from_utf8_lossy(h.value).trim().to_owned())).collect();
                Some((n, Head { status: r.code.unwrap_or_default(), headers }))
            }
            httparse::Status::Partial if buf.len() <= MAX_HEAD => None,
            _ => return Err(bad("the answer's headers are too long")),
        };
        match done {
            Some((n, head)) => {
                buf.drain(..n);
                if !(100..200).contains(&head.status) || head.status == 101 {
                    return Ok((head, buf));
                }
            }
            None => more(s, &mut buf).await?,
        }
    }
}

async fn read_body(s: &mut (impl AsyncRead + Unpin), head: &Head, mut buf: Vec<u8>) -> io::Result<Vec<u8>> {
    let long = || bad("the answer is too long");
    if head.status == 204 || head.status == 304 {
        return Ok(Vec::new());
    }
    if head.get("transfer-encoding").is_some_and(|t| t.to_ascii_lowercase().ends_with("chunked")) {
        let (mut out, mut taken) = (Vec::new(), 0);
        loop {
            match httparse::parse_chunk_size(&buf).map_err(|_| bad("a chunk of the answer is broken"))? {
                httparse::Status::Complete((_, 0)) => return Ok(out), // trailers are not read: the connection closes
                httparse::Status::Complete((n, size)) => {
                    let size = usize::try_from(size).ok().filter(|z| *z <= MAX_BODY - out.len()).ok_or_else(long)?;
                    while buf.len() < n + size + 2 {
                        more(s, &mut buf).await?;
                    }
                    out.extend_from_slice(&buf[n..n + size]);
                    buf.drain(..n + size + 2);
                }
                httparse::Status::Partial => more(s, &mut buf).await?,
            }
            taken += 1; // one-byte chunks with long extensions
            if buf.len() > 2 * MAX_BODY || taken > 2 * MAX_BODY {
                return Err(long());
            }
        }
    }
    if let Some(n) = head.get("content-length") {
        let n = n.parse::<usize>().map_err(|_| bad("the answer's length is not a number"))?;
        if n > MAX_BODY {
            return Err(long());
        }
        while buf.len() < n {
            more(s, &mut buf).await?;
        }
        buf.truncate(n);
        return Ok(buf);
    }
    loop {
        match more(s, &mut buf).await {
            Err(e) if e.kind() == io::ErrorKind::UnexpectedEof => return Ok(buf),
            r => r?,
        }
        if buf.len() > MAX_BODY {
            return Err(long());
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    async fn read(raw: &[u8]) -> io::Result<(u16, Vec<u8>)> {
        let mut s = raw;
        let (head, rest) = read_head(&mut s).await?;
        Ok((head.status, read_body(&mut s, &head, rest).await?))
    }

    #[tokio::test]
    async fn answers() {
        for (raw, status, body) in [
            ("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nhi and more", 200, "hi"),
            ("HTTP/1.1 103 Early Hints\r\nLink: x\r\n\r\nHTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n2;x=y\r\nhi\r\n1\r\n!\r\n0\r\n\r\n", 200, "hi!"),
            ("HTTP/1.0 502 Bad\r\n\r\n<html>", 502, "<html>"),
            ("HTTP/1.1 204 No Content\r\nContent-Length: 5\r\n\r\n", 204, ""),
        ] {
            assert_eq!(read(raw.as_bytes()).await.unwrap(), (status, body.into()), "{raw}");
        }
    }

    #[tokio::test]
    async fn hostile_answers() {
        let long = format!("HTTP/1.1 200 OK\r\nX: {}\r\n\r\n", "a".repeat(MAX_HEAD + 9000));
        let endless = format!("HTTP/1.1 200 OK\r\n\r\n{}", "a".repeat(MAX_BODY + 9000));
        for raw in [
            "SSH-2.0-OpenSSH_9.9\r\n",
            "HTTP/1.1 200 OK\r\nContent-Length: 99999999999\r\n\r\n",
            "HTTP/1.1 200 OK\r\nContent-Length: -1\r\n\r\n",
            "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\nffffffffffffffff\r\n",
            "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\nzz\r\n",
            long.as_str(),
            endless.as_str(),
        ] {
            assert_eq!(read(raw.as_bytes()).await.unwrap_err().kind(), io::ErrorKind::InvalidData, "{:.60}", raw);
        }
        for raw in ["", "HTTP/1.1 200", "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nhi"] {
            assert_eq!(read(raw.as_bytes()).await.unwrap_err().kind(), io::ErrorKind::UnexpectedEof, "{raw}");
        }
    }

    #[test]
    fn info_documents() {
        let ok = br#"{"protocol":"kild-tcp.v1","id":"x","name":"post\u001b[31mgres","port":5432,"signIn":true,"device":"/tcp/x/.kild/access/tcp/device","token":"/t"}"#;
        let i = read_info(ok, "x").unwrap();
        assert_eq!((i.name.as_str(), i.port, i.grant.unwrap().token.as_str()), ("post[31mgres", 5432, "/t"));
        for bad in [
            "<html>",
            "{}",
            r#"{"protocol":"kild-tcp.v2","port":1}"#,
            r#"{"protocol":"kild-tcp.v1","port":0}"#,
            r#"{"protocol":"kild-tcp.v1","port":70000}"#,
            r#"{"protocol":"kild-tcp.v1","port":1,"signIn":true,"device":"https://evil.example.com/","token":"/t"}"#,
            r#"{"protocol":"kild-tcp.v1","port":1,"signIn":true,"device":"//evil.example.com/","token":"/t"}"#,
            r#"{"protocol":"kild-tcp.v1","port":1,"signIn":true,"device":"/d HTTP/1.1\r\nX: y","token":"/t"}"#,
        ] {
            assert!(read_info(bad.as_bytes(), "x").is_err(), "{bad}");
        }
    }

    #[test]
    fn forms() {
        assert_eq!(encode("Ana's PC & co~é"), "Ana%27s%20PC%20%26%20co~%C3%A9");
    }
}
