//! The faults of the telemetry go to the program's own log and never to the collector. A line holds the kind of the fault and
//! counts, and nothing of an error's text: the text holds addresses, answers of a collector and values of variables.
//!
//! Two lines exist, each at most once a minute: one for a request of metrics or traces that failed, and one for log lines that did
//! not reach the collector. The library drops those without a word (its own messages are not built in), so they are counted here.

use std::sync::atomic::{AtomicU64, Ordering::SeqCst};
use std::sync::{Mutex, PoisonError};
use std::time::{Duration, Instant};

const EVERY: Duration = Duration::from_secs(60);

/// The lines of one kind: when the last was written, and how many were kept back since.
#[derive(Debug, Default)]
struct Limit(Mutex<(Option<Instant>, u64)>);

impl Limit {
    /// How many were kept back, when this one gets a line.
    fn due(&self, now: Instant) -> Option<u64> {
        let mut last = self.0.lock().unwrap_or_else(PoisonError::into_inner);
        if last.0.is_some_and(|at| now.duration_since(at) < EVERY) {
            last.1 += 1;
            return None;
        }
        let kept = last.1;
        *last = (Some(now), 0);
        Some(kept)
    }
}

#[derive(Debug)]
pub(crate) struct Reporter {
    requests: Limit,
    losses: Limit,
    /// The log lines given to the library, those it gave to the exporter, those the collector took and those it did not.
    emitted: AtomicU64,
    handed: AtomicU64,
    delivered: AtomicU64,
    failed: AtomicU64,
    /// The lines the library's queue holds: what is emitted and not handed beyond it was dropped.
    queue: u64,
    /// The lost lines that the last line told.
    told: AtomicU64,
    /// Why the last request of logs failed.
    logs_fault: Mutex<&'static str>,
}

impl Reporter {
    pub(crate) fn new(queue: u64) -> Self {
        Self {
            requests: Limit::default(),
            losses: Limit::default(),
            emitted: AtomicU64::new(0),
            handed: AtomicU64::new(0),
            delivered: AtomicU64::new(0),
            failed: AtomicU64::new(0),
            queue,
            told: AtomicU64::new(0),
            logs_fault: Mutex::new("other"),
        }
    }

    /// A request of metrics or traces failed. `kind` is `timeout`, `connection`, `certificate`, `refused` or `other`.
    pub(crate) fn request(&self, kind: &'static str) {
        if let Some(suppressed) = self.requests.due(Instant::now()) {
            // The log layer of this crate does not send this target.
            tracing::warn!(
                error.type = kind,
                suppressed,
                "telemetry: a request to the collector failed"
            );
        }
    }

    /// A request of logs failed: the line about it is that of the lines it lost.
    pub(crate) fn logs_fault(&self, kind: &'static str) {
        *self
            .logs_fault
            .lock()
            .unwrap_or_else(PoisonError::into_inner) = kind;
    }

    pub(crate) fn emitted(&self) {
        self.emitted.fetch_add(1, SeqCst);
    }

    /// The library gives a batch of `lines` to the exporter.
    pub(crate) fn handed(&self, lines: u64) {
        self.handed.fetch_add(lines, SeqCst);
    }

    /// The batch was taken, or not.
    pub(crate) fn answered(&self, lines: u64, taken: bool) {
        let counter = if taken { &self.delivered } else { &self.failed };
        counter.fetch_add(lines, SeqCst);
        let kind = if taken {
            "dropped"
        } else {
            *self
                .logs_fault
                .lock()
                .unwrap_or_else(PoisonError::into_inner)
        };
        self.lost(self.lost_so_far(), kind);
    }

    /// The lines that are lost for certain: those of failed batches, and those the full queue dropped.
    fn lost_so_far(&self) -> u64 {
        let waiting = self
            .emitted
            .load(SeqCst)
            .saturating_sub(self.handed.load(SeqCst));
        self.failed.load(SeqCst) + waiting.saturating_sub(self.queue)
    }

    /// At the end: what was emitted and not taken is lost, what still waits too.
    pub(crate) fn end(&self) {
        let lost = self
            .emitted
            .load(SeqCst)
            .saturating_sub(self.delivered.load(SeqCst));
        let kind = if self.failed.load(SeqCst) > 0 {
            *self
                .logs_fault
                .lock()
                .unwrap_or_else(PoisonError::into_inner)
        } else if self.handed.load(SeqCst) > self.delivered.load(SeqCst) {
            "timeout"
        } else {
            "dropped"
        };
        self.lost(lost, kind);
    }

    /// A line, when more is lost than the last one told and a minute has passed.
    fn lost(&self, lost: u64, kind: &'static str) {
        if lost <= self.told.load(SeqCst) || self.losses.due(Instant::now()).is_none() {
            return;
        }
        self.told.store(lost, SeqCst);
        tracing::warn!(
            error.type = kind,
            log_lines_lost = lost,
            "telemetry: log lines did not reach the collector"
        );
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn one_line_a_minute() {
        let limit = Limit::default();
        let start = Instant::now();
        assert_eq!(limit.due(start), Some(0));
        assert_eq!(limit.due(start + Duration::from_secs(1)), None);
        assert_eq!(limit.due(start + Duration::from_secs(59)), None);
        assert_eq!(limit.due(start + Duration::from_secs(60)), Some(2));
    }

    #[test]
    fn lost_lines_are_counted() {
        let r = Reporter::new(2);
        for _ in 0..10 {
            r.emitted();
        }
        // Ten given, three in a batch, two wait in the queue: five are gone.
        r.handed(3);
        assert_eq!(r.lost_so_far(), 5);
        r.answered(3, false);
        assert_eq!(r.lost_so_far(), 8);
    }
}
