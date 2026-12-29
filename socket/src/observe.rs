//! The hook for the telemetry of a host: every call of a port is told to one [`Observer`] of the process, with no telemetry library
//! behind it. It is the twin of the Go `common/observe`, with the same words and rules.
//!
//! A host connects its observer once, at start:
//!
//! ```
//! # use atoom_socket::observe;
//! # fn connect(o: std::sync::Arc<dyn observe::Observer>) {
//! observe::set(Some(o), Some(Box::new(|| tracing::error!("the observer panicked and is switched off"))));
//! # }
//! ```
//!
//! Calls are seen at one place on each side: the guard's last step of [`serve`](crate::serve) and [`serve_tls`](crate::serve_tls) for
//! the handler of a driver, and [`Transport`](crate::Transport) for the generated client of a host, unary and streams. A call that the
//! guard refuses is not seen by the server, one that a host's own interceptor refuses is. A procedure that no handler serves, and a
//! service that a host builds with `ConnectRpcService` itself, are not seen. Without an observer nothing happens: nothing is allocated
//! and nothing is measured.
//!
//! A driver in the process of its host ([`in_process`](crate::in_process)) is counted once, on the side of the client: its server does
//! not observe. Over a real socket both sides are seen, also in one process. The handler of such a driver runs within the call of the
//! client ([`Ongoing::within`]), so what it calls is under that call: the twin of what the Go host takes from an in-process caller.
//!
//! # Traces
//!
//! An observer that is also a [`Propagator`] carries the trace of a call in the `traceparent` header of W3C Trace Context, and only
//! that one value: `tracestate` and `baggage` are never read or written here. A server hands the value of its caller to
//! [`Propagator::incoming`], which takes it or not. A client sends what [`Ongoing::traceparent`] of its call gives, and takes off a
//! `traceparent` that the request had. Without such an observer no header is read, written or removed.
//!
//! A server's unary call ends when its handler returns, a stream of a server when the stream of its answers ends. A unary call of a
//! client ends when the body of its answer has been read, a stream of a client when the end of the stream arrives. A call that is
//! dropped before that ends too: `deadline_exceeded` when its deadline has passed, `ok` for the stream of a client that its caller
//! closed, `internal` when a panic unwinds it, else `canceled`. What a client finds wrong after the body arrived (a message it cannot
//! decode) is not seen.
//!
//! # The outcome
//!
//! [`Outcome::code`] is the word of the Connect code (`canceled`, `not_found`, ...), empty for a call that succeeded.
//! [`Outcome::reason`] is the reason of the `Refusal` detail: a word of the closed list, `other` for a word that is not in it, so that
//! a peer can never make a new word, and empty when there is none. [`Outcome::result`] follows from the two:
//!
//! - ok: no error.
//! - conflict: `already_exists`, and `aborted` (the failed version check of the store port), except `aborted` with the reason `killed`
//!   or `unfit`: there an engine or a model failed, and nothing was in the way of the call.
//! - not found: `not_found`.
//! - error: everything else.
//!
//! The words are in `common/testdata/observe.json`, which the tests hold the code to.
//!
//! # A panic
//!
//! An observer that panics is switched off for the rest of the run and the call goes on. The panic hook of the process has run by
//! then, so the text of the panic is in the log: an observer keeps values out of its panics. A program built with `panic = "abort"`
//! cannot recover.

use std::future::Future;
use std::panic::{AssertUnwindSafe, catch_unwind, resume_unwind};
use std::pin::pin;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, PoisonError, RwLock};
use std::task::Poll;
use std::time::{Duration, Instant};

use connectrpc::interceptor::{
    Next, NextStream, PayloadStream, StreamRequest, StreamResponse, UnaryRequest, UnaryResponse,
};
use connectrpc::{ConnectError, ErrorCode, RequestContext, StreamType};
use futures::Stream;
use sync_wrapper::SyncWrapper;

pub(crate) mod client;
mod reasons;

