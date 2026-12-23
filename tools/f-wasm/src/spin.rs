//! Spin's own interfaces, as far as Kild has something behind them, so that an
//! imported Spin app runs without a change (docs/10, "Importing Spin apps"):
//! its variables, its key-value stores and Postgres. Nothing here has a way of
//! its own to anything: stores and databases are Kild's data API with the
//! function's own token, so a function reaches what it is connected to.
//!
//! What a name in the app stands for is in the function's variables, which the
//! importer writes (core/imports/spin): SPIN_VARIABLE_<NAME> is a variable's
//! value, SPIN_KV_<LABEL> the address of the store with that label.

use crate::data_api;
use crate::egress::Outbound;
use crate::engine::Host;
use base64::Engine as _;
use base64::engine::general_purpose::STANDARD;
use http::{Method, StatusCode};
use serde::Deserialize;
use serde_json::value::RawValue;
use serde_json::{Value, json};
use wasmtime::component::{HasSelf, Linker, Resource};

mod wit {
    wasmtime::component::bindgen!({
        path: "wit/spin",
        world: "kild",
        imports: { default: async | trappable },
        with: {
            "fermyon:spin/key-value.store": super::Store,
            "fermyon:spin/postgres.connection": super::Connection,
        },
    });
}
use wit::fermyon::spin::rdbms_types::{self, Column, DbDataType, DbValue, ParameterValue, RowSet};
use wit::fermyon::spin::{key_value, postgres, variables};
use wit::wasi::config::store as config;

/// A key-value store: its path in the data API.
pub struct Store(String);

/// A database: its path in the data API. Every statement is a request of its own.
pub struct Connection(String);

pub fn add_to_linker(linker: &mut Linker<Host>) -> wasmtime::Result<()> {
    variables::add_to_linker::<_, HasSelf<_>>(linker, |h| h)?;
    key_value::add_to_linker::<_, HasSelf<_>>(linker, |h| h)?;
    rdbms_types::add_to_linker::<_, HasSelf<_>>(linker, |h| h)?;
    postgres::add_to_linker::<_, HasSelf<_>>(linker, |h| h)?;
    config::add_to_linker::<_, HasSelf<_>>(linker, |h| h)
}

const VARIABLE: &str = "SPIN_VARIABLE_";
const STORE: &str = "SPIN_KV_";

/// What an app's name is called in the function's variables.
fn upper(prefix: &str, name: &str) -> String {
    format!("{prefix}{}", name.to_ascii_uppercase().replace('-', "_"))
}

impl Host {
    fn var(&self, name: &str) -> Option<String> {
        self.of.env.iter().find(|(k, _)| k == name).map(|(_, v)| v.clone())
    }

    /// Asks the data API. The answer waits in the runner's memory, outside the
    /// guest's, so it may have no more than the guest's own limit, and counts
    /// for the project like the guest's memory: three times, for the copies
    /// that reading and decoding it make. What `held.now` has already stays.
    async fn ask(&mut self, method: Method, path: &str, body: Option<Value>) -> Result<Vec<u8>, Problem> {
        let out: Outbound = self.out.clone();
        let body = body.map(|b| b.to_string().into_bytes());
        let Host { of, held, limits, table, .. } = self;
        let before = held.now;
        let hold = |bytes: usize| {
            held.now = before + 3 * bytes as u64;
            limits.hold(held.count(table)).map_err(|_| out.stats.refused.lock().unwrap().take().unwrap_or_default())
        };
        let (status, body) = out.data(method, path, body, of.memory as usize, hold).await.map_err(Problem::away)?;
        if status.is_success() {
            return Ok(body);
        }
        let said: Said = serde_json::from_slice(&body).unwrap_or_default();
        let text = [said.title, said.detail].into_iter().filter(|s| !s.is_empty()).collect::<Vec<_>>().join(": ");
        Err(Problem {
            status,
            code: said.code,
            text: if text.is_empty() { format!("Kild's data API answered {status}") } else { text },
        })
    }
}

/// Why the data API did not do it.
struct Problem {
    status: StatusCode,
    code: String,
    text: String,
}

