//! What a main calls once at its start to connect the official OpenTelemetry libraries. **Nothing leaves the machine unless an
//! address is set.** No library of atoom depends on this crate.
//!
//! ```no_run
//! use tracing_subscriber::layer::SubscriberExt as _;
//! use tracing_subscriber::util::SubscriberInitExt as _;
//!
//! # fn main() -> Result<(), atoom_otel::Error> {
//! let mut options = atoom_otel::Options::new("atoom-blob-fs");
//! options.version = atoom_socket::VERSION.to_owned();
//! options.targets = vec![env!("CARGO_CRATE_NAME").to_owned()];
//! options.ports = Some(atoom_otel::Ports {
//!     serves: vec!["atoom.blob.v1alpha1.BlobService".to_owned()],
//!     ..Default::default()
//! });
//! let telemetry = atoom_otel::start(&options)?; // before the first server
//! tracing_subscriber::registry()
//!     .with(tracing_subscriber::fmt::layer().with_writer(std::io::stderr))
//!     .with(telemetry.log_layer())
//!     .init();
//! // ... serve ...
//! telemetry.shutdown(None);
//! # Ok(())
//! # }
//! ```
//!
//! The twin of the Go module `atoom.id/otel`: the settings are the standard variables (the README lists them).

use std::fmt;
use std::sync::Arc;
use std::sync::mpsc;
use std::time::{Duration, Instant};

use atoom_socket::observe;
use opentelemetry::logs::LoggerProvider as _;
use opentelemetry::trace::TracerProvider as _;
use opentelemetry::{KeyValue, global};
use opentelemetry_otlp::{Protocol, WithExportConfig as _, WithHttpConfig as _};
use opentelemetry_sdk::Resource;
use opentelemetry_sdk::logs::SdkLoggerProvider;
use opentelemetry_sdk::metrics::{Aggregation, Instrument, SdkMeterProvider, Stream};
use opentelemetry_sdk::trace::SdkTracerProvider;

mod adapter;
mod client;
mod delivery;
mod logs;
mod procedures;
mod report;
mod run;
mod settings;
#[cfg(all(unix, feature = "testing"))]
pub mod testing;

pub use logs::LogLayer;
pub use procedures::{FAST_BUCKETS, MODEL_BUCKETS, Ports};
pub use run::{Args, run};

use adapter::Adapter;
use client::Client;
use delivery::Counted;
use report::Reporter;
use settings::{Settings, Target};

/// The name of the instrumentation scope.
const SCOPE: &str = "atoom.id/otel";

/// What a [`Telemetry::shutdown`] takes at most when the main gives no limit of its own.
const SHUTDOWN: Duration = Duration::from_secs(5);

/// How long the library waits at a shutdown of the metrics, whatever it is told. A longer limit is kept by sending them first.
const LIBRARY_WAIT: Duration = Duration::from_secs(5);

/// The lines the library's queue of logs holds when `OTEL_BLRP_MAX_QUEUE_SIZE` does not say: the library's own default.
const QUEUE: u64 = 2048;

/// A setting that is wrong. The text names the variable and never its value.
#[derive(Debug, PartialEq, Eq)]
pub struct Error(String);

impl Error {
    fn new(text: String) -> Self {
        Self(text)
    }
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "otel: {}", self.0)
    }
}

impl std::error::Error for Error {}

/// What a main says about itself.
#[derive(Clone, Debug)]
pub struct Options {
    /// `service.name`, such as `atoom-blob-fs`; required. `OTEL_SERVICE_NAME` replaces it.
    pub service: String,
    /// `service.version`; empty sends none.
    pub version: String,
    /// The crates of the main whose log events are sent, beside atoom's own.
    pub targets: Vec<String>,
    /// Lets an address with `http` name a host that is not loopback, as a collector of a cluster does. What is sent, and the
    /// headers, are then in clear on the network. A flag of the program, not a variable.
    pub allow_plain_http: bool,
    /// Collects the metrics for reading too, with or without an address: [`Telemetry::metrics_text`].
    pub prometheus: bool,
    /// When given, [`start`] connects the hook of the ports (`atoom_socket::observe`), for the whole process: their calls are
    /// counted, and traced when traces are on. It is connected only when something is collected, and `shutdown` takes it out. A
    /// host that has an observer of its own leaves it `None`.
    pub ports: Option<Ports>,
}