/// Which side of a call is observed.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Side {
    /// The handler of a driver.
    Server,
    /// The client of a host.
    Client,
}

impl Side {
    /// `server` or `client`.
    #[must_use]
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Server => "server",
            Self::Client => "client",
        }
    }
}

/// One call, as it starts.
#[derive(Clone, Copy, Debug)]
pub struct Op<'a> {
    /// The side that is observed.
    pub side: Side,
    /// `atoom.store.v1alpha1.ItemService/Get`, with no leading slash.
    pub procedure: &'a str,
    /// Whether the call is a stream. A client that speaks gRPC or gRPC-Web cannot tell, and says `false`.
    pub stream: bool,
}

/// How a call ended, in four words.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum CallResult {
    /// No error.
    #[default]
    Ok,
    /// Something was in the way of the call.
    Conflict,
    /// What was asked for is not there.
    NotFound,
    /// Everything else.
    Failed,
}

impl CallResult {
    /// `ok`, `conflict`, `not_found` or `error`.
    #[must_use]
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Ok => "ok",
            Self::Conflict => "conflict",
            Self::NotFound => "not_found",
            Self::Failed => "error",
        }
    }
}

/// How a call ended. The default is a call that succeeded.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct Outcome {
    /// The result.
    pub result: CallResult,
    /// The Connect code word, empty when ok.
    pub code: &'static str,
    /// A known reason word, `other` for an unknown one, empty for none.
    pub reason: &'static str,
}

/// The outcome of a call from its Connect code, `None` when it succeeded, and the reason of its `Refusal` detail as it came, empty
/// when it has none.
#[must_use]
pub fn classify(code: Option<ErrorCode>, reason: &str) -> Outcome {
    let Some(code) = code else {
        return Outcome::default();
    };
    let result = match code {
        ErrorCode::NotFound => CallResult::NotFound,
        ErrorCode::AlreadyExists => CallResult::Conflict,
        ErrorCode::Aborted if reason != "killed" && reason != "unfit" => CallResult::Conflict,
        _ => CallResult::Failed,
    };
    Outcome {
        result,
        code: code.as_str(),
        reason: word(reason),
    }
}

/// The reason as an observer gets it: a word of the list, `other` for any other, empty for none.
fn word(reason: &str) -> &'static str {
    if reason.is_empty() {
        return "";
    }
    match reasons::REASONS.binary_search(&reason) {
        Ok(i) => reasons::REASONS[i],
        Err(_) => "other",
    }
}

fn outcome_of(e: &ConnectError) -> Outcome {
    classify(
        Some(e.code),
        atoom_common::refusal::reason(e).as_deref().unwrap_or(""),
    )
}

/// What a host connects. Every method returns at once, never fails and never blocks, and is safe to call from many threads.
pub trait Observer: Send + Sync + 'static {
    /// Begins one call. `None`: this call is not observed further.
    fn start(&self, op: &Op<'_>) -> Option<Box<dyn Ongoing>>;

    /// This observer as a [`Propagator`], when it carries traces.
    fn propagator(&self) -> Option<&dyn Propagator> {
        None
    }
}

/// What an [`Observer`] may also be: the twin of the Go `observe.Propagator`. Its methods keep the rules of [`Observer`].
pub trait Propagator {
    /// Runs `f`, in which a server's call is started, in the context of the caller's `traceparent` when the program takes it, else as
    /// it is. It calls `f` once. What the call keeps of that context holds for the whole call.
    fn incoming(&self, traceparent: &str, f: &mut dyn FnMut());
}

/// The header of the trace, the one value of W3C Trace Context that is carried.
const TRACEPARENT: &str = "traceparent";

/// One call that an [`Observer`] follows.
pub trait Ongoing: Send {
    /// Runs `f`, a part of the call's own work, in the context of this call: the twin of the context that the Go hook returns. An
    /// observer with a context of its own (a trace) attaches it around `f`. It calls `f` once. A server calls this for every poll of
    /// its handler; the calls that the handler makes are started inside.
    fn within(&mut self, f: &mut dyn FnMut()) {
        f();
    }

