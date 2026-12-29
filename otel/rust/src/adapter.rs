//! From the hook (`atoom_socket::observe`) to the libraries: the durations and failures of the calls, and their spans when traces
//! are on. No text of an error and nothing of a message reaches either.
//!
//! A call to a port that works with keys (`atoom.key.`, `atoom.seal.`, `atoom.token.`) gets no span and no histogram with a sum:
//! on a quiet machine the difference of two sums is the exact time of one signature. Its durations are counters, one for each bound
//! of the ladder, cumulative as the buckets of a histogram are. The PIN release is counted by outcome and reason alone.

use std::time::Instant;

use atoom_socket::observe::{Observer, Ongoing, Op, Outcome, Side};
use opentelemetry::metrics::{Counter, Histogram, Meter};
use opentelemetry::trace::{SpanKind, Status, TraceContextExt as _, Tracer as _};
use opentelemetry::{Context, KeyValue};
use opentelemetry_sdk::trace::SdkTracer;

/// Which bounds the durations of calls are counted in, in seconds: a matter of what a program's ports do.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum Ladder {
    /// A store, a file store, a search, a policy, a transport or a key driver.
    #[default]
    Fast,
    /// What asks a model: embed, rerank, describe, transcribe and convert.
    Model,
}

impl Ladder {
    /// The upper bounds of the buckets.
    #[must_use]
    pub fn bounds(self) -> &'static [f64] {
        match self {
            Self::Fast => &[0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 1.0, 5.0],
            Self::Model => &[
                0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5, 10.0, 30.0, 60.0, 120.0, 300.0, 900.0,
            ],
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Class {
    Open,
    Keys,
    PinRelease,
}

fn class(procedure: &str) -> Class {
    if procedure.starts_with("atoom.key.pinrelease.") {
        Class::PinRelease
    } else if ["atoom.key.", "atoom.seal.", "atoom.token."]
        .iter()
        .any(|p| procedure.starts_with(p))
    {
        Class::Keys
    } else {
        Class::Open
    }
}

#[derive(Clone)]
struct Instruments {
    duration: Histogram<f64>,
    buckets: Counter<u64>,
    calls: Counter<u64>,
    errors: Counter<u64>,
}

impl Instruments {
    fn new(meter: &Meter, side: Side) -> Self {
        let side = side.as_str();
        let counter = |name: String| meter.u64_counter(name).with_unit("{call}").build();
        Self {
            // The bounds are set by a view of the provider.
            duration: meter
                .f64_histogram(format!("rpc.{side}.call.duration"))
                .with_unit("s")
                .build(),
            buckets: counter(format!("atoom.rpc.{side}.call.duration.bucket")),
            calls: counter(format!("atoom.rpc.{side}.calls")),
            errors: counter(format!("atoom.rpc.{side}.call.errors")),
        }
    }
}

/// The observer of the process that feeds the libraries.
pub(crate) struct Adapter {
    server: Instruments,
    client: Instruments,
    ladder: Ladder,
    /// `None` when traces are off.
    tracer: Option<SdkTracer>,
}

impl Adapter {
    pub(crate) fn new(meter: &Meter, ladder: Ladder, tracer: Option<SdkTracer>) -> Self {
        Self {
            server: Instruments::new(meter, Side::Server),
            client: Instruments::new(meter, Side::Client),
            ladder,
            tracer,
        }
    }
}

impl std::fmt::Debug for Adapter {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("Adapter")
            .field("ladder", &self.ladder)
            .field("traces", &self.tracer.is_some())
            .finish_non_exhaustive()
    }
}

struct Followed {
    instruments: Instruments,
    ladder: Ladder,
    class: Class,
    method: String,
    began: Instant,
    /// The context that holds the span of the call.
    span: Option<Context>,
}

fn system() -> KeyValue {
    KeyValue::new("rpc.system.name", "connectrpc")
}

impl Observer for Adapter {
    fn start(&self, op: &Op<'_>) -> Option<Box<dyn Ongoing>> {
        let class = class(op.procedure);
        let span = self
            .tracer
            .as_ref()
            .filter(|_| class == Class::Open)
            .map(|tracer| {
                let kind = match op.side {
                    Side::Server => SpanKind::Server,
                    Side::Client => SpanKind::Client,
                };
                let span = tracer
                    .span_builder(op.procedure.to_owned())
                    .with_kind(kind)
                    .with_attributes([
                        KeyValue::new("rpc.method", op.procedure.to_owned()),
                        system(),
                    ])
                    .start(tracer);
                Context::current().with_span(span)
            });
        Some(Box::new(Followed {
            instruments: match op.side {
                Side::Server => self.server.clone(),
                Side::Client => self.client.clone(),
            },
            ladder: self.ladder,
            class,
            method: op.procedure.to_owned(),
            began: Instant::now(),
            span,
        }))
    }
}

impl Ongoing for Followed {
    fn within(&mut self, f: &mut dyn FnMut()) {
        let _attached = self.span.clone().map(Context::attach);
        f();
    }

    fn end(self: Box<Self>, outcome: Outcome) {
        let seconds = self.began.elapsed().as_secs_f64();
        let method = || KeyValue::new("rpc.method", self.method.clone());
        let result = KeyValue::new("atoom.outcome", outcome.result.as_str());
        match self.class {
            Class::Open => self
                .instruments
                .duration
                .record(seconds, &[method(), system(), result]),
            Class::Keys => {
                let attributes =
                    |le: String| [method(), system(), result.clone(), KeyValue::new("le", le)];
                for bound in self.ladder.bounds().iter().filter(|b| seconds <= **b) {
                    self.instruments
                        .buckets
                        .add(1, &attributes(bound.to_string()));
                }
                self.instruments
                    .buckets
                    .add(1, &attributes("+Inf".to_owned()));
            }
            Class::PinRelease => self.instruments.calls.add(1, &[method(), system(), result]),
        }
        // A reason word of the port, else the code word.
        let error = if outcome.reason.is_empty() {
            outcome.code
        } else {
            outcome.reason
        };
        if !error.is_empty() {
            self.instruments
                .errors
                .add(1, &[method(), system(), KeyValue::new("error.type", error)]);
        }
        if let Some(context) = &self.span {
            let span = context.span();
            span.set_attribute(KeyValue::new("atoom.outcome", outcome.result.as_str()));
            if !outcome.code.is_empty() {
                span.set_attribute(KeyValue::new("error.type", error));
                span.set_status(Status::error(outcome.code));
            }
            span.end();
        }
    }
}
