//! What a collector receives, and what happens when it does not take it. The first test is also the example of a main.

mod support;

use std::error::Error as StdError;
use std::sync::{Mutex, MutexGuard, PoisonError};
use std::time::{Duration, Instant};

use atoom_common::atoom::common::v1alpha1::{Refusal, RefusalView};
use atoom_common::refusal;
use atoom_otel::{Options, Ports, Telemetry, start_with};
use atoom_socket::testing::pki::{Ca, Leaf};
use connectrpc::client::{CallOptions, call_unary};
use connectrpc::{ErrorCode, RequestContext, Response, Router, Spec, StreamType, handler_fn};
use support::{Answer, Collector};
use tracing_subscriber::layer::SubscriberExt as _;

const CANARY: &str = "CANARY_7f3a";
const ANSWER: Spec = Spec::client(
    "/atoom.test.v1alpha1.WiringService/Answer",
    StreamType::Unary,
);

/// The hook of the ports is one for the process: the tests that connect it take turns.
static TURN: Mutex<()> = Mutex::new(());

fn turn() -> MutexGuard<'static, ()> {
    TURN.lock().unwrap_or_else(PoisonError::into_inner)
}

/// What a main reads its settings from: here a table, in a program the environment.
fn telemetry(pairs: Vec<(&'static str, String)>) -> Telemetry {
    let mut options = Options::new("atoom-wiring");
    options.version = "0.0.0".to_owned();
    options.targets = vec![env!("CARGO_CRATE_NAME").to_owned()];
    options.ports = Some(Ports {
        calls: vec!["atoom.test.v1alpha1.WiringService/Answer".to_owned()],
        serves: vec!["atoom.store.v1alpha1.ItemService".to_owned()],
        ..Ports::default()
    });
    start_with(&options, &|name| {
        pairs
            .iter()
            .find(|(n, _)| *n == name)
            .map(|(_, v)| v.clone())
    })
    .expect("the settings")
}

fn at(collector: &Collector) -> (&'static str, String) {
    (
        "OTEL_EXPORTER_OTLP_ENDPOINT",
        format!("http://127.0.0.1:{}", collector.port),
    )
}

#[derive(Debug)]
struct Wrapped(std::io::Error);

impl std::fmt::Display for Wrapped {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "wrapped {CANARY}: {}", self.0)
    }
}

impl StdError for Wrapped {
    fn source(&self) -> Option<&(dyn StdError + 'static)> {
        Some(&self.0)
    }
}

/// A line of the log with the canary wherever a value can be.
fn log_with_canaries() {
    let error = std::io::Error::other(CANARY);
    let wrapped = Wrapped(std::io::Error::other(CANARY));
    let span = tracing::info_span!("work", inside = CANARY, procedure = CANARY);
    let _entered = span.enter();
    tracing::warn!(
        unknown = CANARY,
        CANARY_7f3a_name = 7,
        reason = CANARY,
        procedure = CANARY,
        version = CANARY,
        hold = CANARY,
        since = CANARY,
        bytes = CANARY,
        shown = %CANARY,
        debugged = ?CANARY,
        err = %error,
        error = &error as &dyn StdError,
        cause = &wrapped as &dyn StdError,
        tries = 3,
        "the kept message"
    );
}

fn router() -> Router {
    Router::new().route(
        "atoom.test.v1alpha1.WiringService",
        "Answer",
        handler_fn(|_ctx: RequestContext, _r: Refusal| async move {
            log_with_canaries();
            Err::<Response<Refusal>, _>(refusal::new(ErrorCode::NotFound, "absent", CANARY))
        }),
    )
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
#[expect(
    clippy::await_holding_lock,
    reason = "a runtime of this test alone, and the other tests wait on their own threads"
)]
async fn what_a_main_connects_reaches_the_collector_and_no_value_does() {
    let _turn = turn();
    let collector = Collector::new(Answer::Status(200));
    let telemetry = telemetry(vec![
        at(&collector),
        ("OTEL_TRACES_EXPORTER", "otlp".into()),
    ]);
    // A main sets this subscriber for the process; its own layer for stderr stands beside this one, unchanged.
    let subscriber = tracing_subscriber::registry().with(telemetry.log_layer());
    let guard = tracing::subscriber::set_default(subscriber);

    log_with_canaries();
    let client = atoom_socket::in_process(router());
    let request = Refusal {
        reason: CANARY.to_owned(),
        ..Refusal::default()
    };
    call_unary::<_, Refusal, RefusalView>(
        &client.transport(),
        &client.config(),
        ANSWER,
        request,
        CallOptions::default(),
    )
    .await
    .expect_err("not found");
    drop(guard);
    drop(client);
    telemetry.shutdown(None);

    let mut paths: Vec<String> = collector.sent().into_iter().map(|s| s.path).collect();
    paths.sort();
    paths.dedup();
    assert_eq!(paths, ["/v1/logs", "/v1/metrics", "/v1/traces"]);
    for kept in [
        "the kept message",
        "tries",
        "error.type",
        "atoom-wiring",
        "rpc.client.call.duration",
        "atoom.test.v1alpha1.WiringService/Answer",
        "absent",
    ] {
        assert!(collector.holds(kept), "{kept} is not in what was sent");
    }
    for text in [CANARY, "wrapped", "a text that", file!()] {
        assert!(!collector.holds(text), "{text} is in what was sent");
    }
}

