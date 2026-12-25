//! The case of the conformance kits: a malformed JSON request is refused, and the answer holds no value of it.

use connectrpc::client::{ClientTransport, full_body};
use hyper::body::Body;
use std::future::poll_fn;
use std::pin::pin;

use crate::Client;

/// The value of the malformed request: made up, and found in no honest answer.
const CANARY: &str = "atoom-made-up-secret!";

/// Sends one malformed JSON request to a unary procedure of the server `client` reaches, and fails when the answer holds the value
/// that was sent, or when the request is not refused as `invalid_argument`. The request is a JSON string where the message belongs,
/// which no procedure reads, so it works for every contract and for a server in any language. `procedure` is `/package.Service/Method`.
///
/// # Errors
///
/// The call failed, the answer holds the value, or the request was not refused.
pub async fn check_no_echo(client: Client, procedure: &str) -> anyhow::Result<()> {
    let base = client.config().base_uri().to_string();
    let request = http::Request::post(format!("{}{procedure}", base.trim_end_matches('/')))
        .header(http::header::CONTENT_TYPE, "application/json")
        .header("connect-protocol-version", "1")
        .body(full_body(format!("\"{CANARY}\"").into()))?;
    let response = client
        .transport()
        .send(request)
        .await
        .map_err(|e| anyhow::anyhow!("a malformed JSON request: {e}"))?;
    let status = response.status();
    let mut body = pin!(response.into_body());
    let mut answer = Vec::new();
    while let Some(frame) = poll_fn(|cx| body.as_mut().poll_frame(cx)).await {
        let frame = frame.map_err(|e| anyhow::anyhow!("read the answer: {e}"))?;
        if let Ok(data) = frame.into_data() {
            answer.extend_from_slice(&data);
        }
        anyhow::ensure!(answer.len() <= 1 << 20, "the answer is over 1 MiB");
    }
    let answer = String::from_utf8_lossy(&answer);
    // The answer is not quoted when it holds the value: the kit must not repeat what it forbids.
    anyhow::ensure!(
        !answer.contains("made-up"),
        "the answer to a malformed JSON request holds a value of the request (status {status})"
    );
    anyhow::ensure!(
        status == http::StatusCode::BAD_REQUEST && answer.contains("\"invalid_argument\""),
        "a malformed JSON request: status {status}, want 400 and invalid_argument: {answer}"
    );
    Ok(())
}
