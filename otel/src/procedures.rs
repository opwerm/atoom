//! The procedures of atoom's contracts, how their calls are counted, and what a main says about those it serves and calls: the
//! twin of `ports.go` and `procedures.go` of the Go module.

use std::collections::{HashMap, HashSet};

use crate::Error;

/// The services of atoom and their methods, one a line: the table of the Go module, which its test writes here.
const SERVICES: &str = include_str!("../testdata/procedures.txt");

/// How many procedures that are not atoom's a host may name.
const MAX_HOST_PROCEDURES: usize = 256;

/// The upper bounds, in seconds, for what a store, a file store, a search, a policy, a transport or a key driver does.
pub const FAST_BUCKETS: &[f64] = &[0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 1.0, 5.0];

/// The upper bounds, in seconds, for what asks a model: embed, rerank, describe, transcribe and convert.
pub const MODEL_BUCKETS: &[f64] = &[
    0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5, 10.0, 30.0, 60.0, 120.0, 300.0, 900.0,
];

/// Which calls of the ports a program makes. Set [`Options::ports`](crate::Options::ports) to count them, and to trace them when
/// traces are on.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Ports {
    /// What the program answers: a service of atoom, such as `atoom.blob.v1alpha1.BlobService`, which stands for all its
    /// procedures, or one procedure, such as `host.v1.EmbedService/Embed` (a leading slash is taken off). Their counters start
    /// at 0. `rpc.method` is a procedure of atoom or one named here or in `calls`, else `other`; a host names at most 256
    /// procedures that are not atoom's.
    pub serves: Vec<String>,
    /// What the program calls, named as in `serves`.
    pub calls: Vec<String>,
    /// Lets a server take the `traceparent` of a caller, so that its spans are children of the caller's. Without it each call
    /// that arrives starts a new trace. Set it only where the listener admits callers that the program trusts. A driver in the
    /// process of its host is under its caller's call in any case.
    pub trust_traceparent: bool,
}

/// A checked [`Ports`]: the procedures named, without their leading slash, and every word that `rpc.method` may be.
#[derive(Debug)]
pub(crate) struct Resolved {
    pub(crate) serves: Vec<String>,
    pub(crate) calls: Vec<String>,
    pub(crate) known: HashSet<String>,
    pub(crate) trust: bool,
}

/// The services of atoom, each with its methods.
fn services() -> HashMap<&'static str, &'static str> {
    SERVICES
        .lines()
        .filter(|line| !line.starts_with('#'))
        .filter_map(|line| line.split_once(' '))
        .collect()
}

impl Ports {
    pub(crate) fn resolve(&self) -> Result<Resolved, Error> {
        let services = services();
        let mut known: HashSet<String> = services
            .iter()
            .flat_map(|(s, methods)| methods.split(' ').map(move |m| format!("{s}/{m}")))
            .collect();
        let mut host = HashSet::new();
        let mut expand = |names: &[String]| -> Result<Vec<String>, Error> {
            let mut out = Vec::new();
            for name in names {
                let name = name.strip_prefix('/').unwrap_or(name);
                if !name.contains('/') {
                    let methods = services.get(name).ok_or_else(|| {
                        Error::new(format!(
                            "Ports names a service that is not atoom's: name its procedures ({name:?})"
                        ))
                    })?;
                    out.extend(methods.split(' ').map(|m| format!("{name}/{m}")));
                    continue;
                }
                if !known.contains(name) {
                    host.insert(name.to_owned());
                }
                out.push(name.to_owned());
            }
            Ok(out)
        };
        let serves = expand(&self.serves)?;
        let calls = expand(&self.calls)?;
        if host.len() > MAX_HOST_PROCEDURES {
            return Err(Error::new(
                "Ports names more than 256 procedures that are not atoom's".to_owned(),
            ));
        }
        known.extend(host);
        Ok(Resolved {
            serves,
            calls,
            known,
            trust: self.trust_traceparent,
        })
    }
}

/// How a call of a procedure is counted.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum Class {
    Fast,
    Model,
    /// The ports that use keys. No span and no sum of durations.
    Key,
    /// A count by outcome and nothing else.
    PinRelease,
}

/// Goes by the name as it came, so that a procedure that is not in the list is counted no less carefully than one that is.
pub(crate) fn class(procedure: &str) -> Class {
    let under = |prefixes: &[&str]| prefixes.iter().any(|p| procedure.starts_with(p));
    if under(&["atoom.key.pinrelease."]) {
        Class::PinRelease
    } else if under(&["atoom.key.", "atoom.seal.", "atoom.token."]) {
        Class::Key
    } else if under(&[
        "atoom.embed.",
        "atoom.rerank.",
        "atoom.describe.",
        "atoom.transcribe.",
        "atoom.convert.",
    ]) {
        Class::Model
    } else {
        Class::Fast
    }
}
