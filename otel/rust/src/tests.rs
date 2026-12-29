//! The settings, and what the observer counts. What is sent over the network is in `tests/`.

use std::collections::HashMap;

use atoom_socket::observe::{Op, Outcome, Side, classify};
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
        assert!(t.log_layer().is_none() && t.observer().is_none() && t.metrics_text().is_none());
        t.shutdown(std::time::Duration::from_secs(1));
    }
    assert!(start_with(&Options::new(""), &getenv(&[])).is_err());
}

fn call(t: &Telemetry, procedure: &str, outcome: Outcome) {
    let op = Op {
        side: Side::Server,
        procedure,
        stream: false,
    };
    let mut call = t
        .observer()
        .expect("an observer")
        .start(&op)
        .expect("followed");
    call.within(&mut || {});
    call.end(outcome);
}

/// The lines of the metrics text that hold `part`.
fn lines<'a>(text: &'a str, part: &str) -> Vec<&'a str> {
    text.lines()
        .filter(|l| !l.starts_with('#') && l.contains(part))
        .collect()
}

#[test]
fn calls_are_counted_and_those_of_keys_have_no_sum() {
    let mut options = Options::new("test");
    options.prometheus = true;
    let t = start_with(&options, &getenv(&[])).unwrap();
    let store = "atoom.store.v1alpha1.ItemService/Get";
    let key = "atoom.key.v1alpha1.KeyService/Sign";
    let seal = "atoom.seal.v1alpha1.SealService/Open";
    let token = "atoom.token.v1alpha1.TokenService/Mint";
    let pin = "atoom.key.pinrelease.v1alpha1.PinReleaseService/Release";
    for procedure in [store, key, seal, token, pin] {
        call(&t, procedure, Outcome::default());
    }
    call(&t, store, classify(Some(ErrorCode::NotFound), "absent"));
    call(&t, pin, classify(Some(ErrorCode::PermissionDenied), ""));
    let text = t.metrics_text().expect("a registry");

    let sums = lines(&text, "rpc_server_call_duration_seconds_sum");
    assert!(
        !sums.is_empty() && sums.iter().all(|l| l.contains(store)),
        "{text}"
    );
    for bound in ["0.001", "0.0025", "5", "+Inf"] {
        let le = format!("le=\"{bound}\"");
        assert!(
            lines(&text, "atoom_rpc_server_call_duration_bucket")
                .iter()
                .any(|l| l.contains(&le) && l.contains(key)),
            "{bound}: {text}"
        );
    }
    for procedure in [key, seal, token] {
        let of = lines(&text, procedure);
        assert!(!of.iter().any(|l| l.contains("_sum")), "{of:?}");
    }
    // The PIN release: no duration at all.
    let of = lines(&text, pin);
    assert!(
        of.iter().all(|l| l.starts_with("atoom_rpc_server_calls")
            || l.starts_with("atoom_rpc_server_call_errors")),
        "{of:?}"
    );
    assert!(
        lines(&text, "atoom_rpc_server_call_errors")
            .iter()
            .any(|l| l.contains("error_type=\"absent\"")),
        "{text}"
    );
    assert!(
        lines(&text, "atoom_rpc_server_call_errors")
            .iter()
            .any(|l| l.contains("error_type=\"permission_denied\"")),
        "{text}"
    );
    // The ladder, and nothing of the library's scope.
    assert!(text.contains("le=\"0.0025\""), "{text}");
    assert!(
        !text.contains("otel_scope") && !text.contains("target_info"),
        "{text}"
    );
    t.shutdown(std::time::Duration::from_secs(1));
}
