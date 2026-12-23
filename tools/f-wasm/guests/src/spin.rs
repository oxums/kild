//! A component as the Spin SDK builds them: it uses Spin's own interfaces for
//! variables, key-value stores and Postgres. Its path says what it does.

use crate::web::{answer, read};
use alloc::format;
use alloc::string::String;
use alloc::vec::Vec;
use fermyon::spin::key_value::Store;
use fermyon::spin::postgres::Connection;
use fermyon::spin::rdbms_types::ParameterValue;
use fermyon::spin::variables;
use wasip2::http::types::{IncomingRequest, ResponseOutparam};

wit_macros::generate!({ path: "../wit/spin", world: "kild", runtime_path: "wit_macros::rt", generate_all });

struct Function;
wasip2::http::proxy::export!(Function);

impl wasip2::exports::http::incoming_handler::Guest for Function {
    fn handle(req: IncomingRequest, out: ResponseOutparam) {
        let path = req.path_with_query().unwrap_or_default();
        let body = read(&req);
        let parts: Vec<&str> = path.trim_matches('/').split('/').collect();
        let (status, text) = match run(&parts, body) {
            Ok(text) => (200, text),
            Err(text) => (500, text),
        };
        answer(out, status, "text/plain", text.as_bytes());
    }
}

fn run(parts: &[&str], body: Vec<u8>) -> Result<String, String> {
    let text = String::from_utf8_lossy(&body).into_owned();
    let odd = |e| format!("{e:?}");
    match parts {
        ["variable", name] => variables::get(name).map_err(|e| format!("{e:?}")),
        ["config"] => wasi::config::store::get_all().map(|all| format!("{all:?}")).map_err(|e| format!("{e:?}")),
        // The steps of a Spin app that counts, with a key no path could hold.
        ["kv", label] => {
            let store = Store::open(label).map_err(odd)?;
            let key = "visits/../of all?";
            let before = store.get(key).map_err(odd)?;
            store.set(key, &body).map_err(odd)?;
            let after = store.get(key).map_err(odd)?;
            let keys = store.get_keys().map_err(odd)?;
            let there = store.exists(key).map_err(odd)?;
            store.delete(key).map_err(odd)?;
            store.delete(key).map_err(odd)?;
            let gone = !store.exists(key).map_err(odd)?;
            Ok(format!("{before:?} {after:?} {keys:?} {there} {gone}"))
        }
        // The address, or $ and the variable that has it, a line, the statement.
        ["sql", what] => {
            let (address, statement) = text.split_once('\n').unwrap_or((&text, ""));
            let address = match address.strip_prefix('$') {
                Some(name) => variables::get(name).map_err(|e| format!("{e:?}"))?,
                None => address.into(),
            };
            let db = Connection::open(&address).map_err(|e| format!("{e:?}"))?;
            let params = [
                ParameterValue::Int64(i64::MAX),
                ParameterValue::Str("it's".into()),
                ParameterValue::Binary(Vec::from([0, 255])),
                ParameterValue::DbNull,
            ];
            if *what == "execute" {
                return db.execute(statement, &[]).map(|n| format!("{n}")).map_err(|e| format!("{e:?}"));
            }
            let rows = db.query(statement, &params).map_err(|e| format!("{e:?}"))?;
            Ok(format!("{:?} {:?}", rows.columns, rows.rows))
        }
        _ => Err("no such path".into()),
    }
}