    /// The `traceparent` that the request of a client's call sends; `None` for none, which is the answer for a call with no recorded
    /// span. Asked once, before the request is sent, and only of a [`Propagator`]'s calls.
    fn traceparent(&self) -> Option<String> {
        None
    }

    /// Ends the call. It is called at most once.
    fn end(self: Box<Self>, outcome: Outcome);
}

struct Installed {
    observer: Arc<dyn Observer>,
    broken: Option<Box<dyn Fn() + Send + Sync>>,
    /// The observer panicked.
    off: AtomicBool,
}

impl Installed {
    /// Runs `f`, a call of the observer: a panic switches the observer off and nothing of it reaches the caller.
    fn guard<T>(&self, f: impl FnOnce() -> T) -> Option<T> {
        match catch_unwind(AssertUnwindSafe(f)) {
            Ok(v) => Some(v),
            Err(_) => {
                if !self.off.swap(true, Ordering::SeqCst)
                    && let Some(broken) = &self.broken
                {
                    let _ = catch_unwind(AssertUnwindSafe(broken));
                }
                None
            }
        }
    }

    /// Runs `f` inside `wrap`, a method of the observer that calls its argument once. `f` runs once whatever the observer does, and
    /// a panic of `f` is the call's own, not the observer's.
    fn around<T>(&self, wrap: impl FnOnce(&mut dyn FnMut()), f: impl FnOnce() -> T) -> T {
        let mut f = Some(f);
        let mut out = None;
        self.guard(|| {
            wrap(&mut || {
                if let Some(f) = f.take() {
                    out = Some(catch_unwind(AssertUnwindSafe(f)));
                }
            });
        });
        match out {
            Some(Ok(v)) => v,
            Some(Err(panic)) => resume_unwind(panic),
            None => match f {
                Some(f) => f(),
                None => unreachable!("f is taken only where its result is kept"),
            },
        }
    }

    /// The observer as a [`Propagator`], when it is one.
    fn propagator(&self) -> Option<&dyn Propagator> {
        self.guard(|| self.observer.propagator()).flatten()
    }
}

/// Whether an observer is there: what a call reads when there is none.
static SET: AtomicBool = AtomicBool::new(false);
static CURRENT: RwLock<Option<Arc<Installed>>> = RwLock::new(None);

/// What was connected before a [`set`].
pub struct Previous(Option<Arc<Installed>>);

impl std::fmt::Debug for Previous {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("Previous")
    }
}

impl Previous {
    /// Puts back what was there before; it is for tests.
    pub fn restore(self) {
        swap(self.0);
    }
}

fn swap(next: Option<Arc<Installed>>) -> Option<Arc<Installed>> {
    let mut current = CURRENT.write().unwrap_or_else(PoisonError::into_inner);
    SET.store(next.is_some(), Ordering::SeqCst);
    std::mem::replace(&mut *current, next)
}

/// Connects the observer of the process, once at start; `None` connects none. An observer that panics is switched off for the rest of
/// the run, and `broken`, when given, is called once, without the value of the panic. The call that was observed goes on as if nothing
/// happened.
pub fn set(
    observer: Option<Arc<dyn Observer>>,
    broken: Option<Box<dyn Fn() + Send + Sync>>,
) -> Previous {
    Previous(swap(observer.map(|observer| {
        Arc::new(Installed {
            observer,
            broken,
            off: AtomicBool::new(false),
        })
    })))
}

fn installed() -> Option<Arc<Installed>> {
    if !SET.load(Ordering::Relaxed) {
        return None;
    }
    let current = CURRENT.read().unwrap_or_else(PoisonError::into_inner);
    current
        .as_ref()
        .filter(|i| !i.off.load(Ordering::Relaxed))
        .cloned()
}

