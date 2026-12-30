//! The hook of telemetry (`observe`) through real calls. Its own test binary: the observer is one for the process, so no other test
//! may make calls beside these, and these run one at a time.

use std::path::Path;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Mutex, PoisonError};
use std::time::{Duration, Instant};

use atoom_common::atoom::common::v1alpha1::{Refusal, RefusalView};
use atoom_common::refusal;
use atoom_socket::observe::{self, Observer, Ongoing, Op, Outcome, Side};
use atoom_socket::{Allow, Client, ServerConfig, dial, in_process, serve};
use connectrpc::client::{
    CallOptions, call_client_stream, call_server_stream, call_unary, stream_iter,
};
use connectrpc::{
    ConnectError, ErrorCode, Protocol, RequestContext, Response, Router, ServiceStream, Spec,
    StreamType, client_streaming_handler_fn, handler_fn, streaming_handler_fn,
};
use futures::StreamExt as _;

const SERVICE: &str = "atoom.test.v1.Observed";
const ANSWER: Spec = Spec::client("/atoom.test.v1.Observed/Answer", StreamType::Unary);
const RELAY: Spec = Spec::client("/atoom.test.v1.Observed/Relay", StreamType::Unary);
const SLOW: Spec = Spec::client("/atoom.test.v1.Observed/Slow", StreamType::Unary);
const PANIC: Spec = Spec::client("/atoom.test.v1.Observed/Panic", StreamType::Unary);
const LIST: Spec = Spec::client("/atoom.test.v1.Observed/List", StreamType::ServerStream);
const GATHER: Spec = Spec::client("/atoom.test.v1.Observed/Gather", StreamType::ClientStream);

/// What the observer was told: side, procedure, stream, and the outcome once the call ended.
type Told = (Side, String, bool, Option<Outcome>);

#[derive(Default)]
struct Recorder {
    calls: Arc<Mutex<Vec<Told>>>,
    /// The polls of a server's work that ran within its call.
    within: Arc<AtomicUsize>,
}

struct Followed {
    calls: Arc<Mutex<Vec<Told>>>,
    within: Arc<AtomicUsize>,
    at: usize,
}

fn lock<T>(m: &Mutex<T>) -> std::sync::MutexGuard<'_, T> {
    m.lock().unwrap_or_else(PoisonError::into_inner)
}

impl Observer for Recorder {
    fn start(&self, op: &Op<'_>) -> Option<Box<dyn Ongoing>> {
        let mut calls = lock(&self.calls);
        calls.push((op.side, op.procedure.to_owned(), op.stream, None));
        Some(Box::new(Followed {
            calls: self.calls.clone(),
            within: self.within.clone(),
            at: calls.len() - 1,
        }))
    }
}

impl Ongoing for Followed {
    fn within(&mut self, f: &mut dyn FnMut()) {
        self.within.fetch_add(1, Ordering::SeqCst);
        f();
    }

    fn end(self: Box<Self>, outcome: Outcome) {
        let mut calls = lock(&self.calls);
        assert!(calls[self.at].3.is_none(), "ended twice");
        calls[self.at].3 = Some(outcome);
    }
}

impl Recorder {
    /// Waits until `n` calls have ended, and takes them: the server's first, then the client's.
    async fn take(&self, n: usize) -> Vec<Told> {
        let until = Instant::now() + Duration::from_secs(5);
        loop {
            {
                let mut calls = lock(&self.calls);
                if calls.len() >= n && calls.iter().all(|c| c.3.is_some()) || Instant::now() > until
                {
                    // A call that still runs keeps its place in the list, so the list is taken only when all have ended.
                    let mut told = std::mem::take(&mut *calls);
                    assert_eq!(told.len(), n, "{told:?}");
                    told.sort_by_key(|c| (c.0 == Side::Client, c.1.clone()));
                    return told;
                }
            }
            tokio::time::sleep(Duration::from_millis(5)).await;
        }
    }
}

/// One test at a time, with a recorder connected.
struct Connected {
    recorder: Arc<Recorder>,
    previous: Option<observe::Previous>,
    _turn: tokio::sync::MutexGuard<'static, ()>,
}

static TURN: tokio::sync::Mutex<()> = tokio::sync::Mutex::const_new(());