impl Options {
    /// The options of a service, with everything else off or empty.
    #[must_use]
    pub fn new(service: impl Into<String>) -> Self {
        Self {
            service: service.into(),
            version: String::new(),
            targets: Vec::new(),
            allow_plain_http: false,
            prometheus: false,
            ports: None,
        }
    }
}

/// The registry of the metrics that are read, when they are.
struct Page(Option<prometheus::Registry>);

impl Page {
    fn text(&self) -> Option<String> {
        prometheus::TextEncoder::new()
            .encode_to_string(&self.0.as_ref()?.gather())
            .ok()
    }
}

/// The runtime that the requests run on. It is not waited for: a request that runs when the program stops is dropped.
#[derive(Debug)]
struct Runtime(Option<tokio::runtime::Runtime>);

impl Drop for Runtime {
    fn drop(&mut self) {
        if let Some(runtime) = self.0.take() {
            runtime.shutdown_background();
        }
    }
}

/// What [`start`] connected.
#[derive(Debug, Default)]
pub struct Telemetry {
    // First, so that it is dropped first: a `Telemetry` dropped without `shutdown` waits for no collector.
    runtime: Option<Runtime>,
    reporter: Option<Arc<Reporter>>,
    logs: Option<SdkLoggerProvider>,
    metrics: Option<SdkMeterProvider>,
    traces: Option<SdkTracerProvider>,
    registry: Option<prometheus::Registry>,
    targets: Vec<String>,
    /// The observer of the ports, and what was there before it was connected.
    adapter: Option<Arc<Adapter>>,
    previous: Option<observe::Previous>,
}

/// Reads the settings from the environment and connects the libraries. It opens no connection. Called once: it sets the providers of
/// the process.
///
/// # Errors
///
/// A setting that is wrong: the program says so and stops.
pub fn start(options: &Options) -> Result<Telemetry, Error> {
    start_with(options, &|name| std::env::var(name).ok())
}

/// [`start`] with the variables that this crate judges (switches, addresses, protocols, time limits, certificate files) read through
/// `getenv`. The libraries read their other variables, such as headers and intervals, from the environment itself.
///
/// # Errors
///
/// As [`start`].
pub fn start_with(
    options: &Options,
    getenv: &dyn Fn(&str) -> Option<String>,
) -> Result<Telemetry, Error> {
    if options.service.is_empty() {
        return Err(Error::new("Options::service is required".to_owned()));
    }
    let settings = settings::read(getenv, options.allow_plain_http)?;
    let ports = options.ports.as_ref().map(Ports::resolve).transpose()?;
    let mut telemetry = Telemetry {
        targets: options.targets.clone(),
        ..Telemetry::default()
    };
    if settings.disabled {
        return Ok(telemetry);
    }
    let service = getenv("OTEL_SERVICE_NAME")
        .filter(|v| !v.is_empty())
        .unwrap_or_else(|| options.service.clone());
    telemetry.connect(options, &settings, &resource(service, &options.version))?;
    if let Some(ports) = ports {
        telemetry.observe(ports);
    }
    Ok(telemetry)
}

/// The name and version of the program, the library, and what the operator adds with `OTEL_RESOURCE_ATTRIBUTES`. No host name and
/// no process.
fn resource(service: String, version: &str) -> Resource {
    let mut builder = Resource::builder().with_service_name(service);
    if !version.is_empty() {
        builder = builder.with_attribute(KeyValue::new("service.version", version.to_owned()));
    }
    builder.build()
}

fn unmade(what: &str) -> Error {
    // The errors of the constructors can quote a setting: they are not passed on.
    Error::new(format!("the {what} cannot be made"))
}