/// A problem document (RFC 9457): its code, and the parts for people.
#[derive(Default, Deserialize)]
#[serde(default)]
struct Said {
    code: String,
    title: String,
    detail: String,
}

impl Problem {
    fn away(text: String) -> Problem {
        Problem { status: StatusCode::SERVICE_UNAVAILABLE, code: String::new(), text }
    }
}

// ---- variables ----

impl variables::Host for Host {
    async fn get(&mut self, name: String) -> wasmtime::Result<Result<String, variables::Error>> {
        if name.is_empty() || !name.bytes().all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'_') {
            return Ok(Err(variables::Error::InvalidName(format!(
                "{name:?}: a variable's name has lowercase letters, digits and _"
            ))));
        }
        let key = upper(VARIABLE, &name);
        Ok(self.var(&key).ok_or_else(|| {
            variables::Error::Undefined(format!(
                "{name}: the function has no variable {key}. Add it on its Variables tab"
            ))
        }))
    }
}

/// The version of wasi:config that Spin has, which answers with the same variables.
impl config::Host for Host {
    async fn get(&mut self, key: String) -> wasmtime::Result<Result<Option<String>, config::Error>> {
        Ok(Ok(self.var(&upper(VARIABLE, &key))))
    }

    async fn get_all(&mut self) -> wasmtime::Result<Result<Vec<(String, String)>, config::Error>> {
        let ours =
            self.of.env.iter().filter_map(|(k, v)| Some((k.strip_prefix(VARIABLE)?.to_ascii_lowercase(), v.clone())));
        Ok(Ok(ours.collect()))
    }
}

// ---- key-value ----

impl key_value::Host for Host {}

#[derive(Deserialize)]
struct Found<'a> {
    #[serde(borrow)]
    entries: Vec<Entry<'a>>,
}

#[derive(Deserialize)]
struct Entry<'a> {
    #[serde(default)]
    found: bool,
    data: Option<String>,
    text: Option<String>,
    #[serde(borrow)]
    value: Option<&'a RawValue>,
}

#[derive(Deserialize)]
struct Page {
    keys: Vec<Key>,
    #[serde(default)]
    cursor: String,
}

#[derive(Deserialize)]
struct Key {
    key: String,
}

impl Host {
    fn store(&self, store: &Resource<Store>) -> wasmtime::Result<String> {
        Ok(self.table.get(store)?.0.clone())
    }

    // In the body, not in the path: a key may be "a/../b".
    async fn read(
        &mut self,
        store: &Resource<Store>,
        key: String,
    ) -> wasmtime::Result<Result<Option<Vec<u8>>, key_value::Error>> {
        let path = self.store(store)?;
        let answer = match self.ask(Method::POST, &format!("{path}/bulk/get"), Some(json!({"keys": [key]}))).await {
            Ok(answer) => answer,
            Err(e) => return Ok(Err(kv(e))),
        };
        Ok(value(&answer).map_err(key_value::Error::Other))
    }

    async fn write(&mut self, store: &Resource<Store>, op: Value) -> wasmtime::Result<Result<(), key_value::Error>> {
        let path = self.store(store)?;
        let done = self.ask(Method::POST, &format!("{path}/bulk"), Some(json!({"ops": [op]}))).await;
        Ok(match done {
            Err(e) if e.status != StatusCode::NOT_FOUND || op["op"] == "put" => Err(kv(e)),
            _ => Ok(()), // deleting what is not there is no error
        })
    }
}

fn kv(e: Problem) -> key_value::Error {
    match e.status {
        StatusCode::UNAUTHORIZED | StatusCode::FORBIDDEN => key_value::Error::AccessDenied,
        _ => key_value::Error::Other(e.text),
    }
}

