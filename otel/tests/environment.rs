//! `start` with the real environment, so also the variables that the libraries read themselves, with the HTTP client of this crate:
//! headers, compression, intervals and the name of the service. Each case is a process of its own: this test binary again.

mod support;

use std::process::Command;
use std::time::Duration;

use atoom_otel::{Options, start};
use support::{Answer, Collector, Sent};
use tracing_subscriber::layer::SubscriberExt as _;
use tracing_subscriber::util::SubscriberInitExt as _;

const CHILD: &str = "ATOOM_OTEL_TEST_CHILD";

/// The program of a case; it does nothing in the run of the tests itself.
#[test]
fn child() {
    if std::env::var_os(CHILD).is_none() {
        return;
    }
    let mut options = Options::new("atoom-child");
    options.targets = vec![env!("CARGO_CRATE_NAME").to_owned()];
    let telemetry = start(&options).unwrap();
    tracing_subscriber::registry()
        .with(tracing_subscriber::fmt::layer().with_writer(std::io::stderr))
        .with(telemetry.log_layer())
        .init();
    // "lines:N" logs N lines and ends as a main does.
    let mode = std::env::var(CHILD).unwrap();
    if let Some(lines) = mode.strip_prefix("lines:") {
        for _ in 0..lines.parse().unwrap() {
            tracing::info!("from the child");
        }
        std::thread::sleep(Duration::from_millis(500));
        telemetry.shutdown(Some(Duration::from_secs(1)));
        return;
    }
    tracing::info!("from the child");
    telemetry
        .meter_provider()
        .map(|p| {
            use opentelemetry::metrics::MeterProvider as _;
            p.meter("test").u64_counter("test.count").build()
        })
        .expect("metrics")
        .add(1, &[]);
    // Long enough for the interval of the case, not for the library's own of a minute.
    std::thread::sleep(Duration::from_millis(500));
    // The end is not waited for: what arrived did so by the intervals.
    std::process::exit(0);
}

fn run(collector: &Collector, env: &[(&str, &str)]) -> (Vec<Sent>, String) {
    let mut command = Command::new(std::env::current_exe().unwrap());
    command.args(["--exact", "child", "--nocapture"]);
    for (name, _) in std::env::vars().filter(|(n, _)| n.starts_with("OTEL_")) {
        command.env_remove(name);
    }
    command
        .env(CHILD, "1")
        .env(
            "OTEL_EXPORTER_OTLP_ENDPOINT",
            format!("http://127.0.0.1:{}", collector.port),
        )
        .env("OTEL_BLRP_SCHEDULE_DELAY", "20")
        .env("OTEL_METRIC_EXPORT_INTERVAL", "50")
        .envs(env.iter().copied());
    let out = command.output().unwrap();
    assert!(out.status.success(), "{out:?}");
    (
        collector.sent(),
        String::from_utf8_lossy(&out.stderr).into_owned(),
    )
}

fn holds(sent: &Sent, text: &str) -> bool {
    sent.bytes.windows(text.len()).any(|w| w == text.as_bytes())
}

#[test]
fn the_variables_of_the_libraries_work_with_our_client() {
    let collector = Collector::new(Answer::Status(200));
    let (sent, _) = run(&collector, &[("OTEL_SERVICE_NAME", "renamed")]);
    for path in ["/v1/logs", "/v1/metrics"] {
        let of: Vec<&Sent> = sent.iter().filter(|s| s.path == path).collect();
        assert!(!of.is_empty(), "nothing at {path}");
        assert!(
            holds(of[0], "renamed") && !holds(of[0], "atoom-child"),
            "{path}"
        );
    }

    let collector = Collector::new(Answer::Status(200));
    let (sent, _) = run(
        &collector,
        &[
            ("OTEL_EXPORTER_OTLP_HEADERS", "x-test=abc"),
            ("OTEL_EXPORTER_OTLP_LOGS_COMPRESSION", "gzip"),
        ],
    );
    assert!(!sent.is_empty());
    for s in &sent {
        assert!(holds(s, "x-test: abc"), "{}", s.path);
        assert_eq!(holds(s, "content-encoding: gzip"), s.path == "/v1/logs");
    }
}

/// The one line of stderr that holds `message`, without colours.
fn line(stderr: &str, message: &str) -> String {
    let mut plain = String::new();
    let mut escape = false;
    for c in stderr.chars() {
        match c {
            '\u{1b}' => escape = true,
            'm' if escape => escape = false,
            c if !escape => plain.push(c),
            _ => {}
        }
    }
    let lines: Vec<&str> = plain.lines().filter(|l| l.contains(message)).collect();
    assert_eq!(lines.len(), 1, "{message}: {plain}");
    lines[0].to_owned()
}

const REQUEST: &str = "a request to the collector failed";
const LOST: &str = "log lines did not reach the collector";

#[test]
fn a_refusal_is_told_on_stderr_without_the_address() {
    let collector = Collector::new(Answer::Status(500));
    let (_, stderr) = run(&collector, &[]);
    assert!(line(&stderr, REQUEST).contains("refused"), "{stderr}");
    let lost = line(&stderr, LOST);
    assert!(
        lost.contains("refused") && lost.contains("log_lines_lost=1"),
        "{lost}"
    );
    assert!(!stderr.contains(&collector.port.to_string()), "{stderr}");
    // The collector does not get the lines about itself.
    assert!(!collector.holds(REQUEST) && !collector.holds(LOST));
}

#[test]
fn lines_that_a_silent_collector_loses_are_told_once() {
    // The request gives up after its time limit, and the library drops the batch.
    let collector = Collector::new(Answer::Silent);
    let env = [
        (CHILD, "lines:3"),
        ("OTEL_EXPORTER_OTLP_TIMEOUT", "100"),
        ("OTEL_METRICS_EXPORTER", "none"),
    ];
    let (_, stderr) = run(&collector, &env);
    let lost = line(&stderr, LOST);
    assert!(
        lost.contains("timeout") && lost.contains("log_lines_lost="),
        "{lost}"
    );

    // The end of the program comes first: what waits is told as lost.
    let collector = Collector::new(Answer::Silent);
    let env = [(CHILD, "lines:3"), ("OTEL_METRICS_EXPORTER", "none")];
    let (_, stderr) = run(&collector, &env);
    let lost = line(&stderr, LOST);
    assert!(lost.contains("log_lines_lost=3"), "{lost}");
}

#[test]
fn lines_that_a_full_queue_drops_are_counted() {
    let collector = Collector::new(Answer::Status(200));
    let env = [
        (CHILD, "lines:5000"),
        ("OTEL_BLRP_MAX_QUEUE_SIZE", "8"),
        ("OTEL_BLRP_MAX_EXPORT_BATCH_SIZE", "8"),
        ("OTEL_METRICS_EXPORTER", "none"),
    ];
    let (_, stderr) = run(&collector, &env);
    let lost = line(&stderr, LOST);
    assert!(
        lost.contains("dropped") && lost.contains("log_lines_lost="),
        "{lost}"
    );
}
