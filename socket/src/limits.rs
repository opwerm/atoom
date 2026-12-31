//! The limits of a server's connections: streams, frames, and the time an answer may take to be taken. The Go servers of package
//! `socket` have the same.
//!
//! hyper gives no way to end one stream of HTTP/2 from outside while its answer waits for the client's window, so an answer that is
//! late closes its connection.

use std::collections::HashMap;
use std::convert::Infallible;
use std::pin::Pin;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex, PoisonError};
use std::task::{Context, Poll};

use anyhow::bail;
use bytes::Bytes;
use connectrpc::interceptor::{
    Interceptor, Next, NextStream, PayloadStream, StreamRequest, StreamResponse, UnaryRequest,
    UnaryResponse, async_trait,
};
use connectrpc::{ConnectError, ConnectRpcBody, ConnectRpcService};
use hyper::body::{Body, Frame, SizeHint};
use hyper_util::rt::TokioExecutor;
use hyper_util::server::conn::auto::Builder as AutoBuilder;
use tokio::io::{AsyncRead, AsyncWrite, ReadBuf};
use tokio::sync::Notify;
use tokio::time::{Duration, Instant, Sleep};

use crate::guard::Refuse;
use crate::server::checked;

/// How long an answer may make no progress before it is ended, unless `answer_timeout` says otherwise.
pub const DEFAULT_ANSWER_TIMEOUT: Duration = Duration::from_secs(120);
/// How many streams one HTTP/2 connection of the network listener has open at once, unless `max_concurrent_streams` says otherwise.
pub const DEFAULT_TLS_MAX_CONCURRENT_STREAMS: u32 = 100;
/// The same on a UNIX socket, where one connection often carries the calls of many people.
pub const DEFAULT_MAX_CONCURRENT_STREAMS: u32 = 250;
/// The largest HTTP/2 frame a server reads, unless `max_frame_size` says otherwise.
pub const DEFAULT_MAX_FRAME_SIZE: u32 = 16 << 10;
/// The whole time an answer to a refused call has.
pub(crate) const REFUSAL_TIMEOUT: Duration = Duration::from_secs(10);

pub(crate) const MAX_STREAMS_SETTING: u32 = 10_000;
pub(crate) const MAX_FRAME_SETTING: u32 = (1 << 24) - 1;
/// What the network listener holds of request bodies before the handler reads them, for one connection and for one stream (the
/// flow control window of HTTP/2), unless `receive_window` says otherwise.
pub const DEFAULT_RECEIVE_WINDOW: u32 = 1 << 20;
pub(crate) const MIN_RECEIVE_WINDOW: u32 = (64 << 10) - 1;
pub(crate) const MAX_RECEIVE_WINDOW: u32 = 16 << 20;
/// The most of an answer that is handed on under one deadline: a larger one goes in pieces, so that progress counts.
pub(crate) const PIECE: usize = 16 << 10;

/// The settings of one server's connections.
#[derive(Clone, Copy, Debug)]
pub(crate) struct Limits {
    pub(crate) streams: u32,
    pub(crate) frame: u32,
    pub(crate) answer: Duration,
    pub(crate) refusal: Duration,
}

impl Limits {
    /// Checks the settings of a configuration: 0 is the default, and a value out of range is refused.
    pub(crate) fn new(
        streams: u32,
        frame: u32,
        answer: Duration,
        refusal: Duration,
        default_streams: u32,
    ) -> anyhow::Result<Self> {
        if streams > MAX_STREAMS_SETTING {
            bail!("max_concurrent_streams {streams} is not within 1 and {MAX_STREAMS_SETTING}");
        }
        if frame != 0 && !(DEFAULT_MAX_FRAME_SIZE..=MAX_FRAME_SETTING).contains(&frame) {
            bail!(
                "max_frame_size {frame} is not within {DEFAULT_MAX_FRAME_SIZE} and {MAX_FRAME_SETTING}"
            );
        }
        Ok(Self {
            streams: if streams == 0 {
                default_streams
            } else {
                streams
            },
            frame: if frame == 0 {
                DEFAULT_MAX_FRAME_SIZE
            } else {
                frame
            },
            answer: if answer.is_zero() {
                DEFAULT_ANSWER_TIMEOUT
            } else {
                answer
            },
            refusal,
        })
    }

    /// The streams and the frame of HTTP/2 on `builder`.
    pub(crate) fn apply(self, builder: &mut AutoBuilder<TokioExecutor>) {
        builder
            .http2()
            .max_concurrent_streams(self.streams)
            .max_frame_size(self.frame);
    }

    /// The receive windows of the network listener.
    pub(crate) fn apply_windows(builder: &mut AutoBuilder<TokioExecutor>, window: u32) {
        builder
            .http2()
            .initial_stream_window_size(window)
            .initial_connection_window_size(window);
    }
}