async fn connected() -> Connected {
    let turn = TURN.lock().await;
    let recorder = Arc::new(Recorder::default());
    let previous = Some(observe::set(Some(recorder.clone()), None));
    Connected {
        recorder,
        previous,
        _turn: turn,
    }
}

impl Drop for Connected {
    fn drop(&mut self) {
        if let Some(p) = self.previous.take() {
            p.restore();
        }
    }
}

/// An error with the code word in `reason` of the request and the reason word in `field_path`; no code is success.
fn answer(r: &Refusal) -> Result<Refusal, ConnectError> {
    if r.reason.is_empty() {
        return Ok(Refusal::default());
    }
    let code: ErrorCode = r.reason.parse().expect("a code");
    Err(if r.field_path.is_empty() {
        ConnectError::new(code, "a text that no observer gets")
    } else {
        refusal::new(code, &r.field_path, "a.path")
    })
}

fn asks(code: &str, reason: &str) -> Refusal {
    Refusal {
        reason: code.to_owned(),
        field_path: reason.to_owned(),
        ..Refusal::default()
    }
}

/// `Answer` answers as asked; `Relay` calls `Answer` of `next`; `Slow` waits two seconds; `Panic` panics; `List` gives two messages
/// and then answers as asked; `Gather` reads its messages and answers.
fn router(next: Option<Client>) -> Router {
    Router::new()
        .route(
            SERVICE,
            "Answer",
            handler_fn(|_ctx: RequestContext, r: Refusal| async move { Response::ok(answer(&r)?) }),
        )
        .route(
            SERVICE,
            "Relay",
            handler_fn(move |_ctx: RequestContext, r: Refusal| {
                let next = next.clone().expect("a next server");
                async move { Response::ok(call(&next, ANSWER, r, CallOptions::default()).await?) }
            }),
        )
        .route(
            SERVICE,
            "Slow",
            handler_fn(|_ctx: RequestContext, _r: Refusal| async move {
                tokio::time::sleep(Duration::from_secs(2)).await;
                Response::ok(Refusal::default())
            }),
        )
        .route(
            SERVICE,
            "Panic",
            handler_fn(|_ctx: RequestContext, r: Refusal| async move {
                assert!(r.reason == "no", "the handler panics");
                Response::ok(Refusal::default())
            }),
        )
        .route_server_stream(
            SERVICE,
            "List",
            streaming_handler_fn(|_ctx: RequestContext, r: Refusal| async move {
                let last = answer(&r).err();
                let messages = [Ok(Refusal::default()), Ok(Refusal::default())]
                    .into_iter()
                    .chain(last.map(Err));
                let s: ServiceStream<Refusal> = Box::pin(futures::stream::iter(messages));
                Response::ok(s)
            }),
        )
        .route_client_stream(
            SERVICE,
            "Gather",
            client_streaming_handler_fn(
                |_ctx: RequestContext, mut s: ServiceStream<Refusal>| async move {
                    while s.next().await.is_some() {}
                    Response::ok(Refusal::default())
                },
            ),
        )
        .with_spec(Spec::server(
            "/atoom.test.v1.Observed/Gather",
            StreamType::ClientStream,
        ))
}

async fn call(c: &Client, spec: Spec, r: Refusal, o: CallOptions) -> Result<Refusal, ConnectError> {
    call_unary::<_, Refusal, RefusalView>(&c.transport(), &c.config(), spec, r, o)
        .await
        .map(|r| r.into_view().to_owned_message())
}

struct Server {
    client: Client,
    stop: tokio::sync::oneshot::Sender<()>,
    task: tokio::task::JoinHandle<anyhow::Result<()>>,
    _dir: tempfile::TempDir,
}

async fn up(router: Router, allow: Allow) -> Server {
    let dir = tempfile::tempdir().expect("a directory");
    let socket = dir.path().join("s");
    let (stop, stopped) = tokio::sync::oneshot::channel::<()>();
    let cfg = ServerConfig::new(&socket).with_allow(allow);
    let task = tokio::spawn(serve(cfg, router, async {
        let _ = stopped.await;
    }));
    while !socket.exists() {
        tokio::time::sleep(Duration::from_millis(2)).await;
    }
    Server {
        client: dial(&socket),
        stop,
        task,
        _dir: dir,
    }
}

impl Server {
    async fn down(self) {
        drop(self.client);
        let _ = self.stop.send(());
        self.task.await.expect("the server").expect("it served");
    }
}