impl Telemetry {
    /// Builds what the settings ask for, and nothing else.
    fn connect(
        &mut self,
        options: &Options,
        settings: &Settings,
        resource: &Resource,
    ) -> Result<(), Error> {
        let queue = std::env::var("OTEL_BLRP_MAX_QUEUE_SIZE")
            .ok()
            .and_then(|v| v.parse().ok())
            .unwrap_or(QUEUE);
        let reporter = Arc::new(Reporter::new(queue));
        self.reporter = Some(reporter.clone());
        let sends =
            settings.logs.is_some() || settings.metrics.is_some() || settings.traces.is_some();
        let handle = if sends {
            let runtime = tokio::runtime::Builder::new_multi_thread()
                .worker_threads(1)
                .thread_name("atoom-otel")
                .enable_io()
                .enable_time()
                .build()
                .map_err(|_| unmade("runtime of the exporters"))?;
            let handle = runtime.handle().clone();
            self.runtime = Some(Runtime(Some(runtime)));
            Some(handle)
        } else {
            None
        };
        let client = |target: &Target, logs: bool| {
            let Some(handle) = handle.clone() else {
                return Err(unmade("runtime of the exporters"));
            };
            Client::new(
                target,
                options.allow_plain_http,
                handle,
                reporter.clone(),
                logs,
            )
        };

        if let Some(target) = &settings.logs {
            let exporter = opentelemetry_otlp::LogExporter::builder()
                .with_http()
                .with_protocol(Protocol::HttpBinary)
                .with_endpoint(target.endpoint.to_string())
                .with_http_client(client(target, true)?)
                .build()
                .map_err(|_| unmade("exporter of logs"))?;
            self.logs = Some(
                SdkLoggerProvider::builder()
                    .with_resource(resource.clone())
                    .with_batch_exporter(Counted {
                        exporter,
                        reporter: reporter.clone(),
                    })
                    .build(),
            );
        }

        if settings.metrics.is_some() || options.prometheus {
            let mut builder = SdkMeterProvider::builder()
                .with_resource(resource.clone())
                .with_view(view);
            if options.prometheus {
                let registry = prometheus::Registry::new();
                let reader = opentelemetry_prometheus::exporter()
                    .with_registry(registry.clone())
                    .without_target_info()
                    .scope_info_enabled(false)
                    .build()
                    .map_err(|_| unmade("reader for Prometheus"))?;
                builder = builder.with_reader(reader);
                self.registry = Some(registry);
            }
            if let Some(target) = &settings.metrics {
                let exporter = opentelemetry_otlp::MetricExporter::builder()
                    .with_http()
                    .with_protocol(Protocol::HttpBinary)
                    .with_endpoint(target.endpoint.to_string())
                    .with_http_client(client(target, false)?)
                    .build()
                    .map_err(|_| unmade("exporter of metrics"))?;
                builder = builder.with_periodic_exporter(exporter);
            }
            let provider = builder.build();
            global::set_meter_provider(provider.clone());
            self.metrics = Some(provider);
        }

        if let Some(target) = &settings.traces {
            let exporter = opentelemetry_otlp::SpanExporter::builder()
                .with_http()
                .with_protocol(Protocol::HttpBinary)
                .with_endpoint(target.endpoint.to_string())
                .with_http_client(client(target, false)?)
                .build()
                .map_err(|_| unmade("exporter of traces"))?;
            let provider = SdkTracerProvider::builder()
                .with_resource(resource.clone())
                .with_batch_exporter(exporter)
                .build();
            global::set_tracer_provider(provider.clone());
            self.traces = Some(provider);
        }
        Ok(())
    }

    /// The layer that sends the log events, for the subscriber of the main; `None` when logs are not sent.
    #[must_use]
    pub fn log_layer(&self) -> Option<LogLayer> {
        Some(LogLayer {
            logger: self.logs.as_ref()?.logger(SCOPE),
            targets: self.targets.clone(),
            reporter: self.reporter.clone()?,
        })
    }

