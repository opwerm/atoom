//! The settings, and what the observer counts. What is sent over the network is in `tests/`.

use std::collections::HashMap;

use atoom_socket::observe::{Observer as _, Op, Outcome, Side, classify};
use connectrpc::ErrorCode;

use super::*;
use settings::{Settings, TIMEOUT};

fn getenv<'a>(pairs: &'a [(&'a str, &'a str)]) -> impl Fn(&str) -> Option<String> + 'a {
    let map: HashMap<&str, &str> = pairs.iter().copied().collect();
    move |name| map.get(name).map(|v| (*v).to_owned())
}

fn read(pairs: &[(&str, &str)]) -> Result<Settings, Error> {
    settings::read(&getenv(pairs), false)
}

fn endpoints(s: &Settings) -> [Option<String>; 3] {
    [&s.logs, &s.metrics, &s.traces].map(|t| t.as_ref().map(|t| t.endpoint.to_string()))
}

const BASE: &str = "OTEL_EXPORTER_OTLP_ENDPOINT";

/// Variables, and the addresses of logs, metrics and traces they make.
type Case<'a> = (&'a [(&'a str, &'a str)], [Option<String>; 3]);

#[test]
fn what_is_sent_and_where() {
    let none = [None, None, None];
    let lo = |p: &str| Some(format!("http://127.0.0.1:4318/v1/{p}"));
    let at = (BASE, "http://127.0.0.1:4318");
    let cases: &[Case<'_>] = &[
        (&[], none.clone()),
        (&[(BASE, "")], none.clone()),
        (
            &[
                ("OTEL_TRACES_EXPORTER", "otlp"),
                ("OTEL_LOGS_EXPORTER", "otlp"),
            ],
            none.clone(),
        ),
        (&[at], [lo("logs"), lo("metrics"), None]),
        (
            &[at, ("OTEL_TRACES_EXPORTER", "OTLP")],
            [lo("logs"), lo("metrics"), lo("traces")],
        ),
        (
            &[
                at,
                ("OTEL_LOGS_EXPORTER", "none"),
                ("OTEL_METRICS_EXPORTER", "none"),
            ],
            none.clone(),
        ),
        (&[at, ("OTEL_SDK_DISABLED", "TRUE")], none.clone()),
        (
            &[(
                "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT",
                "http://localhost:9/own",
            )],
            [None, Some("http://localhost:9/own".to_owned()), None],
        ),
        (
            &[
                (BASE, "https://collector.example/base/"),
                ("OTEL_LOGS_EXPORTER", "none"),
            ],
            [
                None,
                Some("https://collector.example/base/v1/metrics".to_owned()),
                None,
            ],
        ),
    ];
    for (pairs, want) in cases {
        let got = read(pairs).expect("settings");
        assert_eq!(&endpoints(&got), want, "{pairs:?}");
    }
    let s = read(&[at, ("OTEL_EXPORTER_OTLP_TIMEOUT", "250")]).unwrap();
    assert_eq!(
        s.logs.unwrap().timeout,
        std::time::Duration::from_millis(250)
    );
    assert_eq!(read(&[at]).unwrap().logs.unwrap().timeout, TIMEOUT);
}