/// The value in an answer to a read of one key.
fn value(answer: &[u8]) -> Result<Option<Vec<u8>>, String> {
    let odd = |e: String| format!("Kild's data API gave an answer this runner does not understand: {e}");
    let found: Found = serde_json::from_slice(answer).map_err(|e| odd(e.to_string()))?;
    let Some(entry) = found.entries.into_iter().next().filter(|e| e.found) else { return Ok(None) };
    if let Some(data) = entry.data {
        return STANDARD.decode(data).map(Some).map_err(|e| odd(e.to_string()));
    }
    // What others wrote as text or JSON.
    Ok(Some(entry.text.map_or_else(|| entry.value.map_or("", RawValue::get).as_bytes().to_vec(), String::into_bytes)))
}

impl key_value::HostStore for Host {
    async fn open(&mut self, label: String) -> wasmtime::Result<Result<Resource<Store>, key_value::Error>> {
        let key = upper(STORE, &label);
        let Some(path) = self.var(&key).and_then(|url| data_path(&url, "/v1/data/kv/")) else {
            let label = crate::cut(&label, 100);
            self.out.log.line("warn", format!("The function opened Spin's key-value store {label:?}, and its variable {key} is not the address of one: add a key-value store on the canvas and set {key} to ${{{{ <its name>.KV_URL }}}}."));
            return Ok(Err(key_value::Error::NoSuchStore));
        };
        Ok(self.table.push(Store(path)).map_err(|_| key_value::Error::StoreTableFull))
    }

    async fn get(
        &mut self,
        store: Resource<Store>,
        key: String,
    ) -> wasmtime::Result<Result<Option<Vec<u8>>, key_value::Error>> {
        self.read(&store, key).await
    }

    async fn set(
        &mut self,
        store: Resource<Store>,
        key: String,
        value: Vec<u8>,
    ) -> wasmtime::Result<Result<(), key_value::Error>> {
        self.write(&store, json!({"op": "put", "key": key, "data": STANDARD.encode(value)})).await
    }

    async fn delete(&mut self, store: Resource<Store>, key: String) -> wasmtime::Result<Result<(), key_value::Error>> {
        self.write(&store, json!({"op": "delete", "key": key})).await
    }

    async fn exists(
        &mut self,
        store: Resource<Store>,
        key: String,
    ) -> wasmtime::Result<Result<bool, key_value::Error>> {
        Ok(self.read(&store, key).await?.map(|v| v.is_some()))
    }

    async fn get_keys(&mut self, store: Resource<Store>) -> wasmtime::Result<Result<Vec<String>, key_value::Error>> {
        let path = self.store(&store)?;
        let (mut keys, mut size, mut cursor) = (Vec::new(), 0, String::new());
        loop {
            let query = if cursor.is_empty() { String::new() } else { format!("?cursor={}", escaped(&cursor)) };
            let answer = match self.ask(Method::GET, &format!("{path}/keys{query}"), None).await {
                Ok(answer) => answer,
                Err(e) => return Ok(Err(kv(e))),
            };
            let page: Page = match serde_json::from_slice(&answer) {
                Ok(page) => page,
                Err(e) => return Ok(Err(key_value::Error::Other(format!("reading the list of keys: {e}")))),
            };
            size += page.keys.iter().map(|k| k.key.len() + size_of::<String>()).sum::<usize>();
            if size as u64 > self.of.memory {
                return Ok(Err(key_value::Error::Other(
                    "the store has more keys than fit into the function's memory: read the keys it needs, or raise limits.memoryMb".into(),
                )));
            }
            keys.extend(page.keys.into_iter().map(|k| k.key));
            self.held.now = size as u64;
            if page.cursor.is_empty() || page.cursor == cursor {
                return Ok(Ok(keys));
            }
            cursor = page.cursor;
        }
    }

    async fn drop(&mut self, store: Resource<Store>) -> wasmtime::Result<()> {
        self.table.delete(store)?;
        Ok(())
    }
}

/// The path of a resource in the data API, out of the address its variable has.
/// The token goes along with every request, so nothing but the path is taken:
/// where it leads is not the variable's to say.
fn data_path(url: &str, under: &str) -> Option<String> {
    let path = url.parse::<http::Uri>().ok()?.path().trim_end_matches('/').to_string();
    let id = path.strip_prefix(under)?;
    plain(id).then_some(path)
}

