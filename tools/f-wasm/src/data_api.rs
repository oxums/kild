//! The way to Kild's data API: where it listens on this server, and each
//! function's token for it. Both are in this process's memory and nowhere else.
//!
//! The runner hands a function its token and never adds it to a request: whoever
//! talks a function into fetching an address must not get its rights along with
//! the answer (why AWS made IMDSv2). spin.rs sends it for the guest, in requests
//! that it writes itself and that go nowhere else. The runner does add which function asks, with a key
//! that nobody else has, so that a token is of no use in another function.

use crate::config::{Access, Token};
use crate::egress::{Place, Refusal, place};
use http::{HeaderValue, Uri};
use std::collections::HashMap;
use std::net::SocketAddr;
use std::sync::{Arc, RwLock};

/// The name every function has for it. No name server is ever asked for it.
const HOST: &str = "kild.internal";
pub const URL: &str = "http://kild.internal";
/// What of the function's `origin` is the data API. The rest of Kild's API is
/// at the same address and stays refused.
const PATH: &str = "/v1/data/";

#[derive(Default)]
pub struct DataApi(RwLock<State>);

#[derive(Default)]
struct State {
    /// It serves the data API and nothing else, to who sends the key.
    door: Option<(SocketAddr, HeaderValue)>,
    functions: HashMap<String, Arc<Access>>,
}

impl DataApi {
    /// Replaces what the functions it names have; the others keep theirs.
    pub fn set(&self, address: SocketAddr, key: Token, functions: HashMap<String, Access>) -> Result<(), String> {
        // Requests to it pass no rule, so it is never another machine.
        if !address.ip().is_loopback() {
            return Err("only a loopback address may be the data API's".into());
        }
        let mut key = HeaderValue::from_str(&key.0).map_err(|_| "the data API's key is no header value".to_string())?;
        key.set_sensitive(true);
        let mut state = self.0.write().unwrap();
        state.door = Some((address, key));
        for (id, access) in functions {
            if access.token.0.is_empty() {
                state.functions.remove(&id);
            } else {
                state.functions.insert(id, Arc::new(access));
            }
        }
        Ok(())
    }

    pub fn remove(&self, id: &str) {
        self.0.write().unwrap().functions.remove(id);
    }

    /// What function `id` has now.
    pub fn of(&self, id: &str) -> Option<Arc<Access>> {
        self.0.read().unwrap().functions.get(id).cloned()
    }

    /// Where a request of function `id` goes when it is one for the data API,
    /// and the key to send along; None: it is not, and the egress rules decide.
    pub fn route(&self, id: &str, to: &Place, path: &str) -> Result<Option<(SocketAddr, HeaderValue)>, Refusal> {
        let state = self.0.read().unwrap();
        let ours = to.1 == HOST;
        match state.door.as_ref().zip(state.functions.get(id)) {
            Some((door, access)) if ours || path.starts_with(PATH) && at(&access.origin).as_ref() == Some(to) => {
                Ok(Some(door.clone()))
            }
            None if ours => Err(Refusal::Name(
                "it is Kild's data API, and this function's runner has no token for it (a preview of a pull request from a fork never gets one). Deploy the function again; if that does not help, look at its runner in Settings → Components".into(),
            )),
            _ => Ok(None),
        }
    }
}

/// The Go component checked it: what is no address here is nobody's.
fn at(origin: &str) -> Option<Place> {
    place(&origin.parse::<Uri>().ok()?)
}