#[test]
fn a_wrong_setting_names_the_variable_and_never_its_value() {
    let at = (BASE, "http://127.0.0.1:4318");
    let secret = "s3cr3t";
    let cases: &[(&[(&str, &str)], &str)] = &[
        (&[(BASE, "s3cr3t:4318")], BASE),
        (&[(BASE, "grpc://s3cr3t")], BASE),
        (&[(BASE, "http://u:s3cr3t@127.0.0.1")], BASE),
        (&[(BASE, "https://host/?k=s3cr3t")], BASE),
        (&[(BASE, "https://")], BASE),
        (&[(BASE, "http://s3cr3t.example")], BASE),
        (&[(BASE, "http://10.0.0.1")], BASE),
        (&[("OTEL_LOGS_EXPORTER", "s3cr3t")], "OTEL_LOGS_EXPORTER"),
        (
            &[at, ("OTEL_TRACES_EXPORTER", "console")],
            "OTEL_TRACES_EXPORTER",
        ),
        (
            &[at, ("OTEL_EXPORTER_OTLP_PROTOCOL", "grpc")],
            "OTEL_EXPORTER_OTLP_PROTOCOL",
        ),
        (
            &[at, ("OTEL_EXPORTER_OTLP_LOGS_PROTOCOL", "s3cr3t")],
            "OTEL_EXPORTER_OTLP_LOGS_PROTOCOL",
        ),
        (
            &[at, ("OTEL_EXPORTER_OTLP_TIMEOUT", "s3cr3t")],
            "OTEL_EXPORTER_OTLP_TIMEOUT",
        ),
        (
            &[at, ("OTEL_EXPORTER_OTLP_CERTIFICATE", "/s3cr3t")],
            "OTEL_EXPORTER_OTLP_CERTIFICATE",
        ),
        (
            &[
                (BASE, "https://h"),
                ("OTEL_EXPORTER_OTLP_CLIENT_KEY", "/s3cr3t"),
            ],
            "OTEL_EXPORTER_OTLP_CLIENT_KEY",
        ),
    ];
    for (pairs, variable) in cases {
        let e = read(pairs).expect_err("an error").to_string();
        assert!(e.contains(variable), "{pairs:?}: {e}");
        assert!(!e.contains(secret), "{pairs:?}: {e}");
    }
    // The main's leave lets plain http go further.
    let far = [(BASE, "http://collector.example:4318")];
    assert!(settings::read(&getenv(&far), true).is_ok());
}

#[test]
fn a_certificate_that_cannot_be_used_stops_the_start() {
    let dir = tempfile::tempdir().unwrap();
    let empty = dir.path().join("s3cr3t.pem");
    std::fs::write(&empty, "nothing").unwrap();
    for file in [empty.to_str().unwrap(), "/nowhere/s3cr3t"] {
        let pairs = [
            (BASE, "https://127.0.0.1:1"),
            ("OTEL_EXPORTER_OTLP_CERTIFICATE", file),
        ];
        let e = start_with(&Options::new("test"), &getenv(&pairs))
            .expect_err("an error")
            .to_string();
        assert!(e.contains("OTEL_EXPORTER_OTLP_CERTIFICATE"), "{e}");
        assert!(!e.contains("s3cr3t"), "{e}");
    }
}

#[test]
fn with_no_address_there_is_nothing() {
    for pairs in [
        &[][..],
        &[
            ("OTEL_SDK_DISABLED", "true"),
            (BASE, "http://127.0.0.1:4318"),
        ],
    ] {
        let t = start_with(&Options::new("test"), &getenv(pairs)).unwrap();
        assert!(t.runtime.is_none(), "{pairs:?}");
        assert!(t.log_layer().is_none() && t.adapter.is_none() && t.metrics_text().is_none());
        t.shutdown(Some(std::time::Duration::from_secs(1)));
    }
    assert!(start_with(&Options::new(""), &getenv(&[])).is_err());
}

fn options(ports: Ports) -> Options {
    let mut options = Options::new("test");
    options.prometheus = true;
    options.ports = Some(ports);
    options
}

fn op(side: Side, procedure: &str) -> Op<'_> {
    Op {
        side,
        procedure,
        stream: false,
    }
}

/// A call told to the adapter of `t` alone, not through the hook of the process, which the tests share.
fn call(t: &Telemetry, side: Side, procedure: &str, outcome: Outcome) {
    let adapter = t.adapter.as_ref().expect("an observer");
    let mut call = adapter.start(&op(side, procedure)).expect("followed");
    call.within(&mut || {});
    call.end(outcome);
}

/// The lines of the metrics text that hold `part`.
fn lines<'a>(text: &'a str, part: &str) -> Vec<&'a str> {
    text.lines()
        .filter(|l| !l.starts_with('#') && l.contains(part))
        .collect()
}