fn ok() -> Outcome {
    Outcome::default()
}

fn coded(code: ErrorCode, reason: &str) -> Outcome {
    observe::classify(Some(code), reason)
}

fn both(procedure: &str, stream: bool, o: Outcome) -> Vec<Told> {
    [Side::Server, Side::Client]
        .map(|side| (side, procedure.to_owned(), stream, Some(o)))
        .to_vec()
}

#[derive(serde::Deserialize)]
struct Words {
    cases: Vec<Case>,
}

#[derive(serde::Deserialize)]
struct Case {
    code: String,
    reason: String,
    result: String,
    word: String,
}

/// Every case of the table, through both sides of a call over a socket and over each protocol a client may speak.
#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn every_case_of_the_table_is_told_on_both_sides() {
    let c = connected().await;
    let words: Words =
        serde_json::from_str(include_str!("../../common/testdata/observe.json")).expect("table");
    let s = up(router(None), Allow::SameUid).await;
    for protocol in [Protocol::Connect, Protocol::Grpc, Protocol::GrpcWeb] {
        for case in &words.cases {
            // With no code there is no error to carry a reason: the request asks for success.
            let config = s.client.config().with_protocol(protocol);
            let _ = call_unary::<_, Refusal, RefusalView>(
                &s.client.transport(),
                &config,
                ANSWER,
                asks(&case.code, &case.reason),
                CallOptions::default(),
            )
            .await;
            let told = c.recorder.take(2).await;
            for (side, procedure, stream, outcome) in told {
                let o = outcome.expect("ended");
                assert_eq!(
                    (procedure.as_str(), stream),
                    ("atoom.test.v1.Observed/Answer", false)
                );
                assert_eq!(
                    (o.result.as_str(), o.code, o.reason),
                    (case.result.as_str(), case.code.as_str(), case.word.as_str()),
                    "{protocol:?} {side:?} {} {}",
                    case.code,
                    case.reason
                );
            }
        }
    }
    s.down().await;
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_driver_in_the_process_is_counted_once_and_a_handler_calls_within() {
    let c = connected().await;
    let next = up(router(None), Allow::SameUid).await;
    let inside = in_process(router(Some(next.client.clone())));
    call(
        &inside,
        RELAY,
        asks("not_found", "absent"),
        CallOptions::default(),
    )
    .await
    .expect_err("not found");
    let told = c.recorder.take(3).await;
    let o = coded(ErrorCode::NotFound, "absent");
    assert_eq!(
        told,
        [
            (
                Side::Server,
                "atoom.test.v1.Observed/Answer".to_owned(),
                false,
                Some(o)
            ),
            (
                Side::Client,
                "atoom.test.v1.Observed/Answer".to_owned(),
                false,
                Some(o)
            ),
            (
                Side::Client,
                "atoom.test.v1.Observed/Relay".to_owned(),
                false,
                Some(o)
            ),
        ]
    );
    assert!(c.recorder.within.load(Ordering::SeqCst) > 0, "within");
    drop(inside);
    next.down().await;
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn streams_end_with_their_last_message() {
    let c = connected().await;
    let s = up(router(None), Allow::SameUid).await;
    for protocol in [Protocol::Connect, Protocol::Grpc, Protocol::GrpcWeb] {
        let stream = protocol == Protocol::Connect;
        let config = s.client.config().with_protocol(protocol);
        for (asked, want) in [
            (asks("", ""), ok()),
            (
                asks("aborted", "version"),
                coded(ErrorCode::Aborted, "version"),
            ),
        ] {
            let mut list = call_server_stream::<_, Refusal, RefusalView>(
                &s.client.transport(),
                &config,
                LIST,
                asked,
                CallOptions::default(),
            )
            .await
            .expect("a stream");
            let mut n = 0;
            while let Ok(Some(_)) = list.message::<Refusal>().await {
                n += 1;
            }
            assert_eq!(n, 2);
            drop(list);
            let mut expected = both("atoom.test.v1.Observed/List", true, want);
            // A client of gRPC cannot tell a stream from a unary call.
            expected[1].2 = stream;
            assert_eq!(c.recorder.take(2).await, expected, "{protocol:?}");
        }
    }
    // A stream that its caller drops unread is closed, and that is no failure.
    let list = call_server_stream::<_, Refusal, RefusalView>(
        &s.client.transport(),
        &s.client.config(),
        LIST,
        asks("", ""),
        CallOptions::default(),
    )
    .await
    .expect("a stream");
    drop(list);
    let told = c.recorder.take(2).await;
    assert_eq!(told[1].3, Some(ok()), "{told:?}");

    call_client_stream::<_, Refusal, RefusalView>(
        &s.client.transport(),
        &s.client.config(),
        GATHER,
        stream_iter(vec![Refusal::default(), Refusal::default()]),
        CallOptions::default(),
    )
    .await
    .expect("gathered");
    assert_eq!(
        c.recorder.take(2).await,
        both("atoom.test.v1.Observed/Gather", true, ok())
    );
    s.down().await;
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_call_that_does_not_run_to_its_end_is_told_too() {
    let c = connected().await;
    let s = up(router(None), Allow::SameUid).await;

    // The deadline, on both sides.
    let short = CallOptions::default().with_timeout(Duration::from_millis(100));
    call(&s.client, SLOW, Refusal::default(), short)
        .await
        .expect_err("too slow");
    let told = c.recorder.take(2).await;
    let mut expected = both(
        "atoom.test.v1.Observed/Slow",
        false,
        coded(ErrorCode::DeadlineExceeded, ""),
    );
    // The client's clock starts first. When its hang-up reaches the server before the server's own deadline has passed, the server says
    // `canceled`, which is as right.
    if told[0].3 == Some(coded(ErrorCode::Canceled, "")) {
        expected[0].3 = Some(coded(ErrorCode::Canceled, ""));
    }
    assert_eq!(told, expected);

    // A caller that gives up.
    let gave_up = tokio::time::timeout(
        Duration::from_millis(100),
        call(&s.client, SLOW, Refusal::default(), CallOptions::default()),
    )
    .await;
    assert!(gave_up.is_err());
    // The server learns of it when the connection says so.
    let client = c.recorder.take(2).await.pop().expect("the client's");
    assert_eq!(client.3, Some(coded(ErrorCode::Canceled, "")));

    // A handler that panics.
    call(&s.client, PANIC, Refusal::default(), CallOptions::default())
        .await
        .expect_err("a panic");
    let told = c.recorder.take(2).await;
    assert_eq!(told[0].3, Some(coded(ErrorCode::Internal, "")), "{told:?}");
    s.down().await;

    // No server at all.
    let nobody = dial(Path::new("/nonexistent/atoom.sock"));
    call(&nobody, ANSWER, Refusal::default(), CallOptions::default())
        .await
        .expect_err("nobody there");
    let told = c.recorder.take(1).await;
    assert_eq!(
        told[0].3,
        Some(coded(ErrorCode::Unavailable, "")),
        "{told:?}"
    );
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_call_the_guard_refuses_is_not_seen_by_the_server() {
    let c = connected().await;
    let s = up(router(None), Allow::check(|_, _| Err("caller"))).await;
    call(
        &s.client,
        ANSWER,
        Refusal::default(),
        CallOptions::default(),
    )
    .await
    .expect_err("refused");
    let told = c.recorder.take(1).await;
    assert_eq!(
        (told[0].0, told[0].3),
        (
            Side::Client,
            Some(coded(ErrorCode::PermissionDenied, "caller"))
        )
    );
    s.down().await;
}

/// Panics where it is told to.
struct Panicking {
    at: &'static str,
    starts: Arc<AtomicUsize>,
}

struct PanickingCall(&'static str);

impl Observer for Panicking {
    fn start(&self, _: &Op<'_>) -> Option<Box<dyn Ongoing>> {
        self.starts.fetch_add(1, Ordering::SeqCst);
        assert!(self.at != "start", "the observer panics");
        Some(Box::new(PanickingCall(self.at)))
    }
}

impl Ongoing for PanickingCall {
    fn within(&mut self, f: &mut dyn FnMut()) {
        assert!(self.0 != "before", "the observer panics");
        f();
        assert!(self.0 != "after", "the observer panics");
    }

    fn end(self: Box<Self>, _: Outcome) {
        assert!(self.0 != "end", "the observer panics");
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_panicking_observer_is_switched_off_and_the_call_goes_on() {
    let _turn = TURN.lock().await;
    let s = up(router(None), Allow::SameUid).await;
    for at in ["start", "before", "after", "end"] {
        let starts = Arc::new(AtomicUsize::new(0));
        let broken = Arc::new(AtomicUsize::new(0));
        let told = broken.clone();
        let observer = Arc::new(Panicking {
            at,
            starts: starts.clone(),
        });
        let previous = observe::set(
            Some(observer),
            Some(Box::new(move || {
                told.fetch_add(1, Ordering::SeqCst);
                panic!("broken panics too");
            })),
        );
        for _ in 0..3 {
            call(
                &s.client,
                ANSWER,
                Refusal::default(),
                CallOptions::default(),
            )
            .await
            .unwrap_or_else(|e| panic!("{at}: {e}"));
        }
        assert_eq!(broken.load(Ordering::SeqCst), 1, "{at}");
        // Both sides of the first call may have started before the panic, and none after.
        assert!(starts.load(Ordering::SeqCst) <= 2, "{at}");
        previous.restore();
    }
    s.down().await;
}

thread_local! {
    /// The procedure of the call whose context this thread is in.
    static INSIDE: std::cell::RefCell<String> = const { std::cell::RefCell::new(String::new()) };
}

/// Sends the given `traceparent` with a client's calls, and keeps what servers were handed and the call each call started in.
#[derive(Default)]
struct Traced {
    sends: Option<&'static str>,
    handed: Mutex<Vec<String>>,
    under: Mutex<Vec<(Side, String, String)>>,
}

struct TracedCall {
    sends: Option<&'static str>,
    procedure: String,
}

impl Observer for Traced {
    fn start(&self, op: &Op<'_>) -> Option<Box<dyn Ongoing>> {
        let parent = INSIDE.with_borrow(Clone::clone);
        lock(&self.under).push((op.side, op.procedure.to_owned(), parent));
        Some(Box::new(TracedCall {
            sends: self.sends.filter(|_| op.side == Side::Client),
            procedure: op.procedure.to_owned(),
        }))
    }

    fn propagator(&self) -> Option<&dyn observe::Propagator> {
        Some(self)
    }
}

impl observe::Propagator for Traced {
    fn incoming(&self, traceparent: &str, f: &mut dyn FnMut()) {
        lock(&self.handed).push(traceparent.to_owned());
        f();
    }
}

impl Ongoing for TracedCall {
    fn within(&mut self, f: &mut dyn FnMut()) {
        let before = INSIDE.replace(self.procedure.clone());
        f();
        INSIDE.set(before);
    }

    fn traceparent(&self) -> Option<String> {
        self.sends.map(str::to_owned)
    }

    fn end(self: Box<Self>, _: Outcome) {}
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_propagator_gets_the_traceparent_of_the_call_and_no_other() {
    const OURS: &str = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01";
    const THEIRS: &str = "00-11111111111111111111111111111111-2222222222222222-01";
    let _turn = TURN.lock().await;
    let s = up(router(None), Allow::SameUid).await;
    let with_theirs = || CallOptions::default().with_header("traceparent", THEIRS);
    for (sends, want) in [(Some(OURS), &[OURS][..]), (None, &[])] {
        let traced = Arc::new(Traced {
            sends,
            ..Traced::default()
        });
        let previous = observe::set(Some(traced.clone()), None);
        call(&s.client, ANSWER, Refusal::default(), with_theirs())
            .await
            .expect("an answer");
        previous.restore();
        assert_eq!(*lock(&traced.handed), want, "{sends:?}");
    }
    s.down().await;
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_handler_in_the_process_runs_within_the_call_of_its_client() {
    let _turn = TURN.lock().await;
    let traced = Arc::new(Traced::default());
    let previous = observe::set(Some(traced.clone()), None);
    let inside = in_process(router(Some(in_process(router(None)))));
    call(&inside, RELAY, Refusal::default(), CallOptions::default())
        .await
        .expect("an answer");
    previous.restore();
    let under: Vec<_> = lock(&traced.under).clone();
    let relay = "atoom.test.v1.Observed/Relay";
    assert_eq!(
        under,
        [
            (Side::Client, relay.to_owned(), String::new()),
            (
                Side::Client,
                "atoom.test.v1.Observed/Answer".to_owned(),
                relay.to_owned()
            ),
        ]
    );
}