/// A resource's id or name that needs no escaping in a path.
fn plain(id: &str) -> bool {
    !id.is_empty() && id.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'_' || b == b'-')
}

fn escaped(text: &str) -> String {
    text.bytes()
        .map(|b| if b.is_ascii_alphanumeric() { (b as char).to_string() } else { format!("%{b:02X}") })
        .collect()
}

// ---- Postgres ----

impl rdbms_types::Host for Host {}
impl postgres::Host for Host {}

#[derive(Deserialize)]
struct Answer<'a> {
    columns: Vec<Named>,
    #[serde(borrow)]
    rows: Vec<Vec<&'a RawValue>>,
    #[serde(rename = "rowCount")]
    count: u64,
}

#[derive(Deserialize)]
struct Named {
    name: String,
    #[serde(rename = "type")]
    kind: String,
}

impl Host {
    async fn statement(
        &mut self,
        on: &Resource<Connection>,
        query: String,
        params: Vec<ParameterValue>,
    ) -> wasmtime::Result<Result<Vec<u8>, rdbms_types::Error>> {
        let path = self.table.get(on)?.0.clone();
        let params: Vec<Value> = params.into_iter().map(parameter).collect();
        let answer = self.ask(Method::POST, &path, Some(json!({"query": query, "params": params}))).await;
        Ok(answer.map_err(|e| match e.status {
            StatusCode::BAD_REQUEST
            | StatusCode::CONFLICT
            | StatusCode::PAYLOAD_TOO_LARGE
            | StatusCode::UNPROCESSABLE_ENTITY
            | StatusCode::GATEWAY_TIMEOUT => rdbms_types::Error::QueryFailed(e.text),
            // The other refusals are about the database: SQL is off, no line to it.
            StatusCode::FORBIDDEN if ["sql_not_allowed", "sql_permission"].contains(&e.code.as_str()) => {
                rdbms_types::Error::QueryFailed(e.text)
            }
            _ => rdbms_types::Error::ConnectionFailed(e.text),
        }))
    }
}

impl postgres::HostConnection for Host {
    /// The address is the one Kild gives a database (DATABASE_URL), whose host
    /// begins with the database's name. The data API runs the statements, as
    /// the function's own role: user and password in the address do nothing.
    async fn open(&mut self, address: String) -> wasmtime::Result<Result<Resource<Connection>, rdbms_types::Error>> {
        let failed = |why: &str| Ok(Err(rdbms_types::Error::ConnectionFailed(why.into())));
        let host = address
            .split_once("://")
            .filter(|(scheme, _)| ["postgres", "postgresql"].contains(scheme))
            .and_then(|(_, rest)| rest.split(['/', '?']).next())
            .map(|authority| authority.rsplit('@').next().unwrap_or_default());
        // Exactly <name>.internal: billing.staging.internal is not `billing` of this environment.
        let name = host.and_then(|h| h.split(':').next()).and_then(|h| h.strip_suffix(".internal")).unwrap_or_default();
        if name.contains('.') || !plain(name) {
            return failed(
                "a function on Kild reaches the Postgres databases of its own environment, by the address in their DATABASE_URL (postgresql://...@<name>.internal:5432/...). Another server's needs an HTTP API",
            );
        }
        match self.table.push(Connection(format!("/v1/data/sql/{name}"))) {
            Ok(c) => Ok(Ok(c)),
            Err(_) => failed("too many connections are open: close some"),
        }
    }

    async fn query(
        &mut self,
        on: Resource<Connection>,
        statement: String,
        params: Vec<ParameterValue>,
    ) -> wasmtime::Result<Result<RowSet, rdbms_types::Error>> {
        Ok(match self.statement(&on, statement, params).await? {
            Ok(answer) => rows(&answer).map_err(rdbms_types::Error::ValueConversionFailed),
            Err(e) => Err(e),
        })
    }