/// The line of `name` whose labels hold all of `labels`, and its value.
fn value(text: &str, name: &str, labels: &[&str]) -> String {
    let found: Vec<&str> = lines(text, name)
        .into_iter()
        .filter(|l| l.starts_with(&format!("{name}{{")) && labels.iter().all(|x| l.contains(x)))
        .collect();
    assert_eq!(found.len(), 1, "{name} {labels:?}: {found:?}\n{text}");
    found[0].rsplit(' ').next().unwrap_or_default().to_owned()
}

const STORE: &str = "atoom.store.v1alpha1.ItemService/Get";
const EMBED: &str = "atoom.embed.v1alpha1.EmbedService/Embed";
const KEY: &str = "atoom.key.v1alpha1.KeyStoreService/Sign";
const PIN: &str = "atoom.key.pinrelease.v1alpha1.PinReleaseService/Begin";

#[test]
fn the_names_and_attributes_are_those_of_the_go_module() {
    let t = start_with(&options(Ports::default()), &getenv(&[])).unwrap();
    let seal = "atoom.seal.v1alpha1.SealService/Open";
    let token = "atoom.token.v1alpha1.TokenService/Sign";
    for procedure in [STORE, EMBED, KEY, seal, token, PIN] {
        call(&t, Side::Server, procedure, Outcome::default());
    }
    call(
        &t,
        Side::Server,
        STORE,
        classify(Some(ErrorCode::NotFound), "absent"),
    );
    call(
        &t,
        Side::Client,
        PIN,
        classify(Some(ErrorCode::PermissionDenied), "pin"),
    );
    call(&t, Side::Server, "evil.Service/Made", Outcome::default());
    let text = t.metrics_text().expect("a registry");

    // One family for both bounds, each procedure in its own.
    let count = "rpc_server_call_duration_seconds_bucket";
    let method = |p: &str| format!("rpc_method=\"{p}\"");
    let ok = "atoom_outcome=\"ok\"";
    for (procedure, le) in [(STORE, "0.001"), (EMBED, "900")] {
        let labels = [&*method(procedure), ok, &format!("le=\"{le}\"")];
        assert!(!value(&text, count, &labels).is_empty());
    }
    assert!(
        !lines(&text, &method(STORE))
            .iter()
            .any(|l| l.contains("le=\"900\"")),
        "{text}"
    );
    assert_eq!(
        text.matches("# TYPE rpc_server_call_duration_seconds ")
            .count(),
        1,
        "{text}"
    );
    assert!(text.contains("rpc_system_name=\"connectrpc\""), "{text}");

    let errors = [
        &*method(STORE),
        "atoom_side=\"server\"",
        "error_type=\"absent\"",
    ];
    assert_eq!(value(&text, "atoom_rpc_errors_total", &errors), "1");
    let active = [&*method(STORE), "atoom_side=\"server\""];
    assert_eq!(value(&text, "atoom_rpc_active", &active), "0");

    // The ports of keys: counters, and no sum.
    for procedure in [KEY, seal, token] {
        let of = lines(&text, procedure);
        assert!(!of.iter().any(|l| l.contains("_sum")), "{of:?}");
        let labels = [&*method(procedure), ok, "atoom_side=\"server\""];
        assert_eq!(value(&text, "atoom_rpc_duration_count_total", &labels), "1");
        let labels = [labels[0], labels[1], labels[2], "le=\"+Inf\""];
        assert_eq!(
            value(&text, "atoom_rpc_duration_buckets_total", &labels),
            "1"
        );
    }
    // The PIN release: a count by outcome and nothing else.
    for outcome in ["ok", "refused"] {
        let labels = [&*format!("atoom_outcome=\"{outcome}\"")];
        assert_eq!(value(&text, "atoom_pinrelease_calls_total", &labels), "1");
    }
    assert!(!text.contains("pinrelease.v1alpha1"), "{text}");
    for line in lines(&text, "atoom_pinrelease_calls_total") {
        assert!(!line.contains("rpc_") && !line.contains("side"), "{line}");
    }
    // A procedure that no one named.
    assert!(!text.contains("evil"), "{text}");
    assert!(!lines(&text, "rpc_method=\"other\"").is_empty(), "{text}");
    assert!(
        !text.contains("otel_scope") && !text.contains("target_info"),
        "{text}"
    );
    t.shutdown(Some(std::time::Duration::from_secs(1)));
}

