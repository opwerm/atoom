//! With no address nothing is ever sent: not to the address the libraries take when they are given none either. Its own test
//! binary: nothing else in this process may send.

use std::net::TcpListener;
use std::time::Duration;

use atoom_otel::{Options, start_with};
use tracing_subscriber::layer::SubscriberExt as _;

#[test]
fn no_address_no_connection() {
    // The address the libraries take by themselves. When something of the machine holds the port, only the state is checked.
    let listener = TcpListener::bind("127.0.0.1:4318").ok();
    if let Some(l) = &listener {
        l.set_nonblocking(true).unwrap();
    } else {
        eprintln!("127.0.0.1:4318 is in use: the connections cannot be counted");
    }
    let mut options = Options::new("atoom-nothing");
    options.prometheus = true;
    options.targets = vec![env!("CARGO_CRATE_NAME").to_owned()];
    for pairs in [
        &[][..],
        &[("OTEL_EXPORTER_OTLP_ENDPOINT", "")],
        &[
            ("OTEL_TRACES_EXPORTER", "otlp"),
            ("OTEL_LOGS_EXPORTER", "otlp"),
        ],
    ] {
        let telemetry = start_with(&options, &|name| {
            pairs
                .iter()
                .find(|(n, _)| *n == name)
                .map(|(_, v)| (*v).to_owned())
        })
        .unwrap();
        assert!(telemetry.log_layer().is_none(), "{pairs:?}");
        assert!(telemetry.tracer_provider().is_none(), "{pairs:?}");
        let subscriber = tracing_subscriber::registry().with(telemetry.log_layer());
        tracing::subscriber::with_default(subscriber, || tracing::error!("a line"));
        telemetry.shutdown(Some(Duration::from_secs(2)));
    }
    // A wrong setting starts nothing either.
    assert!(
        start_with(&options, &|name| (name == "OTEL_EXPORTER_OTLP_ENDPOINT")
            .then(|| "nowhere".to_owned()))
        .is_err()
    );
    if let Some(l) = listener {
        assert!(l.accept().is_err(), "a connection was made");
    }
}