    async fn execute(
        &mut self,
        on: Resource<Connection>,
        statement: String,
        params: Vec<ParameterValue>,
    ) -> wasmtime::Result<Result<u64, rdbms_types::Error>> {
        Ok(self.statement(&on, statement, params).await?.and_then(|answer| {
            let answer: Answer = serde_json::from_slice(&answer)
                .map_err(|e| rdbms_types::Error::Other(format!("reading the database's answer: {e}")))?;
            Ok(answer.count)
        }))
    }

    async fn drop(&mut self, on: Resource<Connection>) -> wasmtime::Result<()> {
        self.table.delete(on)?;
        Ok(())
    }
}

/// A parameter as the data API takes it (core/dataapi/sql).
fn parameter(p: ParameterValue) -> Value {
    // JSON has no NaN and no infinity; Postgres reads them as text.
    let float = |f: f64| serde_json::Number::from_f64(f).map_or_else(|| json!(f.to_string()), Value::Number);
    match p {
        ParameterValue::Boolean(v) => json!(v),
        ParameterValue::Int8(v) => json!(v),
        ParameterValue::Int16(v) => json!(v),
        ParameterValue::Int32(v) => json!(v),
        ParameterValue::Int64(v) => json!(v),
        ParameterValue::Uint8(v) => json!(v),
        ParameterValue::Uint16(v) => json!(v),
        ParameterValue::Uint32(v) => json!(v),
        ParameterValue::Uint64(v) => json!(v),
        ParameterValue::Floating32(v) => float(v.into()),
        ParameterValue::Floating64(v) => float(v),
        ParameterValue::Str(v) => json!(v),
        ParameterValue::Binary(v) => json!({"base64": STANDARD.encode(v)}),
        ParameterValue::DbNull => Value::Null,
    }
}

fn rows(answer: &[u8]) -> Result<RowSet, String> {
    let answer: Answer = serde_json::from_slice(answer).map_err(|e| format!("reading the database's answer: {e}"))?;
    let kinds: Vec<DbDataType> = answer.columns.iter().map(|c| kind(&c.kind)).collect();
    let mut rows = Vec::with_capacity(answer.rows.len());
    for row in answer.rows {
        let cells = row.into_iter().zip(&answer.columns).zip(&kinds);
        rows.push(
            cells
                .map(|((v, column), kind)| {
                    cell(v.get(), *kind).ok_or_else(|| {
                        format!("column {} ({}) has a value this runner cannot read", column.name, column.kind)
                    })
                })
                .collect::<Result<Vec<_>, _>>()?,
        );
    }
    let columns =
        answer.columns.into_iter().zip(kinds).map(|(c, data_type)| Column { name: c.name, data_type }).collect();
    Ok(RowSet { columns, rows })
}

/// Spin 2's types; the others have text, as the database writes it.
fn kind(name: &str) -> DbDataType {
    match name {
        "bool" => DbDataType::Boolean,
        "int2" => DbDataType::Int16,
        "int4" => DbDataType::Int32,
        "int8" => DbDataType::Int64,
        "float4" => DbDataType::Floating32,
        "float8" => DbDataType::Floating64,
        "text" | "varchar" | "bpchar" | "name" => DbDataType::Str,
        "bytea" => DbDataType::Binary,
        _ => DbDataType::Other,
    }
}

fn cell(raw: &str, kind: DbDataType) -> Option<DbValue> {
    if raw == "null" {
        return Some(DbValue::DbNull);
    }
    // A number, or one in a string: what a JSON number would lose digits of.
    let text = || serde_json::from_str::<String>(raw).unwrap_or_else(|_| raw.to_string());
    Some(match kind {
        DbDataType::Boolean => DbValue::Boolean(raw.parse().ok()?),
        DbDataType::Int16 => DbValue::Int16(text().parse().ok()?),
        DbDataType::Int32 => DbValue::Int32(text().parse().ok()?),
        DbDataType::Int64 => DbValue::Int64(text().parse().ok()?),
        DbDataType::Floating32 => DbValue::Floating32(text().parse().ok()?),
        DbDataType::Floating64 => DbValue::Floating64(text().parse().ok()?),
        DbDataType::Binary => DbValue::Binary(STANDARD.decode(text()).ok()?),
        _ => DbValue::Str(text()),
    })
}

