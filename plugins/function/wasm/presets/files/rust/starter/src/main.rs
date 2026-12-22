//! A Kild function. fetch answers HTTP (Triggers → HTTP shows its URL),
//! scheduled runs on its schedules, queue gets batches from its queues.
//! Variables you set on the function arrive in the environment (std::env::var).
use serde::Deserialize;
use serde_json::{Value, json};
use wstd::http::{Body, Error, Request, Response, StatusCode};

/// Everything arrives as a request. Kild marks its own with x-kild-trigger,
/// a header that nobody else can send.
#[wstd::http_server]
async fn main(mut req: Request<Body>) -> Result<Response<Body>, Error> {
    let trigger = req.headers().get("x-kild-trigger").cloned();
    match trigger.as_ref().map(|kind| kind.as_bytes()) {
        Some(b"schedule") => scheduled(req.body_mut().json().await?),
        Some(_) => queue(req.body_mut().json().await?),
        None => fetch(&req),
    }
}

fn fetch(req: &Request<Body>) -> Result<Response<Body>, Error> {
    let query = req.uri().query().unwrap_or("");
    let name = form_urlencoded::parse(query.as_bytes())
        .find(|(key, _)| key == "name")
        .map_or("world".into(), |(_, value)| value);
    println!("Hello {name} from {}", req.uri().path());
    answer(json!({ "message": format!("Hello, {name}!") }))
}

#[derive(Deserialize)]
struct Event {
    cron: String,
}

fn scheduled(event: Event) -> Result<Response<Body>, Error> {
    println!("Scheduled run ({})", event.cron);
    Ok(Response::builder()
        .status(StatusCode::NO_CONTENT)
        .body(Body::empty())?)
}

#[derive(Deserialize)]
struct Batch {
    queue: String,
    messages: Vec<Message>,
}

#[derive(Deserialize)]
struct Message {
    id: String,
    body: Value,
}

/// The ids in retry are delivered again later; an error delivers the whole batch again.
fn queue(batch: Batch) -> Result<Response<Body>, Error> {
    for message in &batch.messages {
        println!("{} {}: {}", batch.queue, message.id, message.body);
    }
    answer(json!({ "retry": [] }))
}

fn answer(body: Value) -> Result<Response<Body>, Error> {
    Ok(Response::builder()
        .header("content-type", "application/json")
        .body(body.to_string().into())?)
}
