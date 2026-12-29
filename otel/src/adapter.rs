//! From the hook (`atoom_socket::observe`) to the libraries: the calls of the ports, their durations and failures, and their spans
//! when traces are on. The names and attributes are those of the Go module, so that one dashboard reads both. No text of an error
//! and nothing of a message reaches either.
//!
//! A call to a port that works with keys (`atoom.key.`, `atoom.seal.`, `atoom.token.`) gets no span and no histogram with a sum:
//! on a quiet machine the difference of two sums is the exact time of one signature. Its durations are counters, one for each bound,
//! cumulative as the buckets of a histogram are. The PIN release is counted by outcome and by nothing else.

use std::collections::{HashMap, HashSet};
use std::sync::Arc;
use std::time::{Duration, Instant};

use atoom_socket::observe::{CallResult, Observer, Ongoing, Op, Outcome, Propagator, Side};
use opentelemetry::metrics::{Counter, Histogram, MeterProvider as _, UpDownCounter};
use opentelemetry::propagation::TextMapPropagator as _;
use opentelemetry::trace::{SpanKind, Status, TraceContextExt as _, Tracer as _};
use opentelemetry::{Context, KeyValue};
use opentelemetry_sdk::metrics::SdkMeterProvider;
use opentelemetry_sdk::propagation::TraceContextPropagator;
use opentelemetry_sdk::trace::SdkTracer;

use crate::procedures::{Class, FAST_BUCKETS, Resolved, class};

/// The instrumentation scope of the instruments and the spans of the calls.
pub(crate) const SCOPE: &str = "atoom.id/otel/rpc";

/// The scope of the durations of the calls that ask a model: its bounds are others, and they belong to the instrument.
pub(crate) const MODEL_SCOPE: &str = "atoom.id/otel/rpc/model";

/// The codes of the errors counter that start at 0 for each procedure named: those that say the service failed.
const FAULTS: &[&str] = &[
    "deadline_exceeded",
    "internal",
    "resource_exhausted",
    "unavailable",
    "unknown",
];

const OTHER: &str = "other";
const TRACEPARENT: &str = "traceparent";

struct Instruments {
    /// The duration histograms of the server and of the client: the fast ones, then those of a model.
    duration: [[Histogram<f64>; 2]; 2],
    active: UpDownCounter<i64>,
    failed: Counter<u64>,
    /// For the ports that use keys: a counter for each bound and one for the calls, and no sum.
    key_buckets: Counter<u64>,
    key_count: Counter<u64>,
    release: Counter<u64>,
}

impl Instruments {
    fn new(meters: &SdkMeterProvider) -> Self {
        let meter = meters.meter(SCOPE);
        let model = meters.meter(MODEL_SCOPE);
        let duration = [&meter, &model].map(|m| {
            ["rpc.server.call.duration", "rpc.client.call.duration"].map(|name| {
                // The bounds are set by a view of the provider.
                m.f64_histogram(name)
                    .with_unit("s")
                    .with_description("Duration of the calls of a port.")
                    .build()
            })
        });
        let counter = |name: &'static str, description: &'static str| {
            meter
                .u64_counter(name)
                .with_unit("{call}")
                .with_description(description)
                .build()
        };
        Self {
            duration,
            active: meter
                .i64_up_down_counter("atoom.rpc.active")
                .with_unit("{call}")
                .with_description("Calls of a port that run now.")
                .build(),
            failed: counter("atoom.rpc.errors", "Calls of a port that failed."),
            key_buckets: counter(
                "atoom.rpc.duration.buckets",
                "Calls of a port that uses keys that took at most le seconds.",
            ),
            key_count: counter(
                "atoom.rpc.duration.count",
                "Calls of a port that uses keys.",
            ),
            release: counter(
                "atoom.pinrelease.calls",
                "Calls of the PIN release by outcome.",
            ),
        }
    }

    /// Adds one call of a key port to the counters of its buckets; `None` adds 0 to each, to start them.
    fn count_key(&self, side: Side, method: &str, result: CallResult, took: Option<Duration>) {
        let attributes = [
            method_of(method),
            system(),
            outcome_of(result.as_str()),
            side_of(side),
        ];
        let one = u64::from(took.is_some());
        let seconds = took.unwrap_or_default().as_secs_f64();
        let bounds = FAST_BUCKETS.iter().map(|b| (b.to_string(), *b));
        for (le, bound) in bounds.chain([("+Inf".to_owned(), f64::INFINITY)]) {
            let [a, b, c, d] = attributes.clone();
            let n = if seconds > bound { 0 } else { one };
            self.key_buckets
                .add(n, &[a, b, c, d, KeyValue::new("le", le)]);
        }
        self.key_count.add(one, &attributes);
    }

    /// Starts the counters of the named procedures, so that the first error after a start is seen as an increase. A histogram of
    /// the library cannot start at 0.
    fn zero(&self, side: Side, procedures: &[String]) {
        for p in procedures {
            let class = class(p);
            if class == Class::PinRelease {
                for word in [CallResult::Ok.as_str(), "refused"] {
                    self.release.add(0, &[outcome_of(word)]);
                }
                continue;
            }
            self.active.add(0, &[method_of(p), side_of(side)]);
            for code in FAULTS {
                self.failed
                    .add(0, &[method_of(p), side_of(side), error_of(code)]);
            }
            if class == Class::Key {
                for result in [
                    CallResult::Ok,
                    CallResult::Conflict,
                    CallResult::NotFound,
                    CallResult::Failed,
                ] {
                    self.count_key(side, p, result, None);
                }
            }
        }
    }
}