impl Outbound {
    /// A request of the runner's own to the data API, with the function's
    /// token. The host is fixed here, so the token goes there or nowhere.
    async fn data(
        &self,
        method: Method,
        path: &str,
        body: Option<Vec<u8>>,
        max: usize,
        hold: impl FnMut(usize) -> Result<(), String>,
    ) -> Result<(StatusCode, Vec<u8>), String> {
        let Some(access) = self.client.data_api.of(&self.log.function) else {
            return Err("the function has no token for Kild's data API (a preview of a pull request from a fork never gets one). Deploy it again; if that does not help, look at its runner in Settings → Components".into());
        };
        let req = http::Request::builder()
            .method(method)
            .uri(format!("{}{path}", data_api::URL))
            .header("authorization", format!("Bearer {}", access.token.0))
            .header("content-type", "application/json");
        self.whole(req, body.unwrap_or_default(), max, hold).await
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_store_is_a_path_in_the_data_api_and_nothing_else() {
        for (url, path) in [
            ("https://kild.example.com/v1/data/kv/res_1", Some("/v1/data/kv/res_1")),
            ("http://evil.example.com:80/v1/data/kv/res_1/", Some("/v1/data/kv/res_1")), // only the path counts
            ("https://kild.example.com/v1/data/kv/res_1/keys/x", None),
            ("https://kild.example.com/v1/data/kv/../sql/x", None),
            ("https://kild.example.com/v1/data/kv/", None),
            ("https://kild.example.com/v1/data/sql/x", None),
            ("redis://x", None),
            ("", None),
        ] {
            assert_eq!(data_path(url, "/v1/data/kv/").as_deref(), path, "{url}");
        }
    }

    #[test]
    fn values_come_back_as_they_were_written() {
        let read = |entry: &str| value(format!(r#"{{"entries":[{entry}]}}"#).as_bytes());
        assert_eq!(read(r#"{"key":"a","found":false}"#), Ok(None));
        assert_eq!(read(r#"{"key":"a","found":true,"data":"AAH/"}"#), Ok(Some(vec![0, 1, 255])));
        assert_eq!(read(r#"{"key":"a","found":true,"data":""}"#), Ok(Some(vec![])));
        assert_eq!(read(r#"{"key":"a","found":true,"text":"h\u00e9"}"#), Ok(Some("hé".into())));
        assert_eq!(read(r#"{"key":"a","found":true,"value":{"b":1.10}}"#), Ok(Some(br#"{"b":1.10}"#.to_vec())));
        assert!(read(r#"{"key":"a","found":true,"data":"?"}"#).is_err());
    }

    #[test]
    fn rows_keep_their_digits_and_types() {
        let answer = br#"{"columns":[{"name":"b","type":"bool"},{"name":"i","type":"int8"},{"name":"f","type":"float8"},
            {"name":"t","type":"text"},{"name":"d","type":"bytea"},{"name":"j","type":"jsonb"},{"name":"n","type":"numeric"},{"name":"x","type":"int4"}],
            "rows":[[true,"9223372036854775807","NaN","a\"b","AAE=",{"k":[1]},"1.10",null]],"rowCount":1,"command":"SELECT"}"#;
        let set = rows(answer).unwrap();
        let shown = format!("{:?}", set.rows[0]);
        assert_eq!(
            shown,
            r#"[DbValue::Boolean(true), DbValue::Int64(9223372036854775807), DbValue::Floating64(NaN), DbValue::Str("a\"b"), DbValue::Binary([0, 1]), DbValue::Str("{\"k\":[1]}"), DbValue::Str("1.10"), DbValue::DbNull]"#
        );
        assert!(
            rows(br#"{"columns":[{"name":"i","type":"int4"}],"rows":[["x"]],"rowCount":1}"#)
                .unwrap_err()
                .contains("column i (int4)")
        );
        assert_eq!(parameter(ParameterValue::Floating64(f64::INFINITY)), json!("inf"));
    }
}
