//! What the runner's own memory holds for a guest. Headers, requests and pieces
//! of bodies live outside the guest's memory, so they are counted here, after
//! every call it makes to the host.

use crate::limits::Stats;
use http::HeaderMap;
use http_body::Body;
use std::any::Any;
use std::collections::HashMap;
use std::sync::Arc;
use std::sync::atomic::Ordering::Relaxed;
use wasmtime::component::ResourceTable;
use wasmtime_wasi_http::p2::bindings::http::types::{Method, Scheme};
use wasmtime_wasi_http::p2::body::{HostFutureTrailers, HostIncomingBody, HostOutgoingBody};
use wasmtime_wasi_http::p2::types::{
    HostFutureIncomingResponse, HostIncomingRequest, HostIncomingResponse, HostOutgoingRequest, HostOutgoingResponse,
    HostResponseOutparam,
};
use wasmtime_wasi_http::{FieldMap, p3};

/// The most one set of headers may take: one a guest writes, and one a server
/// answers with.
pub const FIELDS: usize = 64 << 10;
/// The most one write to a body may hold.
pub const BODY_CHUNK: usize = 64 << 10;
/// What may come of a request's body before the guest reads it.
pub const WINDOW: u32 = 128 << 10;
/// A body on its way: one write, and one more that waits to be sent.
const BODY: u64 = 2 * BODY_CHUNK as u64;
/// The same with trailers, when only the request or response still has it.
const LEFT: u64 = 256 << 10;
/// The trailers that came after a body: hyper takes up to 16 KiB in 100 lines.
const TRAILERS: u64 = 48 << 10;
/// Any handle, for its place in the table and what small things it has.
const HANDLE: u64 = 4 << 10;
/// A request on its way or being answered: its address and headers, a body
/// both ways, and what TLS and HTTP keep for the connection.
const REQUEST: u64 = 512 << 10;
/// One header, besides its text: its places in the map's two lists, which grow
/// by doubling.
const HEADER: u64 = 256;

/// What a set of headers takes when it is sent, which is not what it takes in
/// memory: there a name with many values is kept once, here it goes with each.
/// Go counts the 32 (RFC 9113, 6.5.2) and gives up on the whole connection when
/// an answer has too much.
pub fn sent(headers: &HeaderMap) -> usize {
    headers.iter().map(|(k, v)| k.as_str().len() + v.len() + 32).sum()
}

/// A request under way. It counts from when the guest makes it until its
/// connection is gone, wherever its handle is by then.
pub struct Open(Arc<Stats>);

impl Open {
    pub fn new(stats: Arc<Stats>) -> Open {
        stats.open.fetch_add(1, Relaxed);
        Open(stats)
    }
}

impl Drop for Open {
    fn drop(&mut self) {
        self.0.open.fetch_sub(1, Relaxed);
    }
}

pub struct Held {
    /// The headers the call came with, and what waits of its body.
    base: u64,
    /// What the host call that runs now has read for the guest (spin.rs). It is
    /// the guest's once the call is over, so call_hook sets it back.
    pub now: u64,
    stats: Arc<Stats>,
    /// The most each set of headers ever was, by its address: a list that was
    /// emptied keeps its room.
    maps: HashMap<usize, u64>,
}

impl Held {
    pub fn new<B: Body>(req: &http::Request<B>, stats: Arc<Stats>) -> Held {
        let headers = req.headers();
        let text: usize = headers.iter().map(|(k, v)| k.as_str().len() + v.len()).sum();
        let body = if req.body().is_end_stream() { 0 } else { WINDOW.into() };
        Held { base: text as u64 + headers.len() as u64 * HEADER + body, now: 0, stats, maps: HashMap::new() }
    }

    /// Something more that is kept for the whole call.
    pub fn add(&mut self, bytes: u64) {
        self.base += bytes;
    }

    /// The call is over: what was kept for it is gone.
    pub fn over(&mut self) {
        self.base = 0;
    }

    pub fn count(&mut self, table: &mut ResourceTable) -> u64 {
        let before = std::mem::take(&mut self.maps);
        let mut maps = |map: &FieldMap| {
            let map: &HeaderMap = map;
            let at = std::ptr::from_ref(map).addr();
            let size = size(map).max(before.get(&at).copied().unwrap_or(0));
            // Handles that share a set of headers hold it once.
            if self.maps.insert(at, size).is_none() { size } else { 0 }
        };
        let handles: u64 = table.iter_mut().map(|entry| HANDLE + of(entry, &mut maps)).sum();
        self.base + self.now + u64::from(self.stats.open.load(Relaxed)) * REQUEST + handles
    }
}

