//! The conformance kit of the transport port (README.md of this crate):
//!
//! - [`transport_suite`] runs the cases against any driver behind `atoom.transport.v1alpha1.TransportService`, over two clients of the
//!   kit: one that emits and one that consumes (the same socket for a driver that serves both on one). "A driver passes the suite or it
//!   is not a driver." The binary `transport-conformance --emit-socket P --receive-socket Q` runs it against the driver that serves on
//!   those sockets, whatever its language.
//! - The suite speaks the contract and nothing else. It emits messages of its own (their id has a prefix of its own, unique to the run),
//!   takes them from the driver and acknowledges them, and looks only at those; a message that another emitter left in the queue is
//!   neither judged nor acknowledged. The driver is one consumer's: run the suite against a driver nobody else is consuming from.
//!
//! # What the suite fixes beyond the comments of the proto
//!
//! These are the choices the contract left open; every driver makes them and a consumer may rely on them (see also
//! `transport/docs/transport-port.md`).
//!
//! - **An emit** that the driver answers is kept: it comes to the consumer, whether the emit asked to be blocking or not.
//! - **A delivery** has an id that the consumer acknowledges, an emitter name (the driver says who emitted; it is never a field of the
//!   message), and the message as emitted, byte for byte. The ids of one stream increase with the order of the emits.
//! - **One consumer**: while a `Receive` stream is open, another `Receive` is refused with `already_exists` (the order would split
//!   between two consumers).
//! - **At least once**: a message that was delivered and not acknowledged comes again, under the same id, to the next `Receive`.
//!   Once acknowledged it does not come again; an id the driver does not know is ignored.
//! - **A malformed emit** (no message, an empty id, an empty payload) is `invalid_argument` with the reason `schema` and the field path
//!   `message`, `message.id` or `message.payload`.
//! - **`Capabilities`** is optional: its cases are skipped for a driver that answers `unimplemented`. A driver that answers it says the
//!   name its deliveries carry and a size bound that holds, and stores nothing.
//! - **An emitter name is never empty.** A host that names a caller by an empty string is refused as `caller`
//!   ([`empty_name_case`], which takes a driver started with such a host).

mod suite;

use std::future::Future;
use std::io::Write;
use std::time::Duration;

pub use suite::{empty_name_case, transport_suite};

/// Why a case of `Capabilities` is skipped for a driver that does not have the call.
const NOT_OFFERED: &str = "not offered: the driver answers Capabilities with unimplemented";

/// The result of one case.
#[derive(Clone, Debug)]
pub struct Case {
    /// The name of the case.
    pub name: &'static str,
    /// Whether it passed. A skipped case has not failed and has not passed either: it is `passed: true` with `skipped` set.
    pub passed: bool,
    /// Why it failed (or, for a skipped case, why it was skipped); empty when it passed.
    pub detail: String,
    /// True when the driver does not offer what the case tests: the kit does not fail a driver for a call it does not have, and does
    /// not pass it for the call either.
    pub skipped: bool,
}

/// How long one case may run.
const BOUND: Duration = Duration::from_secs(60);

async fn run_case(name: &'static str, fut: impl Future<Output = anyhow::Result<()>>) -> Case {
    run_optional(name, async { fut.await.map(|()| None) }).await
}

/// A case that may be skipped: it returns why, or `None` when it ran.
async fn run_optional(
    name: &'static str,
    fut: impl Future<Output = anyhow::Result<Option<&'static str>>>,
) -> Case {
    let result = match tokio::time::timeout(BOUND, fut).await {
        Ok(r) => r,
        Err(_) => Err(anyhow::anyhow!("the case ran past its bound")),
    };
    match result {
        Ok(why) => Case {
            name,
            passed: true,
            detail: why.unwrap_or_default().to_owned(),
            skipped: why.is_some(),
        },
        Err(e) => Case {
            name,
            passed: false,
            detail: format!("{e:#}"),
            skipped: false,
        },
    }
}

/// Prints each case (name and result) and fails when a case failed, and when no case ran (every case skipped included): a suite that
/// ran nothing proved nothing.
///
/// # Errors
///
/// A failed case, or no case at all.
pub fn report(cases: &[Case], out: &mut impl Write) -> anyhow::Result<()> {
    anyhow::ensure!(!cases.is_empty(), "no case ran");
    let (mut failed, mut skipped) = (0usize, 0usize);
    for c in cases {
        if c.skipped {
            skipped += 1;
            writeln!(out, "SKIP {}: {}", c.name, c.detail)?;
        } else if c.passed {
            writeln!(out, "PASS {}", c.name)?;
        } else {
            failed += 1;
            writeln!(out, "FAIL {}: {}", c.name, c.detail)?;
        }
    }
    writeln!(
        out,
        "{} cases, {} passed, {failed} failed, {skipped} skipped",
        cases.len(),
        cases.len() - failed - skipped
    )?;
    anyhow::ensure!(failed == 0, "{failed} of {} cases failed", cases.len());
    anyhow::ensure!(skipped < cases.len(), "every case was skipped: nothing ran");
    Ok(())
}

/// Turns every skipped case into a failed one: for a driver that is required to offer every optional call.
pub fn require_every_case(cases: &mut [Case]) {
    for c in cases.iter_mut().filter(|c| c.skipped) {
        c.skipped = false;
        c.passed = false;
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_suite_that_ran_nothing_fails() {
        assert!(report(&[], &mut Vec::new()).is_err());
    }

    #[test]
    fn a_skipped_case_is_not_a_failure_unless_required_and_a_run_of_skips_is_one() {
        let ran = Case {
            name: "a",
            passed: true,
            detail: String::new(),
            skipped: false,
        };
        let skipped = Case {
            name: "b",
            passed: true,
            detail: NOT_OFFERED.into(),
            skipped: true,
        };
        let mut cases = [ran, skipped.clone()];
        let mut out = Vec::new();
        assert!(report(&cases, &mut out).is_ok());
        let out = String::from_utf8(out).unwrap();
        assert!(
            out.contains("SKIP b: not offered") && out.contains("1 skipped"),
            "{out}"
        );
        assert!(report(&[skipped], &mut Vec::new()).is_err());
        require_every_case(&mut cases);
        assert!(report(&cases, &mut Vec::new()).is_err());
    }

    #[test]
    fn a_failed_case_fails_the_report_and_is_named() {
        let cases = [
            Case {
                name: "a",
                passed: true,
                detail: String::new(),
                skipped: false,
            },
            Case {
                name: "b",
                passed: false,
                detail: "because".into(),
                skipped: false,
            },
        ];
        let mut out = Vec::new();
        assert!(report(&cases, &mut out).is_err());
        let out = String::from_utf8(out).unwrap();
        assert!(
            out.contains("PASS a") && out.contains("FAIL b: because"),
            "{out}"
        );
    }
}
