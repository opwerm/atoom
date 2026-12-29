//! What a thin main does about telemetry, in one call: the flags, [`start`], the subscriber, the listener of the metrics, and the end.
//! The twin of `otel.Run` of the Go module.

use std::fmt;
use std::future::Future;
use std::process::ExitCode;
use std::sync::Arc;

use atoom_socket::metrics::MetricsArgs;
use tracing_subscriber::layer::SubscriberExt as _;
use tracing_subscriber::util::SubscriberInitExt as _;
use tracing_subscriber::{EnvFilter, Layer as _};

use crate::{Options, start};

/// The flags of a thin main about telemetry. Flatten it into a derive parser (`#[command(flatten)]`) or add it to a builder command
/// with [`clap::Args::augment_args`].
#[derive(clap::Args, Clone, Debug, Default)]
// The group has a name of its own: the parser that flattens this is often called `Args` itself.
#[group(id = "atoom_otel")]
pub struct Args {
    /// `--metrics`.
    #[command(flatten)]
    pub metrics: MetricsArgs,
    /// Send telemetry over http without TLS to a collector that is not loopback.
    #[arg(long = "otel-allow-plain-http")]
    pub allow_plain_http: bool,
}

/// Starts the telemetry of `options` with the flags `args`, sets the subscriber of the process, listens for `--metrics`, runs `serve`
/// and ends the telemetry after it, so `serve` returns when the last call has been answered. `serve` is not polled before all of
/// that is in place. The exit status is 0, 2 when a setting is wrong, and 1 when the metrics cannot be listened for (`serve` does not
/// run then) or `serve` fails.
///
/// The log stays on stderr as `tracing_subscriber::fmt` writes it, at the level of `RUST_LOG`; without it that is errors, and the
/// faults of the telemetry itself. Where logs are sent, `RUST_LOG` is their level too; without it they are sent from `INFO`, as the Go
/// module sends them.
///
/// # Panics
///
/// When a subscriber is set already: a main calls this once.
pub async fn run<E: fmt::Debug>(
    mut options: Options,
    args: &Args,
    serve: impl Future<Output = Result<(), E>>,
) -> ExitCode {
    options.allow_plain_http |= args.allow_plain_http;
    options.prometheus |= args.metrics.wanted();
    let telemetry = match start(&options) {
        Ok(t) => t,
        Err(e) => {
            eprintln!("{e}");
            return ExitCode::from(2);
        }
    };
    let level = |default: &str| {
        if std::env::var_os("RUST_LOG").is_some_and(|v| !v.is_empty()) {
            EnvFilter::from_default_env()
        } else {
            EnvFilter::new(default)
        }
    };
    tracing_subscriber::registry()
        .with(
            tracing_subscriber::fmt::layer()
                .with_writer(std::io::stderr)
                .with_filter(level("error,atoom_otel::report=warn")),
        )
        .with(telemetry.log_layer().map(|l| l.with_filter(level("info"))))
        .init();
    let page = telemetry.page();
    let listener = args
        .metrics
        .serve(Arc::new(move || page.text().unwrap_or_default()))
        .await;
    let status = match listener {
        Ok(listener) => {
            let served = serve.await;
            listener.stop().await;
            match served {
                Ok(()) => ExitCode::SUCCESS,
                Err(e) => {
                    eprintln!("Error: {e:?}");
                    ExitCode::FAILURE
                }
            }
        }
        Err(e) => {
            eprintln!("Error: {e:?}");
            ExitCode::FAILURE
        }
    };
    telemetry.shutdown(None);
    status
}