#[test]
fn the_counters_of_the_named_procedures_start_at_0() {
    let ports = Ports {
        serves: vec![
            "atoom.blob.v1alpha1.BlobService".to_owned(),
            "/host.v1.EmbedService/Embed".to_owned(),
            KEY.to_owned(),
        ],
        calls: vec![STORE.to_owned(), PIN.to_owned()],
        trust_traceparent: false,
    };
    let t = start_with(&options(ports), &getenv(&[])).unwrap();
    let text = t.metrics_text().expect("a registry");
    for (procedure, side) in [
        ("atoom.blob.v1alpha1.BlobService/Create", "server"),
        ("host.v1.EmbedService/Embed", "server"),
        (STORE, "client"),
    ] {
        let method = format!("rpc_method=\"{procedure}\"");
        let side = format!("atoom_side=\"{side}\"");
        let labels = [&*method, &side, "error_type=\"internal\""];
        assert_eq!(value(&text, "atoom_rpc_errors_total", &labels), "0");
        assert_eq!(value(&text, "atoom_rpc_active", &[&method, &side]), "0");
    }
    let method = format!("rpc_method=\"{KEY}\"");
    let labels = [&*method, "atoom_outcome=\"not_found\"", "le=\"0.001\""];
    assert_eq!(
        value(&text, "atoom_rpc_duration_buckets_total", &labels),
        "0"
    );
    let labels = ["atoom_outcome=\"refused\""];
    assert_eq!(value(&text, "atoom_pinrelease_calls_total", &labels), "0");
    // A host's own procedure that was named is its own word.
    call(
        &t,
        Side::Server,
        "host.v1.EmbedService/Embed",
        Outcome::default(),
    );
    let text = t.metrics_text().expect("a registry");
    assert!(!text.contains("rpc_method=\"other\""), "{text}");
    t.shutdown(Some(std::time::Duration::from_secs(1)));
}

#[test]
fn ports_are_checked() {
    let named = |serves: Vec<String>| {
        start_with(
            &options(Ports {
                serves,
                ..Ports::default()
            }),
            &getenv(&[]),
        )
    };
    let e = named(vec!["host.v1.EmbedService".to_owned()]).expect_err("not atoom's");
    assert!(e.to_string().contains("not atoom's"), "{e}");
    let many = (0..257).map(|i| format!("host.v1.S/M{i}")).collect();
    assert!(named(many).is_err());
}

#[test]
fn traces_carry_the_callers_trace_only_when_trusted() {
    const THEIRS: &str = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01";
    let pairs = [
        (BASE, "http://127.0.0.1:1"),
        ("OTEL_TRACES_EXPORTER", "otlp"),
        ("OTEL_LOGS_EXPORTER", "none"),
        ("OTEL_METRICS_EXPORTER", "none"),
    ];
    for trust in [false, true] {
        let ports = Ports {
            trust_traceparent: trust,
            ..Ports::default()
        };
        let mut options = Options::new("test");
        options.ports = Some(ports);
        let t = start_with(&options, &getenv(&pairs)).unwrap();
        let adapter = t.adapter.clone().expect("an observer");
        let propagator = adapter.propagator().expect("traces are on");
        // A server's call, and the calls its handler makes.
        let mut server = None;
        propagator.incoming(THEIRS, &mut || {
            server = adapter.start(&op(Side::Server, STORE));
        });
        let mut server = server.expect("followed");
        let (mut of_client, mut of_key) = (None, None);
        server.within(&mut || {
            of_client = adapter
                .start(&op(Side::Client, STORE))
                .expect("followed")
                .traceparent();
            // A port of keys has no span, and sends none, not that of the call above it either.
            of_key = adapter
                .start(&op(Side::Client, KEY))
                .expect("followed")
                .traceparent();
        });
        let sent = of_client.expect("a recorded span");
        assert_eq!(sent.contains("0af7651916cd43dd8448eb211c80319c"), trust);
        assert_eq!(of_key, None);
        t.shutdown(Some(std::time::Duration::from_secs(1)));
    }
}