/// Logs and calls while the collector does not take them: the calls do not wait, and the end keeps its limit.
fn does_not_wait(endpoint: String) -> Duration {
    let telemetry = telemetry(vec![
        ("OTEL_EXPORTER_OTLP_ENDPOINT", endpoint),
        ("OTEL_TRACES_EXPORTER", "otlp".into()),
        ("OTEL_BLRP_SCHEDULE_DELAY", "10".into()),
    ]);
    let subscriber = tracing_subscriber::registry().with(telemetry.log_layer());
    let began = Instant::now();
    tracing::subscriber::with_default(subscriber, || {
        for _ in 0..5000 {
            tracing::info!(tries = 1, "a line");
            let op = atoom_socket::observe::Op {
                side: atoom_socket::observe::Side::Server,
                procedure: "atoom.store.v1alpha1.ItemService/Get",
                stream: false,
            };
            atoom_socket::observe::start(&op)
                .expect("followed")
                .end(atoom_socket::observe::Outcome::default());
        }
    });
    let calls = began.elapsed();
    assert!(calls < Duration::from_secs(2), "{calls:?}");
    let began = Instant::now();
    telemetry.shutdown(Some(Duration::from_secs(1)));
    began.elapsed()
}

#[test]
fn a_collector_that_is_away_fails_or_is_silent_holds_nothing_up() {
    let _turn = turn();
    // A port that was open a moment ago.
    let away = std::net::TcpListener::bind("127.0.0.1:0")
        .unwrap()
        .local_addr()
        .unwrap()
        .port();
    let failing = Collector::new(Answer::Status(500));
    let silent = Collector::new(Answer::Silent);
    for port in [away, failing.port, silent.port] {
        let took = does_not_wait(format!("http://127.0.0.1:{port}"));
        assert!(took < Duration::from_millis(1500), "{took:?}");
    }
    assert!(failing.connections() > 0 && silent.connections() > 0);
}

/// Metrics alone, a collector that never answers and a request that may take 10 seconds: the end takes the limit of the main,
/// also one longer than the 5 seconds that the library waits by itself; 5 seconds when the main gives none.
#[test]
fn the_end_takes_the_limit_of_the_main_and_5_seconds_without_one() {
    let _turn = turn();
    let silent = Collector::new(Answer::Silent);
    for (limit, least) in [
        (Some(Duration::from_secs(1)), Duration::from_secs(1)),
        (Some(Duration::from_secs(7)), Duration::from_secs(7)),
        (None, Duration::from_secs(5)),
    ] {
        let telemetry = telemetry(vec![at(&silent), ("OTEL_LOGS_EXPORTER", "none".into())]);
        let began = Instant::now();
        telemetry.shutdown(limit);
        let took = began.elapsed();
        assert!(
            took >= least - Duration::from_millis(100) && took < least + Duration::from_millis(500),
            "{limit:?}: {took:?}"
        );
    }
    assert!(!silent.sent().is_empty());
}

#[test]
fn a_redirect_is_not_followed() {
    let _turn = turn();
    let elsewhere = Collector::new(Answer::Status(200));
    let redirecting = Collector::new(Answer::Redirect(format!(
        "http://127.0.0.1:{}/v1/logs",
        elsewhere.port
    )));
    does_not_wait(format!("http://127.0.0.1:{}", redirecting.port));
    assert!(!redirecting.sent().is_empty());
    assert_eq!(elsewhere.connections(), 0);
}

#[test]
fn https_is_sent_with_the_certificate_of_the_variable() {
    let _turn = turn();
    let ca = Ca::new("test");
    let pair = ca.issue(&Leaf::server(&["127.0.0.1", "localhost"]));
    let collector = Collector::tls(&pair.cert_pem, &pair.key_pem);
    for (name, trusted) in [("OTEL_EXPORTER_OTLP_CERTIFICATE", true), ("unused", false)] {
        let before = collector.sent().len();
        let telemetry = telemetry(vec![
            (
                "OTEL_EXPORTER_OTLP_ENDPOINT",
                format!("https://localhost:{}", collector.port),
            ),
            (name, ca.file().display().to_string()),
        ]);
        let subscriber = tracing_subscriber::registry().with(telemetry.log_layer());
        tracing::subscriber::with_default(subscriber, || tracing::info!("over TLS"));
        telemetry.shutdown(None);
        // With the system's certificates alone, a certificate of this test is not trusted.
        assert_eq!(collector.sent().len() > before, trusted, "{name}");
    }
}