/// A call that is observed. [`Call::end`] ends it; a call dropped before ends as the [module](self) says.
pub struct Call {
    installed: Arc<Installed>,
    /// Behind the wrapper, so that the body of a client's answer stays `Sync` and an observer need not be.
    ongoing: Option<SyncWrapper<Box<dyn Ongoing>>>,
    deadline: Option<Instant>,
    /// A drop is the caller's way to close a call that went well.
    closes: bool,
}

impl std::fmt::Debug for Call {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("Call")
            .field("deadline", &self.deadline)
            .finish_non_exhaustive()
    }
}

/// Tells the observer of a call that begins. [`serve`](crate::serve) and the client transport call it, and a host that reaches a port
/// in another way may. `None` when nothing observes the call.
#[must_use]
pub fn start(op: &Op<'_>) -> Option<Call> {
    let installed = installed()?;
    let ongoing = installed.guard(|| installed.observer.start(op)).flatten()?;
    Some(Call {
        installed,
        ongoing: Some(SyncWrapper::new(ongoing)),
        deadline: None,
        closes: false,
    })
}

impl Call {
    /// The same call with a deadline: a drop after it is `deadline_exceeded`.
    #[must_use]
    pub fn with_deadline(mut self, deadline: Option<Instant>) -> Self {
        self.deadline = deadline;
        self
    }

    /// Runs `f` in the context of the call ([`Ongoing::within`]).
    pub fn within<T>(&mut self, f: impl FnOnce() -> T) -> T {
        match self.ongoing.as_mut() {
            Some(ongoing) if !self.installed.off.load(Ordering::Relaxed) => {
                let ongoing = ongoing.get_mut();
                self.installed.around(|g| ongoing.within(g), f)
            }
            _ => f(),
        }
    }

    /// What the request of this client's call sends as `traceparent`.
    fn traceparent(&mut self) -> Option<String> {
        let ongoing = self.ongoing.as_mut()?.get_mut();
        self.installed.guard(|| ongoing.traceparent()).flatten()
    }

    /// Ends the call.
    pub fn end(mut self, outcome: Outcome) {
        self.finish(outcome);
    }

    fn finish(&mut self, outcome: Outcome) {
        if let Some(ongoing) = self.ongoing.take() {
            let off = self.installed.off.load(Ordering::Relaxed);
            self.installed.guard(move || {
                if !off {
                    ongoing.into_inner().end(outcome);
                }
            });
        }
    }

    /// Whether the deadline has passed. The timer that drops a call was set a moment before the deadline here was taken.
    fn late(&self) -> bool {
        const SLACK: Duration = Duration::from_millis(5);
        self.deadline.is_some_and(|d| Instant::now() + SLACK >= d)
    }
}

impl Drop for Call {
    fn drop(&mut self) {
        if self.ongoing.is_none() {
            return;
        }
        let outcome = if std::thread::panicking() {
            classify(Some(ErrorCode::Internal), "")
        } else if self.late() {
            classify(Some(ErrorCode::DeadlineExceeded), "")
        } else if self.closes {
            Outcome::default()
        } else {
            classify(Some(ErrorCode::Canceled), "")
        };
        self.finish(outcome);
    }
}

/// The call of a server that begins. The caller boxes the followed path, so that the future of a call without an observer is no
/// larger for it.
pub(crate) fn start_server(ctx: &RequestContext, stream: bool) -> Option<Call> {
    // The check comes first, so that nothing of the request is read without an observer.
    if !SET.load(Ordering::Relaxed) {
        return None;
    }
    let procedure = ctx.path()?.trim_start_matches('/');
    let op = Op {
        side: Side::Server,
        procedure,
        stream,
    };
    let installed = installed()?;
    let sent = ctx.headers().get(TRACEPARENT).and_then(|v| v.to_str().ok());
    let call = match (installed.propagator(), sent) {
        (Some(p), Some(v)) => installed.around(|f| p.incoming(v, f), || start(&op)),
        _ => start(&op),
    };
    call.map(|c| c.with_deadline(ctx.deadline()))
}