fn method_of(method: &str) -> KeyValue {
    KeyValue::new("rpc.method", method.to_owned())
}

fn system() -> KeyValue {
    KeyValue::new("rpc.system.name", "connectrpc")
}

fn outcome_of(word: &'static str) -> KeyValue {
    KeyValue::new("atoom.outcome", word)
}

fn side_of(side: Side) -> KeyValue {
    KeyValue::new("atoom.side", side.as_str())
}

fn error_of(word: &'static str) -> KeyValue {
    KeyValue::new("error.type", word)
}

/// The observer of the process that feeds the libraries.
pub(crate) struct Adapter {
    instruments: Arc<Instruments>,
    /// Every word that `rpc.method` may be, but `other`.
    known: HashSet<String>,
    /// `None` when traces are off.
    tracer: Option<SdkTracer>,
    trust: bool,
}

impl Adapter {
    pub(crate) fn new(
        meters: &SdkMeterProvider,
        ports: Resolved,
        tracer: Option<SdkTracer>,
    ) -> Self {
        let instruments = Instruments::new(meters);
        instruments.zero(Side::Server, &ports.serves);
        instruments.zero(Side::Client, &ports.calls);
        Self {
            instruments: Arc::new(instruments),
            known: ports.known,
            tracer,
            trust: ports.trust,
        }
    }
}

impl std::fmt::Debug for Adapter {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("Adapter")
            .field("traces", &self.tracer.is_some())
            .field("trust", &self.trust)
            .finish_non_exhaustive()
    }
}

struct Followed {
    instruments: Arc<Instruments>,
    side: Side,
    class: Class,
    method: String,
    began: Instant,
    /// What the call runs in, when traces are on: the context it started in, with its span when it has one.
    context: Option<Context>,
    /// Whether the span of `context` is this call's own.
    spanned: bool,
}

impl Observer for Adapter {
    fn start(&self, op: &Op<'_>) -> Option<Box<dyn Ongoing>> {
        let class = class(op.procedure);
        let method = if self.known.contains(op.procedure) {
            op.procedure
        } else {
            OTHER
        };
        if class != Class::PinRelease {
            self.instruments
                .active
                .add(1, &[method_of(method), side_of(op.side)]);
        }
        let spanned = self.tracer.is_some() && matches!(class, Class::Fast | Class::Model);
        let context = self.tracer.as_ref().map(|tracer| {
            if !spanned {
                return Context::current();
            }
            let kind = match op.side {
                Side::Server => SpanKind::Server,
                Side::Client => SpanKind::Client,
            };
            let span = tracer
                .span_builder(method.to_owned())
                .with_kind(kind)
                .with_attributes([method_of(method), system()])
                .start(tracer);
            Context::current().with_span(span)
        });
        Some(Box::new(Followed {
            instruments: self.instruments.clone(),
            side: op.side,
            class,
            method: method.to_owned(),
            began: Instant::now(),
            context,
            spanned,
        }))
    }

    fn propagator(&self) -> Option<&dyn Propagator> {
        self.tracer.is_some().then_some(self)
    }
}

impl Propagator for Adapter {
    fn incoming(&self, traceparent: &str, f: &mut dyn FnMut()) {
        // The caller's trace is taken only from a caller that the program trusts.
        let _attached = self.trust.then(|| {
            let carrier = HashMap::from([(TRACEPARENT.to_owned(), traceparent.to_owned())]);
            TraceContextPropagator::new().extract(&carrier).attach()
        });
        f();
    }
}

impl Ongoing for Followed {
    fn within(&mut self, f: &mut dyn FnMut()) {
        let _attached = self.context.clone().map(Context::attach);
        f();
    }

    /// Only a span that is recorded is sent on.
    fn traceparent(&self) -> Option<String> {
        let context = self.context.as_ref().filter(|_| self.spanned)?;
        if !context.span().is_recording() {
            return None;
        }
        let mut carrier = HashMap::<String, String>::new();
        TraceContextPropagator::new().inject_context(context, &mut carrier);
        carrier.remove(TRACEPARENT)
    }

    fn end(self: Box<Self>, outcome: Outcome) {
        let took = self.began.elapsed();
        let instruments = &self.instruments;
        if self.class == Class::PinRelease {
            let word = if outcome.code.is_empty() {
                CallResult::Ok.as_str()
            } else {
                "refused"
            };
            instruments.release.add(1, &[outcome_of(word)]);
            return;
        }
        let method = || method_of(&self.method);
        instruments.active.add(-1, &[method(), side_of(self.side)]);
        // A reason word of the port, else the code word.
        let error = if outcome.reason.is_empty() {
            outcome.code
        } else {
            outcome.reason
        };
        if !outcome.code.is_empty() {
            instruments
                .failed
                .add(1, &[method(), side_of(self.side), error_of(error)]);
        }
        let result = outcome.result.as_str();
        match self.class {
            Class::Key => {
                instruments.count_key(self.side, &self.method, outcome.result, Some(took));
            }
            class => {
                let ladder = usize::from(class == Class::Model);
                let side = usize::from(self.side == Side::Client);
                instruments.duration[ladder][side].record(
                    took.as_secs_f64(),
                    &[method(), system(), outcome_of(result)],
                );
            }
        }
        if let Some(context) = self.context.as_ref().filter(|_| self.spanned) {
            let span = context.span();
            span.set_attribute(outcome_of(result));
            if !outcome.code.is_empty() {
                // The code word and never the text of an error.
                span.set_status(Status::error(outcome.code));
                span.set_attribute(error_of(error));
            }
            span.end();
        }
    }
}