    /// Connects the observer of the ports to the hook of the process, when metrics are collected or traces are on.
    fn observe(&mut self, ports: procedures::Resolved) {
        if self.metrics.is_none() && self.traces.is_none() {
            return;
        }
        // With no metrics, the instruments are those of a provider that reads nothing.
        let meters = self
            .metrics
            .clone()
            .unwrap_or_else(|| SdkMeterProvider::builder().build());
        let tracer = self.traces.as_ref().map(|p| p.tracer(adapter::SCOPE));
        let adapter = Arc::new(Adapter::new(&meters, ports, tracer));
        self.adapter = Some(adapter.clone());
        self.previous = Some(observe::set(
            Some(adapter),
            Some(Box::new(|| {
                tracing::error!("the telemetry of calls panicked and is switched off");
            })),
        ));
    }

    /// The provider of the meters of the program, when metrics are sent or read.
    #[must_use]
    pub fn meter_provider(&self) -> Option<&SdkMeterProvider> {
        self.metrics.as_ref()
    }

    /// The provider of the tracers of the program, when traces are on.
    #[must_use]
    pub fn tracer_provider(&self) -> Option<&SdkTracerProvider> {
        self.traces.as_ref()
    }

    /// The metrics in the text of Prometheus, from a registry of its own, read now; `None` without [`Options::prometheus`]. The
    /// main decides where it answers with it.
    #[must_use]
    pub fn metrics_text(&self) -> Option<String> {
        self.page().text()
    }

    /// What [`Telemetry::metrics_text`] reads from, apart from the `Telemetry`, for the listener of `run`.
    fn page(&self) -> Page {
        Page(self.registry.clone())
    }

    /// Takes the observer of the ports out, sends what is left and stops: call it after the last call. It takes `limit` at most, 5
    /// seconds when `limit` is `None`, all signals at the same time: a collector that is away, refuses or never answers makes
    /// nothing fail and nothing wait longer. The library's own wait for metrics is 5 seconds whatever it is told, so a thread that
    /// still waits at the limit is left to the end of the process.
    pub fn shutdown(mut self, limit: Option<Duration>) {
        if let Some(previous) = self.previous.take() {
            previous.restore();
        }
        let limit = limit.unwrap_or(SHUTDOWN);
        let until = Instant::now() + limit;
        let (done, wait) = mpsc::channel::<()>();
        // Each at the same time and on a thread of its own: one cannot take the time of another, and the meter provider of the
        // library keeps no limit itself. What is not done in time is left.
        let mut stops: Vec<Box<dyn FnOnce() + Send>> = Vec::new();
        if let Some(p) = self.logs.clone() {
            stops.push(Box::new(move || {
                let _ = p.shutdown_with_timeout(limit);
            }));
        }
        if let Some(p) = self.metrics.clone() {
            stops.push(Box::new(move || {
                if limit > LIBRARY_WAIT {
                    // It waits for the request with no limit of its own: the wait below keeps the main's.
                    let _ = p.force_flush();
                }
                let _ = p.shutdown_with_timeout(limit);
            }));
        }
        if let Some(p) = self.traces.clone() {
            stops.push(Box::new(move || {
                let _ = p.shutdown_with_timeout(limit);
            }));
        }
        for stop in stops {
            let done = done.clone();
            std::thread::spawn(move || {
                stop();
                drop(done);
            });
        }
        drop(done);
        // The channel closes when the last thread is done.
        let _ = wait.recv_timeout(until.saturating_duration_since(Instant::now()));
        if let (Some(_), Some(reporter)) = (&self.logs, &self.reporter) {
            reporter.end();
        }
    }
}

/// The durations of calls get the bounds of their scope, and no smallest and no largest value, which is the exact time of one call.
fn view(instrument: &Instrument) -> Option<Stream> {
    let name = instrument.name();
    if !(name.starts_with("rpc.") && name.ends_with(".call.duration")) {
        return None;
    }
    let bounds = if instrument.scope().name() == adapter::MODEL_SCOPE {
        MODEL_BUCKETS
    } else {
        FAST_BUCKETS
    };
    Stream::builder()
        .with_aggregation(Aggregation::ExplicitBucketHistogram {
            boundaries: bounds.to_vec(),
            record_min_max: false,
        })
        .build()
        .ok()
}

#[cfg(test)]
mod tests;
