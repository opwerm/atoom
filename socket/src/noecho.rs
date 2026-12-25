//! A request a server cannot read is refused with an error that holds no value of it.
//!
//! `connectrpc` answers a JSON message it cannot read with the text of `serde_json`, which quotes what it could not read
//! (`invalid type: string "..."`). Callers and proxies log errors, and a request can hold a PIN, a plaintext or a token. So
//! [`serve`](crate::serve), [`serve_tls`](crate::serve_tls) and [`in_process`](crate::in_process) add [`NoEcho`] to every service
//! they make; a host that makes a `ConnectRpcService` of its own adds it itself, as the first and as the last interceptor.
//!
//! The Protobuf decoder's errors name no value, and are left as they are.

use connectrpc::interceptor::{
    Interceptor, Next, NextStream, PayloadStream, StreamRequest, StreamResponse, UnaryRequest,
    UnaryResponse, async_trait,
};
use connectrpc::{ConnectError, ErrorCode};
use futures::StreamExt;

/// The start of the message of `connectrpc`'s error of a JSON message it cannot read.
const JSON: &str = "failed to decode JSON: ";

/// The interceptor that takes the values out of the error of a JSON message that cannot be read. The code and the details stay, and
/// of the text only the line and the column.
#[derive(Clone, Copy, Debug, Default)]
pub struct NoEcho;

/// `e` as it goes out.
fn scrub(mut e: ConnectError) -> ConnectError {
    if e.code != ErrorCode::InvalidArgument {
        return e;
    }
    let Some(said) = e.message.as_deref().and_then(|m| m.strip_prefix(JSON)) else {
        return e;
    };
    e.message = Some(match position(said) {
        Some((line, column)) => {
            format!("{JSON}invalid JSON at line {line}, column {column}")
        }
        None => format!("{JSON}invalid JSON"),
    });
    e
}

/// The line and the column that `serde_json` puts at the end of an error: two numbers, and nothing of the message can pass as one.
fn position(said: &str) -> Option<(u64, u64)> {
    let (_, at) = said.rsplit_once(" at line ")?;
    let (line, column) = at.split_once(" column ")?;
    Some((line.parse().ok()?, column.parse().ok()?))
}

#[async_trait]
impl Interceptor for NoEcho {
    async fn intercept_unary(
        &self,
        req: UnaryRequest,
        next: Next<'_>,
    ) -> Result<UnaryResponse, ConnectError> {
        next.run(req).await.map_err(scrub)
    }

    async fn intercept_streaming(
        &self,
        req: StreamRequest,
        inbound: PayloadStream,
        next: NextStream<'_>,
    ) -> Result<StreamResponse, ConnectError> {
        // A message of a request stream is decoded while the handler reads it, so its error may come out of the response stream.
        let res = next.run(req, inbound).await.map_err(scrub)?;
        Ok(
            res.map_body(|body| -> PayloadStream {
                Box::pin(body.map(|item| item.map_err(scrub)))
            }),
        )
    }
}

#[cfg(test)]
mod tests {
    use std::future::poll_fn;
    use std::pin::pin;

    use atoom_common::atoom::common::v1alpha1::Refusal;
    use connectrpc::client::{ClientTransport, full_body};
    use connectrpc::{RequestContext, Response, Router, ServiceStream};
    use connectrpc::{handler_fn, streaming_handler_fn};
    use hyper::body::Body;

    use super::*;
    use crate::in_process;

    fn router() -> Router {
        Router::new()
            .route_server_stream(
                "atoom.test.v1.Body",
                "Count",
                streaming_handler_fn(|_ctx: RequestContext, _r: Refusal| async move {
                    let s: ServiceStream<Refusal> = Box::pin(futures::stream::empty());
                    Response::ok(s)
                }),
            )
            .route(
                "atoom.test.v1.Body",
                "Ping",
                handler_fn(|_ctx: RequestContext, r: Refusal| async move { Response::ok(r) }),
            )
    }

    /// Every shape of an answer: the body of a unary call, the last frame of a stream, the trailers of gRPC.
    #[tokio::test(flavor = "multi_thread", worker_threads = 2)]
    async fn no_shape_of_a_call_echoes_the_request() {
        let message = b"\"atoom-made-up-secret!\"";
        for (method, content_type) in [
            ("Ping", "application/json"),
            ("Ping", "application/grpc+json"),
            ("Count", "application/connect+json"),
            ("Count", "application/grpc+json"),
            ("Count", "application/grpc-web+json"),
        ] {
            // Every shape but Connect unary is an envelope: a flag byte, the length, the message.
            let body = if content_type == "application/json" {
                message.to_vec()
            } else {
                let mut b = vec![0u8];
                b.extend_from_slice(&u32::try_from(message.len()).unwrap().to_be_bytes());
                b.extend_from_slice(message);
                b
            };
            let client = in_process(router());
            let request =
                http::Request::post(format!("http://in-process/atoom.test.v1.Body/{method}"))
                    .header("content-type", content_type)
                    .body(full_body(body.into()))
                    .unwrap();
            let response = client.transport().send(request).await.unwrap();
            let mut answer = format!("{:?}", response.headers());
            let mut frames = pin!(response.into_body());
            while let Some(frame) = poll_fn(|cx| frames.as_mut().poll_frame(cx)).await {
                match frame.unwrap().into_data() {
                    Ok(data) => answer.push_str(&String::from_utf8_lossy(&data)),
                    Err(trailers) => answer.push_str(&format!("{:?}", trailers.trailers_ref())),
                }
            }
            assert!(
                answer.contains("JSON"),
                "{method} {content_type}: not refused as unreadable: {answer}"
            );
            assert!(
                !answer.contains("made"),
                "{method} {content_type}: the answer holds a value of the request: {answer}"
            );
        }
    }

    #[test]
    fn only_the_position_is_kept() {
        let out = scrub(ConnectError::invalid_argument(
            "failed to decode JSON: invalid type: string \"made-up at line 7 column x\", expected u32 at line 1 column 30",
        ));
        assert_eq!(
            out.message.as_deref(),
            Some("failed to decode JSON: invalid JSON at line 1, column 30")
        );
        let out = scrub(ConnectError::invalid_argument(
            "failed to decode JSON: made-up",
        ));
        assert_eq!(
            out.message.as_deref(),
            Some("failed to decode JSON: invalid JSON")
        );
    }

    #[test]
    fn another_error_is_left_as_it_is() {
        let out = scrub(ConnectError::invalid_argument("pin"));
        assert_eq!(out.message.as_deref(), Some("pin"));
    }
}
