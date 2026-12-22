//! A function for WASI 0.3 (native async): it streams its answer from a task
//! that outlives the handler.

use alloc::vec::Vec;
use wasip3::http::types::{ErrorCode, Fields, Request, Response};
use wasip3::{wit_bindgen, wit_future, wit_stream};

struct Function;
wasip3::http::service::export!(Function);

impl wasip3::exports::http::handler::Guest for Function {
    async fn handle(req: Request) -> Result<Response, ErrorCode> {
        let path = req.get_path_with_query().unwrap_or_default();
        print([b"wasi 0.3: ", path.as_bytes(), b"\n"].concat()).await;
        let (mut body, rx) = wit_stream::new();
        let (done, trailers) = wit_future::new(|| Ok(None));
        let (res, _) = Response::new(Fields::new(), Some(rx), trailers);
        drop(done);
        wit_bindgen::spawn_local(async move {
            for part in ["hello ", "from ", "wasi 0.3"] {
                body.write_all(part.as_bytes().to_vec()).await;
                wasip3::clocks::monotonic_clock::wait_for(150_000_000).await;
                if path == "/panic" {
                    panic!();
                }
            }
        });
        Ok(res)
    }
}

async fn print(line: Vec<u8>) {
    let (mut tx, rx) = wit_stream::new();
    let written = wasip3::cli::stdout::write_via_stream(rx);
    tx.write_all(line).await;
    drop(tx);
    let _ = written.await;
}