/// The deadlines of the answers of one connection.
#[derive(Default)]
pub(crate) struct Watch {
    due: Mutex<Deadlines>,
    sooner: Notify,
}

#[derive(Default)]
struct Deadlines {
    next_id: u64,
    of: HashMap<u64, Instant>,
    /// HTTP/1.1 refusals that are whole in the buffer of the connection but not written yet: their deadlines stand until then.
    unwritten: Vec<u64>,
    /// When [`Watch::late`] wakes by itself.
    waking: Option<Instant>,
}

impl Watch {
    fn lock(&self) -> std::sync::MutexGuard<'_, Deadlines> {
        self.due.lock().unwrap_or_else(PoisonError::into_inner)
    }

    fn set(&self, id: u64, at: Instant) {
        let mut due = self.lock();
        due.of.insert(id, at);
        if due.waking.is_none_or(|w| at < w) {
            due.waking = Some(at);
            self.sooner.notify_one();
        }
    }

    /// All that the connection had in its buffer is written.
    fn flushed(&self) {
        let due = &mut *self.lock();
        for id in due.unwritten.drain(..) {
            due.of.remove(&id);
        }
    }

    /// Resolves once an answer is past its deadline: the connection is then to be dropped.
    pub(crate) async fn late(&self) {
        loop {
            let next = {
                let mut due = self.lock();
                due.waking = due.of.values().min().copied();
                due.waking
            };
            match next {
                Some(at) if at <= Instant::now() => return,
                Some(at) => tokio::select! {
                    () = tokio::time::sleep_until(at) => {}
                    () = self.sooner.notified() => {}
                },
                None => self.sooner.notified().await,
            }
        }
    }
}

/// The body of an answer under its deadline. A deadline for progress runs from the moment a piece is handed on until the next one is
/// asked for, so none runs while a handler has nothing to say; the deadline of a refusal runs from the start to the end.
pub(crate) struct Paced {
    inner: ConnectRpcBody,
    watch: Arc<Watch>,
    id: u64,
    /// The time for one piece, or `None` for a refusal, whose one deadline is set at the start.
    progress: Option<Duration>,
    rest: Bytes,
    /// HTTP/2: the last byte of what the handler gave goes by itself. hyper asks for it at once, and sends it only when the stream
    /// has room again, which is when all before it was written; so the deadline stands until then.
    hold_last: bool,
    /// An HTTP/1.1 refusal: hyper is done with the body when it is in the buffer, so the deadline stands until a flush.
    until_flushed: bool,
}

impl Paced {
    fn new(
        inner: ConnectRpcBody,
        watch: Arc<Watch>,
        limits: Limits,
        refused: bool,
        hold_last: bool,
    ) -> Self {
        let id = {
            let mut due = watch.lock();
            due.next_id += 1;
            due.next_id
        };
        if refused {
            watch.set(id, Instant::now() + limits.refusal);
        }
        Self {
            inner,
            watch,
            id,
            progress: (!refused).then_some(limits.answer),
            rest: Bytes::new(),
            hold_last,
            until_flushed: refused && !hold_last,
        }
    }
}

impl Drop for Paced {
    fn drop(&mut self) {
        let mut due = self.watch.lock();
        if self.until_flushed {
            due.unwritten.push(self.id);
        } else {
            due.of.remove(&self.id);
        }
    }
}

impl Body for Paced {
    type Data = Bytes;
    type Error = Infallible;

    fn poll_frame(
        self: Pin<&mut Self>,
        cx: &mut Context<'_>,
    ) -> Poll<Option<Result<Frame<Bytes>, Infallible>>> {
        let this = self.get_mut();
        if this.progress.is_some() {
            this.watch.lock().of.remove(&this.id);
        }
        let frame = if this.rest.is_empty() {
            match Pin::new(&mut this.inner).poll_frame(cx) {
                Poll::Ready(Some(Ok(f))) => match f.into_data() {
                    Ok(data) => {
                        this.rest = data;
                        None
                    }
                    Err(trailers) => Some(trailers),
                },
                other => return other,
            }
        } else {
            None
        };
        let frame = frame.unwrap_or_else(|| {
            let n = this.rest.len();
            let keep = usize::from(this.hold_last && n > 1);
            Frame::data(this.rest.split_to((n - keep).min(PIECE)))
        });
        // No deadline when the time overflows: `Duration::MAX` is no limit.
        if let Some(at) = this.progress.and_then(|l| Instant::now().checked_add(l)) {
            this.watch.set(this.id, at);
        }
        Poll::Ready(Some(Ok(frame)))
    }

    fn is_end_stream(&self) -> bool {
        self.rest.is_empty() && self.inner.is_end_stream()
    }

