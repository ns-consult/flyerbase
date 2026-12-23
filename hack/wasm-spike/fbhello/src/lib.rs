use spin_sdk::http::{IntoResponse, Request, Response};
use spin_sdk::http_component;

/// Answers a Flyerbase event delivery: CloudEvents binary mode puts the event
/// type in the ce-type header and the data in the body.
#[http_component]
fn handle(req: Request) -> anyhow::Result<impl IntoResponse> {
    let ty = req
        .header("ce-type")
        .and_then(|h| h.as_str())
        .unwrap_or("none")
        .to_string();
    let n = req.body().len();
    println!("event type={ty} bytes={n}");
    Ok(Response::builder()
        .status(200)
        .header("content-type", "text/plain")
        .body(format!("ok type={ty} bytes={n}\n"))
        .build())
}
