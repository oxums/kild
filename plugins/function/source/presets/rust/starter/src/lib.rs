//! A Kild function. handle answers HTTP (Triggers → HTTP shows its URL),
//! scheduled runs on its schedules, queue gets batches from its queues.
//! Variables you set on the function arrive in the environment (std::env::var).
use bytes::Bytes;
use chrono::Utc;
use http::{Request, Response};
use serde::Deserialize;
use serde_json::{Value, json};

pub async fn handle(req: Request<Bytes>) -> http::Result<Response<String>> {
    let query = req.uri().query().unwrap_or("");
    let name = form_urlencoded::parse(query.as_bytes())
        .find(|(key, _)| key == "name")
        .map_or("world".into(), |(_, value)| value);
    println!("Hello {name} from {}", req.uri().path());
    let body = json!({ "message": format!("Hello, {name}!"), "at": Utc::now().to_rfc3339() });
    Response::builder()
        .header("content-type", "application/json")
        .body(body.to_string())
}

#[derive(Deserialize)]
pub struct Event {
    pub cron: String,
}

pub async fn scheduled(event: Event) {
    println!("Scheduled run ({})", event.cron);
}

#[derive(Deserialize)]
pub struct Batch {
    pub queue: String,
    pub messages: Vec<Message>,
}

#[derive(Deserialize)]
pub struct Message {
    pub id: String,
    pub body: Value,
}

/// Returns the ids of the messages to deliver again later.
pub async fn queue(batch: Batch) -> Vec<String> {
    for message in &batch.messages {
        println!("{}: {}", batch.queue, message.body);
    }
    vec![]
}