/// Whether the guest still has a part of a request or an answer. Its client
/// would wait for the rest until the instance goes, so such a one goes at once.
/// (A stream of a body keeps the body's handle alive, so it needs no check.)
pub fn unfinished(table: &mut ResourceTable) -> bool {
    table.iter_mut().any(|e| {
        e.is::<HostIncomingRequest>()
            || e.is::<HostResponseOutparam>()
            || e.is::<HostOutgoingResponse>()
            || e.is::<HostOutgoingBody>()
            || e.is::<HostIncomingBody>()
            || e.is::<HostOutgoingRequest>()
            || e.is::<HostFutureIncomingResponse>()
            || e.is::<HostIncomingResponse>()
            || e.is::<HostFutureTrailers>()
    })
}

fn of(entry: &dyn Any, maps: &mut impl FnMut(&FieldMap) -> u64) -> u64 {
    let len = |text: Option<&str>| text.map_or(0, |t| t.len() as u64);
    if let Some(map) = entry.downcast_ref::<FieldMap>() {
        maps(map)
    } else if entry.is::<HostOutgoingBody>() {
        BODY
    } else if entry.is::<HostIncomingBody>() || entry.is::<HostFutureTrailers>() {
        TRAILERS
    } else if let Some(r) = entry.downcast_ref::<HostIncomingResponse>() {
        maps(&r.headers)
    } else if let Some(r) = entry.downcast_ref::<HostOutgoingResponse>() {
        maps(&r.headers) + r.body.as_ref().map_or(0, |_| LEFT)
    } else if let Some(r) = entry.downcast_ref::<HostOutgoingRequest>() {
        let method = if let Method::Other(m) = &r.method { m.len() as u64 } else { 0 };
        let scheme = if let Some(Scheme::Other(s)) = &r.scheme { s.len() as u64 } else { 0 };
        let address = len(r.authority.as_deref()) + len(r.path_with_query.as_deref());
        maps(&r.headers) + method + scheme + address + r.body.as_ref().map_or(0, |_| LEFT)
    } else if let Some(r) = entry.downcast_ref::<p3::Request>() {
        let address =
            len(r.authority.as_ref().map(|a| a.as_str())) + len(r.path_with_query.as_ref().map(|p| p.as_str()));
        maps(&r.headers) + address + len(r.scheme.as_ref().map(|s| s.as_str())) + r.method.as_str().len() as u64
    } else if let Some(r) = entry.downcast_ref::<p3::Response>() {
        maps(&r.headers)
    } else {
        0
    }
}

/// Reads a small set of headers and takes a large one for full, so that a guest
/// cannot make this slow.
fn size(map: &HeaderMap) -> u64 {
    let text = if map.len() <= 64 { map.iter().map(|(k, v)| k.as_str().len() + v.len()).sum() } else { FIELDS };
    text as u64 + map.len() as u64 * HEADER
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::egress::Sent;
    use wasmtime_wasi_http::{Error, RequestOptions, WasiBody, WasiHttpHooks};

    struct Hooks;
    impl WasiHttpHooks for Hooks {
        fn send_request(
            &mut self,
            _: http::Request<WasiBody>,
            _: Option<RequestOptions>,
            _: Box<dyn Future<Output = Result<(), Error>> + Send>,
        ) -> Box<dyn Future<Output = Result<Sent, Error>> + Send> {
            unreachable!()
        }
    }

    #[test]
    fn what_a_handle_holds_is_what_it_costs() {
        let stats = Arc::new(Stats::default());
        let came = |body: &'static str| {
            http::Request::builder()
                .header("host", "example.com")
                .body(http_body_util::Full::<bytes::Bytes>::from(body))
                .unwrap()
        };
        let mut held = Held::new(&came("unread"), stats.clone());
        assert_eq!(held.count(&mut ResourceTable::new()), 15 + HEADER + u64::from(WINDOW));
        let mut held = Held::new(&came(""), stats.clone());
        let base = 15 + HEADER;
        let mut table = ResourceTable::new();
        assert_eq!(held.count(&mut table), base);

        let mut fields = FieldMap::new_mutable(FIELDS);
        fields.set(&mut Hooks, "x".into(), vec![vec![b'v'; 1000]]).unwrap();
        let one = table.push(fields.clone()).unwrap();
        let full = base + HANDLE + 1001 + HEADER;
        assert_eq!(held.count(&mut table), full);
        // A second handle to the same headers, until it writes to its own.
        let two = table.push(fields).unwrap();
        assert_eq!(held.count(&mut table), full + HANDLE);
        table.get_mut(&two).unwrap().set(&mut Hooks, "y".into(), vec![vec![]; 1000]).unwrap();
        let written = full + HANDLE + FIELDS as u64 + 1001 * HEADER;
        assert_eq!(held.count(&mut table), written);
        // Emptied, it keeps the room its lists took.
        table.get_mut(&two).unwrap().remove_all(&mut Hooks, "y".into()).unwrap();
        assert_eq!(held.count(&mut table), written);
        table.delete(two).unwrap();
        assert_eq!(held.count(&mut table), full);
        table.delete(one).unwrap();

        let open = Open::new(stats);
        assert_eq!(held.count(&mut table), base + REQUEST);
        drop(open);
        assert_eq!(held.count(&mut table), base);
    }
}