    fn size_hint(&self) -> SizeHint {
        let inner = self.inner.size_hint();
        let rest = self.rest.len() as u64;
        let mut hint = SizeHint::new();
        hint.set_lower(inner.lower() + rest);
        if let Some(upper) = inner.upper() {
            hint.set_upper(upper + rest);
        }
        hint
    }
}

/// Set once a call reaches the host's part of the chain: an answer made before that is a refusal.
#[derive(Clone, Default)]
struct Reached(Arc<AtomicBool>);

/// The interceptor directly after the guard's [`Refuser`](crate::guard::Refuser), before the host's own: it marks the call as
/// taken.
pub(crate) struct Mark;

#[async_trait]
impl Interceptor for Mark {
    async fn intercept_unary(
        &self,
        req: UnaryRequest,
        next: Next<'_>,
    ) -> Result<UnaryResponse, ConnectError> {
        if let Some(r) = req.ctx.extensions().get::<Reached>() {
            r.0.store(true, Ordering::SeqCst);
        }
        next.run(req).await
    }

    async fn intercept_streaming(
        &self,
        req: StreamRequest,
        inbound: PayloadStream,
        next: NextStream<'_>,
    ) -> Result<StreamResponse, ConnectError> {
        if let Some(r) = req.ctx.extensions().get::<Reached>() {
            r.0.store(true, Ordering::SeqCst);
        }
        next.run(req, inbound).await
    }
}

/// [`checked`], with the answer under its deadline. A call the guard refused, and one the service answered before it reached the
/// interceptors (a message over the limit), has one fixed time for all of its answer.
pub(crate) async fn answered<B>(
    service: ConnectRpcService,
    mut req: http::Request<B>,
    verdict: Result<(), Refuse>,
    watch: Arc<Watch>,
    limits: Limits,
) -> Result<http::Response<Paced>, Infallible>
where
    B: Body<Data = Bytes> + Send + 'static,
    B::Error: std::error::Error + Send + Sync + 'static,
{
    let reached = Reached::default();
    req.extensions_mut().insert(reached.clone());
    let denied = verdict.is_err();
    let hold_last = req.version() == http::Version::HTTP_2;
    let res = checked(service, req, verdict).await?;
    let refused = denied || !reached.0.load(Ordering::SeqCst);
    Ok(res.map(|body| Paced::new(body, watch, limits, refused, hold_last)))
}

/// A stream whose writes fail once none of them has made progress for `limit`.
pub(crate) struct Stalled<S> {
    inner: S,
    limit: Duration,
    since: Option<Pin<Box<Sleep>>>,
    /// Told of each flush.
    watch: Arc<Watch>,
}

impl<S> Stalled<S> {
    pub(crate) fn new(inner: S, limit: Duration, watch: Arc<Watch>) -> Self {
        Self {
            inner,
            limit,
            since: None,
            watch,
        }
    }

    fn timed<T>(
        &mut self,
        cx: &mut Context<'_>,
        polled: Poll<std::io::Result<T>>,
    ) -> Poll<std::io::Result<T>> {
        if polled.is_ready() {
            self.since = None;
            return polled;
        }
        let limit = self.limit;
        let timer = self
            .since
            .get_or_insert_with(|| Box::pin(tokio::time::sleep(limit)));
        if timer.as_mut().poll(cx).is_ready() {
            return Poll::Ready(Err(std::io::ErrorKind::TimedOut.into()));
        }
        Poll::Pending
    }
}

impl<S: AsyncRead + Unpin> AsyncRead for Stalled<S> {
    fn poll_read(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &mut ReadBuf<'_>,
    ) -> Poll<std::io::Result<()>> {
        Pin::new(&mut self.inner).poll_read(cx, buf)
    }
}

impl<S: AsyncWrite + Unpin> AsyncWrite for Stalled<S> {
    fn poll_write(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &[u8],
    ) -> Poll<std::io::Result<usize>> {
        let polled = Pin::new(&mut self.inner).poll_write(cx, buf);
        self.timed(cx, polled)
    }

    fn poll_write_vectored(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        bufs: &[std::io::IoSlice<'_>],
    ) -> Poll<std::io::Result<usize>> {
        let polled = Pin::new(&mut self.inner).poll_write_vectored(cx, bufs);
        self.timed(cx, polled)
    }

    fn is_write_vectored(&self) -> bool {
        self.inner.is_write_vectored()
    }

    fn poll_flush(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<std::io::Result<()>> {
        let polled = Pin::new(&mut self.inner).poll_flush(cx);
        if matches!(polled, Poll::Ready(Ok(()))) {
            self.watch.flushed();
        }
        self.timed(cx, polled)
    }

    fn poll_shutdown(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<std::io::Result<()>> {
        let polled = Pin::new(&mut self.inner).poll_shutdown(cx);
        self.timed(cx, polled)
    }
}

#[cfg(test)]
#[path = "limits_tests.rs"]
mod tests;
