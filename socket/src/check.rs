//! The cases of the conformance kits that are of the wire: a malformed JSON request and a request with a name that the contract
//! does not declare are refused, and the answers hold no value of them.

use atoom_common::refusal;
use connectrpc::ConnectError;
use connectrpc::client::{ClientTransport, full_body};
use connectrpc::error::ErrorCode;
use hyper::body::Body;
use std::future::poll_fn;
use std::pin::pin;

use crate::{Client, REASON_UNKNOWN_NAME};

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
    let body = format!("\"{CANARY}\"").into_bytes();
    let (status, answer) = post(&client, procedure, "application/json", body)
        .await
        .map_err(|e| e.context("a malformed JSON request"))?;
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

/// The name that no contract declares.
const MADE_UP: &str = "atoom_made_up_name";

/// The number of the made-up field in binary, and the tag of it with a length after it (18999 and wire type 2, as a varint):
/// no contract declares it. The same as in the Go kits.
const MADE_UP_NUMBER: &str = "18999";
const MADE_UP_TAG: [u8; 3] = [0xba, 0xa3, 0x09];

/// Sends requests with a name that no contract declares to a unary procedure of the server `client` reaches, and fails unless
/// each is refused as `invalid_argument` with the reason `unknown_name`, the `field_path` of the name and no value of the
/// request (record 0104): in JSON at the top of the message; in JSON inside the message at `nested` (`puts.0`: a list element of
/// `puts`), when the contract has a message inside; and in binary. `nested` names message fields and list indexes, not the key of
/// a map: the server says `*` for a key (`columns.*.…`). A driver behind a host that switched the rule off does not
/// pass. `procedure` is `/package.Service/Method`.
///
/// # Errors
///
/// A call failed, or a request was not refused so.
pub async fn check_unknown_name(
    client: Client,
    procedure: &str,
    nested: Option<&str>,
) -> anyhow::Result<()> {
    let member = format!(r#"{{"{MADE_UP}":"{CANARY}"}}"#);
    let mut requests = vec![(
        "in JSON",
        "application/json",
        member.clone().into_bytes(),
        MADE_UP.to_owned(),
    )];
    if let Some(place) = nested {
        // The message that holds the member, wrapped from the inside out.
        let body = place.rsplit('.').fold(member, |inner, step| {
            if step.parse::<usize>().is_ok() {
                format!("[{inner}]")
            } else {
                format!(r#"{{"{step}":{inner}}}"#)
            }
        });
        requests.push((
            "nested in JSON",
            "application/json",
            body.into_bytes(),
            format!("{place}.{MADE_UP}"),
        ));
    }
    let mut binary = MADE_UP_TAG.to_vec();
    // The canary is short: its length is one byte.
    binary.push(CANARY.len().try_into()?);
    binary.extend_from_slice(CANARY.as_bytes());
    requests.push((
        "in binary",
        "application/proto",
        binary,
        MADE_UP_NUMBER.to_owned(),
    ));
    for (what, content_type, body, path) in requests {
        let what = format!("an unknown name {what}");
        let (status, answer) = post(&client, procedure, content_type, body)
            .await
            .map_err(|e| e.context(what.clone()))?;
        refused_at(&what, status, &answer, &path)?;
    }
    Ok(())
}

/// Holds an answer to the refusal of record 0104 at `path`, with the status 400 and no value of the request.
fn refused_at(
    what: &str,
    status: http::StatusCode,
    answer: &str,
    path: &str,
) -> anyhow::Result<()> {
    anyhow::ensure!(
        !answer.contains("made-up"),
        "{what}: the answer holds a value of the request (status {status})"
    );
    let refused = serde_json::from_str::<ConnectError>(answer).ok();
    let said = refused.as_ref().and_then(refusal::detail);
    anyhow::ensure!(
        status == http::StatusCode::BAD_REQUEST
            && refused.is_some_and(|e| e.code == ErrorCode::InvalidArgument)
            && said.is_some_and(|d| d.reason == REASON_UNKNOWN_NAME && d.field_path == path),
        "{what}: status {status}, want 400, invalid_argument/{REASON_UNKNOWN_NAME} at {path:?}: {answer}"
    );
    Ok(())
}

/// One unary request of the Connect protocol, and the status and the whole body of its answer.
async fn post(
    client: &Client,
    procedure: &str,
    content_type: &str,
    body: Vec<u8>,
) -> anyhow::Result<(http::StatusCode, String)> {
    let base = client.config().base_uri().to_string();
    let request = http::Request::post(format!("{}{procedure}", base.trim_end_matches('/')))
        .header(http::header::CONTENT_TYPE, content_type)
        .header("connect-protocol-version", "1")
        .body(full_body(body.into()))?;
    let response = client
        .transport()
        .send(request)
        .await
        .map_err(|e| anyhow::anyhow!("the call: {e}"))?;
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
    Ok((status, String::from_utf8_lossy(&answer).into_owned()))
}

#[cfg(test)]
mod tests {
    use super::refused_at;

    /// The refusal of an unknown name at `x`, as the wire has it.
    const REFUSAL: &str = r#"{"code":"invalid_argument","message":"unknown_name","details":[{"type":"atoom.common.v1alpha1.Refusal","value":"Cgx1bmtub3duX25hbWUSAXg"}]}"#;

    #[test]
    fn the_refusal_needs_the_status_400() {
        refused_at("a case", http::StatusCode::BAD_REQUEST, REFUSAL, "x").unwrap();
        assert!(refused_at("a case", http::StatusCode::OK, REFUSAL, "x").is_err());
    }
}
