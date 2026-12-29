//! The hook of the client side. `connectrpc` has no interceptor for a client, so the transport reads from the answer how the call
//! ended: the HTTP status and the error body of a unary Connect call, the last message of a Connect stream, the trailers of gRPC and
//! of gRPC-Web. It keeps only the part that says so, never a message.

use std::task::Poll;
use std::time::{Duration, Instant};

use base64::Engine as _;
use bytes::Bytes;
use connectrpc::client::ClientBody;
use connectrpc::compression::CompressionRegistry;
use connectrpc::error::ErrorDetail;
use connectrpc::{ConnectError, ErrorCode};
use http::{HeaderMap, HeaderValue, Request, StatusCode, header};
use hyper::body::Frame;

use super::{Call, Op, Outcome, Side, classify, outcome_of};

/// The most bytes kept of the part of an answer that says how the call ended. A longer one is read as if it were not there.
const KEEP: usize = 64 << 10;

#[derive(Clone, Copy, PartialEq, Eq)]
enum Wire {
    Unary,
    Stream,
    Grpc,
    GrpcWeb,
}

/// A client's call on its way.
pub(crate) struct Watch {
    call: Call,
    wire: Wire,
    status: StatusCode,
    /// The encoding of the part that is kept, when it is compressed.
    encoding: Option<String>,
    /// The end message of a stream, or the body of a unary error.
    kept: Vec<u8>,
    /// The head of the envelope being read: a flag byte and the length.
    head: [u8; 5],
    have: usize,
    /// What is left of the message of the envelope.
    left: usize,
    /// The head of a gRPC answer that states a status: what counts when no trailers follow it.
    told: Option<HeaderMap>,
}

fn text<'a>(headers: &'a HeaderMap, name: &str) -> Option<&'a str> {
    headers.get(name).and_then(|v| v.to_str().ok())
}

/// `grpc-timeout`: digits and a unit.
fn grpc_timeout(s: &str) -> Option<Duration> {
    let (n, unit) = s.split_at(s.len().checked_sub(1)?);
    let n: u64 = n.parse().ok()?;
    Some(match unit {
        "H" => Duration::from_secs(n.checked_mul(3600)?),
        "M" => Duration::from_secs(n.checked_mul(60)?),
        "S" => Duration::from_secs(n),
        "m" => Duration::from_millis(n),
        "u" => Duration::from_micros(n),
        "n" => Duration::from_nanos(n),
        _ => return None,
    })
}

/// Tells the observer of the call that this request begins. `None` when nothing observes it: then nothing of the request is read.
pub(crate) fn start(request: &Request<ClientBody>) -> Option<Watch> {
    if !super::SET.load(std::sync::atomic::Ordering::Relaxed) {
        return None;
    }
    let headers = request.headers();
    let content = text(headers, header::CONTENT_TYPE.as_str()).unwrap_or("");
    let wire = if content.starts_with("application/grpc-web") {
        Wire::GrpcWeb
    } else if content.starts_with("application/grpc") {
        Wire::Grpc
    } else if content.starts_with("application/connect+") {
        Wire::Stream
    } else {
        Wire::Unary
    };
    let timeout = text(headers, "connect-timeout-ms")
        .and_then(|s| s.parse().ok())
        .map(Duration::from_millis)
        .or_else(|| text(headers, "grpc-timeout").and_then(grpc_timeout));
    let call = super::start(&Op {
        side: Side::Client,
        procedure: request.uri().path().trim_start_matches('/'),
        stream: wire == Wire::Stream,
    })?
    .with_deadline(timeout.and_then(|t| Instant::now().checked_add(t)));
    Some(Watch {
        call,
        wire,
        status: StatusCode::OK,
        encoding: None,
        kept: Vec::new(),
        head: [0; 5],
        have: 0,
        left: 0,
        told: None,
    })
}

/// Puts the trace of this call on the request when the observer carries traces: a `traceparent` that the request had is taken off,
/// so that only the one of a recorded span leaves.
pub(crate) fn carry(request: &mut Request<ClientBody>, watch: Option<&mut Watch>) {
    let Some(installed) = super::installed() else {
        return;
    };
    if installed.propagator().is_none() {
        return;
    }
    request.headers_mut().remove(super::TRACEPARENT);
    if let Some(value) = watch.and_then(|w| w.call.traceparent())
        && let Ok(value) = HeaderValue::from_str(&value)
    {
        request.headers_mut().insert(super::TRACEPARENT, value);
    }
}

/// The code that the Connect protocol gives an HTTP status with no error of its own.
fn code_of(status: StatusCode) -> ErrorCode {
    match status.as_u16() {
        400 => ErrorCode::Internal,
        401 => ErrorCode::Unauthenticated,
        403 => ErrorCode::PermissionDenied,
        404 => ErrorCode::Unimplemented,
        429 | 502..=504 => ErrorCode::Unavailable,
        _ => ErrorCode::Unknown,
    }
}

#[derive(serde::Deserialize)]
struct WireError {
    code: Option<String>,
    #[serde(default)]
    details: Vec<ErrorDetail>,
}

