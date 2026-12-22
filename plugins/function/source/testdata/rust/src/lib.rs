//! The fixture of testdata/README.md in Rust.
use std::{env, error::Error, time::Duration};

use bytes::Bytes;
use http::{Request, Response};
use http_body_util::{BodyExt, Channel, combinators::UnsyncBoxBody};
use serde::Deserialize;
use serde_json::{Value, json};
use tokio::time::sleep;

type BoxError = Box<dyn Error + Send + Sync>;
type Body = UnsyncBoxBody<Bytes, BoxError>;

fn text(body: impl Into<String>) -> Body {
    body.into().map_err(|never| match never {}).boxed_unsync()
}

/// "one", a pause, and "two" or an error.
fn stream(pause: Duration, end: Result<&'static str, &'static str>) -> Body {
    let (mut sender, body) = Channel::<Bytes, BoxError>::new(1);
    tokio::spawn(async move {
        let _ = sender.send_data("one\n".into()).await;
        sleep(pause).await;
        match end {
            Ok(last) => drop(sender.send_data(last.into()).await),
            Err(why) => sender.abort(why.into()),
        }
    });
    body.boxed_unsync()
}

pub async fn handle(req: Request<Bytes>) -> Result<Response<Body>, BoxError> {
    let path = req.uri().path();
    println!("called {path}");
    let plain = Response::builder().header("content-type", "text/plain");
    Ok(match path {
        "/headers" => plain
            .status(201)
            .header("x-one", "1")
            .header("set-cookie", "a=1")
            .header("set-cookie", "b=2")
            .body(text("made"))?,
        "/empty" => Response::builder().status(204).body(text(""))?,
        "/throw" => panic!("boom"),
        "/stream" => plain.body(stream(Duration::from_secs(1), Ok("two\n")))?,
        "/cut" => plain.body(stream(Duration::from_millis(100), Err("cut here")))?,
        "/early" => {
            let (sender, body) = Channel::<Bytes, BoxError>::new(1);
            sender.abort("too early".into());
            plain.body(body.boxed_unsync())?
        }
        "/slow" => {
            sleep(Duration::from_secs(1)).await;
            plain.body(text("done"))?
        }
        _ => {
            let echo = json!({
                "method": req.method().as_str(),
                "path": path,
                "query": req.uri().query().unwrap_or(""),
                "body": String::from_utf8_lossy(req.body()),
                "trigger": req.headers().get("x-kild-trigger").map(|v| v.to_str()).transpose()?,
                "token": env::var("KILD_TRIGGER_TOKEN").ok(),
                "greeting": env::var("GREETING").ok(),
            });
            Response::builder().header("content-type", "application/json").body(text(echo.to_string()))?
        }
    })
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Event {
    cron: String,
    scheduled_time: u64,
}

pub async fn scheduled(event: Event) -> Result<(), String> {
    println!("scheduled {} {}", event.cron, event.scheduled_time);
    if event.cron == "throw" { Err("boom".into()) } else { Ok(()) }
}

#[derive(Deserialize)]
pub struct Batch {
    queue: String,
    messages: Vec<Message>,
}

#[derive(Deserialize)]
pub struct Message {
    id: String,
    body: Value,
    attempts: u32,
}

pub async fn queue(batch: Batch) -> Result<Vec<String>, BoxError> {
    let mut retry = Vec::new();
    for message in batch.messages {
        println!("message {} {} of {}", message.id, message.attempts, batch.queue);
        if message.body["throw"] == true {
            return Err("boom".into());
        }
        if message.body["retry"] == true {
            retry.push(message.id);
        }
    }
    Ok(retry)
}