/// Runs a unary call of a server under the hook.
pub(crate) async fn followed_unary(
    mut call: Call,
    req: UnaryRequest,
    next: Next<'_>,
) -> Result<UnaryResponse, ConnectError> {
    let res = {
        let mut fut = pin!(call.within(|| next.run(req)));
        std::future::poll_fn(|cx| call.within(|| fut.as_mut().poll(cx))).await
    };
    call.end(match &res {
        Ok(_) => Outcome::default(),
        Err(e) => outcome_of(e),
    });
    res
}

/// Runs a streaming call of a server under the hook: it ends with the stream of its answers.
pub(crate) async fn followed_streaming(
    mut call: Call,
    req: StreamRequest,
    inbound: PayloadStream,
    next: NextStream<'_>,
) -> Result<StreamResponse, ConnectError> {
    // Of a client stream the service takes the one answer and drops the stream.
    let one = req
        .ctx
        .spec()
        .is_some_and(|s| s.stream_type == StreamType::ClientStream);
    let res = {
        let mut fut = pin!(call.within(|| next.run(req, inbound)));
        std::future::poll_fn(|cx| call.within(|| fut.as_mut().poll(cx))).await
    };
    match res {
        Ok(res) => Ok(res.map_body(|body| -> PayloadStream {
            Box::pin(Answers {
                body,
                call: Some(call),
                one,
            })
        })),
        Err(e) => {
            call.end(outcome_of(&e));
            Err(e)
        }
    }
}

/// The answers of a server's stream, which end its call.
struct Answers {
    body: PayloadStream,
    call: Option<Call>,
    one: bool,
}

impl Stream for Answers {
    type Item = <PayloadStream as Stream>::Item;

    fn poll_next(
        self: std::pin::Pin<&mut Self>,
        cx: &mut std::task::Context<'_>,
    ) -> Poll<Option<Self::Item>> {
        let this = self.get_mut();
        let Some(call) = this.call.as_mut() else {
            return this.body.as_mut().poll_next(cx);
        };
        let item = call.within(|| this.body.as_mut().poll_next(cx));
        match &item {
            Poll::Ready(None) => {
                if let Some(call) = this.call.take() {
                    call.end(Outcome::default());
                }
            }
            Poll::Ready(Some(Err(e))) => {
                if let Some(call) = this.call.take() {
                    call.end(outcome_of(e));
                }
            }
            Poll::Ready(Some(Ok(_))) => call.closes = this.one,
            Poll::Pending => {}
        }
        item
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[derive(serde::Deserialize)]
    struct Words {
        sides: Vec<String>,
        outcomes: Vec<String>,
        reasons: Vec<String>,
        cases: Vec<Case>,
    }

    #[derive(serde::Deserialize)]
    struct Case {
        code: String,
        reason: String,
        result: String,
        word: String,
    }

    #[test]
    fn the_words_are_those_of_the_table() {
        let words: Words =
            serde_json::from_str(include_str!("../../common/testdata/observe.json")).unwrap();
        assert_eq!(words.sides, [Side::Server.as_str(), Side::Client.as_str()]);
        let results = [
            CallResult::Ok,
            CallResult::Conflict,
            CallResult::NotFound,
            CallResult::Failed,
        ];
        assert_eq!(words.outcomes, results.map(CallResult::as_str));
        assert_eq!(words.reasons, reasons::REASONS);
        assert!(reasons::REASONS.is_sorted());
        for c in &words.cases {
            let code = (!c.code.is_empty()).then(|| c.code.parse().expect("a code of Connect"));
            let o = classify(code, &c.reason);
            assert_eq!(
                (o.result.as_str(), o.code, o.reason),
                (c.result.as_str(), c.code.as_str(), c.word.as_str()),
                "classify({:?}, {:?})",
                c.code,
                c.reason
            );
        }
    }
}