#[derive(serde::Deserialize)]
struct EndStream {
    error: Option<WireError>,
}

fn outcome_of_wire(e: WireError, status: StatusCode) -> Outcome {
    let code = e
        .code
        .and_then(|c| c.parse().ok())
        .unwrap_or_else(|| code_of(status));
    let mut error = ConnectError::new(code, "");
    error.details = e.details;
    outcome_of(&error)
}

impl Watch {
    /// Runs `f`, a part of the call's work in this process, in the context of the call.
    pub(crate) fn within<T>(&mut self, f: impl FnOnce() -> T) -> T {
        self.call.within(f)
    }

    /// The call ended with no answer.
    pub(crate) fn failed(self, e: &ConnectError) {
        self.call.end(outcome_of(e));
    }

    /// The head of the answer is there. `None` when it ended the call.
    pub(crate) fn answered(mut self, status: StatusCode, headers: &HeaderMap) -> Option<Self> {
        self.status = status;
        let encoding = match self.wire {
            Wire::Unary => header::CONTENT_ENCODING.as_str(),
            Wire::Stream => "connect-content-encoding",
            Wire::Grpc | Wire::GrpcWeb => "grpc-encoding",
        };
        self.encoding = text(headers, encoding).map(str::to_owned);
        match self.wire {
            // An answer with no message states its status in the head. Trailers may follow all the same, and say more.
            Wire::Grpc | Wire::GrpcWeb if headers.contains_key("grpc-status") => {
                self.told = Some(headers.clone());
                Some(self)
            }
            Wire::Stream | Wire::Grpc | Wire::GrpcWeb if status != StatusCode::OK => {
                self.call.end(classify(Some(code_of(status)), ""));
                None
            }
            Wire::Stream | Wire::Grpc | Wire::GrpcWeb => {
                // Dropped from here on, a stream was closed by its caller.
                self.call.closes = self.wire == Wire::Stream;
                Some(self)
            }
            Wire::Unary => Some(self),
        }
    }

    /// What one poll of the body gave. `at_end`: the body says that nothing follows, and may not be polled again. Takes the call
    /// out of `watch` when it has ended.
    pub(crate) fn polled<E>(
        watch: &mut Option<Box<Self>>,
        polled: &Poll<Option<Result<Frame<Bytes>, E>>>,
        at_end: bool,
    ) {
        let Some(w) = watch.as_mut() else { return };
        match polled {
            Poll::Pending => {}
            Poll::Ready(Some(Ok(frame))) => {
                if let Some(trailers) = frame.trailers_ref()
                    && w.wire == Wire::Grpc
                {
                    if let Some(w) = watch.take() {
                        w.trailers(trailers);
                    }
                } else if (frame.data_ref().is_some_and(|d| w.data(d)) || at_end)
                    && let Some(w) = watch.take()
                {
                    w.end();
                }
            }
            Poll::Ready(Some(Err(_))) => {
                if let Some(w) = watch.take() {
                    w.broken();
                }
            }
            Poll::Ready(None) => {
                if let Some(w) = watch.take() {
                    w.end();
                }
            }
        }
    }

    /// Bytes of the body. `true` when they ended the call.
    fn data(&mut self, mut data: &[u8]) -> bool {
        match self.wire {
            Wire::Grpc => return false,
            Wire::Unary => {
                if self.status != StatusCode::OK && self.kept.len() + data.len() <= KEEP {
                    self.kept.extend_from_slice(data);
                }
                return false;
            }
            Wire::Stream | Wire::GrpcWeb => {}
        }
        let end = if self.wire == Wire::Stream {
            0x02
        } else {
            0x80
        };
        while !data.is_empty() {
            if self.have < self.head.len() {
                let n = data.len().min(self.head.len() - self.have);
                self.head[self.have..self.have + n].copy_from_slice(&data[..n]);
                self.have += n;
                data = &data[n..];
                if self.have < self.head.len() {
                    break;
                }
                let [_, a, b, c, d] = self.head;
                self.left = u32::from_be_bytes([a, b, c, d]) as usize;
            }
            let n = data.len().min(self.left);
            let last = self.head[0] & end != 0;
            if last && self.kept.len() + n <= KEEP {
                self.kept.extend_from_slice(&data[..n]);
            }
            self.left -= n;
            data = &data[n..];
            if self.left == 0 {
                if last {
                    return true;
                }
                self.have = 0;
            }
        }
        false
    }

    /// The part kept, not compressed.
    fn plain(&mut self, compressed: bool) -> Option<Bytes> {
        let kept = Bytes::from(std::mem::take(&mut self.kept));
        match self.encoding.as_deref() {
            Some(encoding) if compressed => CompressionRegistry::default()
                .decompress_with_limit(encoding, kept, KEEP)
                .ok(),
            _ => Some(kept),
        }
    }

    /// The trailers of a gRPC answer, which end the call.
    fn trailers(self, trailers: &HeaderMap) {
        let status: Option<u32> = text(trailers, "grpc-status").and_then(|s| s.parse().ok());
        let outcome = match status {
            Some(0) => Outcome::default(),
            Some(n) => {
                let code = ErrorCode::from_grpc_code(n).unwrap_or(ErrorCode::Unknown);
                let mut error = ConnectError::new(code, "");
                error.details = text(trailers, "grpc-status-details-bin")
                    .map(details)
                    .unwrap_or_default();
                outcome_of(&error)
            }
            None => classify(Some(ErrorCode::Unknown), ""),
        };
        self.call.end(outcome);
    }

    /// The end of the body, or of the part of it that says how the call ended. Also an answer that has no body.
    pub(crate) fn end(mut self) {
        match self.wire {
            Wire::Unary if self.status == StatusCode::OK => self.call.end(Outcome::default()),
            Wire::Unary => {
                let status = self.status;
                let error = self
                    .plain(true)
                    .and_then(|b| serde_json::from_slice::<WireError>(&b).ok());
                self.call.end(match error {
                    Some(e) => outcome_of_wire(e, status),
                    None => classify(Some(code_of(status)), ""),
                });
            }
            Wire::Stream => {
                let complete = self.have == self.head.len() && self.left == 0;
                let flags = self.head[0];
                let end = (complete && flags & 0x02 != 0)
                    .then(|| self.plain(flags & 0x01 != 0))
                    .flatten()
                    .and_then(|b| serde_json::from_slice::<EndStream>(&b).ok());
                let status = self.status;
                self.call.end(match end {
                    Some(EndStream { error: Some(e) }) => outcome_of_wire(e, status),
                    Some(EndStream { error: None }) => Outcome::default(),
                    // A stream with no end: the peer went away.
                    None => classify(Some(ErrorCode::Internal), ""),
                });
            }
            Wire::GrpcWeb if self.kept.is_empty() && self.told.is_some() => {
                let told = self.told.take().unwrap_or_default();
                self.trailers(&told);
            }
            Wire::GrpcWeb => {
                let mut trailers = HeaderMap::new();
                let compressed = self.head[0] & 0x01 != 0;
                for line in self
                    .plain(compressed)
                    .as_deref()
                    .unwrap_or_default()
                    .split(|&b| b == b'\n')
                {
                    let Some(at) = line.iter().position(|&b| b == b':') else {
                        continue;
                    };
                    if let (Ok(name), Ok(value)) = (
                        http::HeaderName::from_bytes(&line[..at]),
                        http::HeaderValue::from_bytes(line[at + 1..].trim_ascii()),
                    ) {
                        trailers.insert(name, value);
                    }
                }
                self.trailers(&trailers);
            }
            // gRPC says it in trailers: none came.
            Wire::Grpc => match self.told.take() {
                Some(told) => self.trailers(&told),
                None => self.call.end(classify(Some(ErrorCode::Internal), "")),
            },
        }
    }

    /// The body could not be read.
    fn broken(self) {
        let code = if self.call.late() {
            ErrorCode::DeadlineExceeded
        } else {
            ErrorCode::Unavailable
        };
        self.call.end(classify(Some(code), ""));
    }
}

/// A field of a Protobuf message: its number and, for a length-delimited one, its bytes.
fn field<'a>(data: &mut &'a [u8]) -> Option<(u64, &'a [u8])> {
    fn varint(data: &mut &[u8]) -> Option<u64> {
        let mut v = 0u64;
        for shift in (0..64).step_by(7) {
            let (&b, rest) = data.split_first()?;
            *data = rest;
            v |= u64::from(b & 0x7f) << shift;
            if b < 0x80 {
                return Some(v);
            }
        }
        None
    }
    let key = varint(data)?;
    let value = match key & 7 {
        0 => {
            varint(data)?;
            &[]
        }
        2 => {
            let n = usize::try_from(varint(data)?).ok()?;
            let (value, rest) = data.split_at_checked(n)?;
            *data = rest;
            value
        }
        _ => return None,
    };
    Some((key >> 3, value))
}

/// The details of a `google.rpc.Status` as `grpc-status-details-bin` carries it: field 3, each an `Any`.
fn details(encoded: &str) -> Vec<ErrorDetail> {
    use base64::engine::general_purpose::{STANDARD, STANDARD_NO_PAD};
    let Ok(raw) = STANDARD_NO_PAD
        .decode(encoded)
        .or_else(|_| STANDARD.decode(encoded))
    else {
        return Vec::new();
    };
    let mut status = raw.as_slice();
    let mut out = Vec::new();
    while let Some((number, mut any)) = field(&mut status) {
        if number != 3 {
            continue;
        }
        let (mut type_url, mut value) = (String::new(), String::new());
        while let Some((number, bytes)) = field(&mut any) {
            match number {
                1 => type_url = String::from_utf8_lossy(bytes).into_owned(),
                2 => value = STANDARD_NO_PAD.encode(bytes),
                _ => {}
            }
        }
        out.push(ErrorDetail {
            type_url,
            value: Some(value),
            debug: None,
        });
    }
    out
}
