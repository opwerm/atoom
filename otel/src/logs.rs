//! What a log line may carry to the collector. A Rust log processor cannot take a field away, so the record is made here, from the
//! event, with the allowed fields alone. stderr gets every event as before, from the layers of the main.
//!
//! An event is sent only when its crate is atoom's (`atoom_*`) or one that the main names: the lines of other libraries are put
//! together from values. The message is sent as it is: at run time nothing tells a constant from a text that was put together, so a
//! program logs constant messages. A test holds that for the sources of atoom. No file, line or span field is sent.
//!
//! A field is sent only when its name is in the table below. Its value is then a number or a bool; a string is sent only when it has
//! the shape the table gives the field. An error, under any name, is sent as `error.type` and never as its text.
//! `testdata/fields.txt` is the same table, and a test compares them: it is the table of the Go module.

use std::error::Error as StdError;
use std::fmt;
use std::sync::Arc;
use std::time::SystemTime;

use connectrpc::ConnectError;
use opentelemetry::Key;
use opentelemetry::logs::{AnyValue, LogRecord as _, Logger as _, Severity};
use opentelemetry_sdk::logs::SdkLogger;
use tracing::field::{Field, Visit};
use tracing::{Event, Level, Subscriber};
use tracing_subscriber::layer::{Context, Layer};

use crate::report::Reporter;

/// Which strings a field may carry.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Shape {
    /// No string: numbers, bools, durations and times only.
    Number,
    /// A word of the list below.
    Word,
    /// A word of the list below, or what a database calls an error: a SQLSTATE (also after its name) or SQLITE and a number.
    Code,
    /// A procedure of a port, such as `atoom.store.v1alpha1.ItemService/Get`.
    Procedure,
    /// A release, such as `v1.2.3`.
    Version,
    /// A duration, such as `1.5s`.
    Duration,
    /// A time in RFC 3339.
    Time,
}

/// The name under which an error is sent.
const ERROR_TYPE: &str = "error.type";

const FIELDS: &[(&str, Shape)] = &[
    ("after", Shape::Number),
    ("audio_bytes", Shape::Number),
    ("bound", Shape::Number),
    ("buttons_removed", Shape::Number),
    ("bytes", Shape::Number),
    ("call", Shape::Word),
    ("code", Shape::Code),
    ("cut", Shape::Number),
    ("cut_end", Shape::Word),
    ("depth", Shape::Number),
    ("dimensions", Shape::Number),
    ("driver_holds_pin", Shape::Number),
    (ERROR_TYPE, Shape::Word),
    ("factory_defaults", Shape::Number),
    ("failed", Shape::Word),
    ("failed_at", Shape::Word),
    ("failures_in_a_row", Shape::Number),
    ("freed", Shape::Number),
    ("hold", Shape::Duration),
    ("input_tokens", Shape::Number),
    ("keys", Shape::Number),
    ("kind", Shape::Word),
    ("known", Shape::Number),
    ("looped", Shape::Number),
    ("method", Shape::Word),
    ("ms", Shape::Number),
    ("not_after", Shape::Number),
    ("outcome", Shape::Word),
    ("output_tokens", Shape::Number),
    ("pages", Shape::Number),
    ("pause", Shape::Number),
    ("pictures", Shape::Number),
    ("procedure", Shape::Procedure),
    ("reason", Shape::Word),
    ("recipients_refused", Shape::Number),
    ("refused", Shape::Number),
    ("refused_since_last_line", Shape::Number),
    ("request_bytes", Shape::Number),
    ("requests", Shape::Number),
    ("segments", Shape::Number),
    ("sent", Shape::Number),
    ("since", Shape::Time),
    ("sqlstate", Shape::Code),
    ("started_anew", Shape::Number),
    ("status", Shape::Number),
    ("stream_sequence", Shape::Number),
    ("swept", Shape::Number),
    ("texts", Shape::Number),
    ("took", Shape::Number),
    ("tries", Shape::Number),
    ("values_at_least", Shape::Number),
    ("version", Shape::Version),
    ("wait", Shape::Duration),
];

/// The strings of the fields of [`Shape::Word`].
const WORDS: &[&str] = &[
    // Connect.
    "aborted",
    "already_exists",
    "canceled",
    "data_loss",
    "deadline_exceeded",
    "failed_precondition",
    "internal",
    "invalid_argument",
    "not_found",
    "ok",
    "out_of_range",
    "permission_denied",
    "resource_exhausted",
    "unauthenticated",
    "unavailable",
    "unimplemented",
    "unknown",
    // Outcomes and sides.
    "accepted",
    "answered",
    "cancelled",
    "client",
    "conflict",
    "error",
    "expired",
    "gone",
    "held",
    "not_listed",
    "other",
    "pictures",
    "refused",
    "server",
    "taken",
    "text",
    "too_late",
    "unrecognized",
    // Reasons of the ports.
    "absent",
    "bound",
    "broken",
    "busy",
    "content_filter",
    "cut",
    "declined",
    "denied",
    "destination",
    "encrypted",
    "engine",
    "kind",
    "killed",
    "quota",
    "reach",
    "schema",
    "slow",
    "template",
    "unfit",
    // Where a request to a model failed.
    "body",
    "connection",
    "finish_reason",
    "read",
    "request",
    "size",
    "status",
    // How a cut answer of a model ends; also "unknown".
    "goes_on",
    "repeats",
    // What a driver asked of its store, queue or index when that failed.
    "Ack",
    "Add",
    "Consumer",
    "Create",
    "CreateStream",
    "DeleteMessageBatch",
    "Erase",
    "Export",
    "Fetch",
    "Get",
    "GetCursor",
    "GetObject",
    "List",
    "ListObjectsV2",
    "Publish",
    "PutObject",
    "Query",
    "Read",
    "ReceiveMessage",
    "Restore",
    "SendMessage",
    "Stat",
    "TailLog",
    "Transact",
    // The kinds of an error of the file system, as Rust names them.
    "AlreadyExists",
    "Interrupted",
    "InvalidData",
    "InvalidInput",
    "IsADirectory",
    "NotADirectory",
    "NotFound",
    "Other",
    "PermissionDenied",
    "ReadOnlyFilesystem",
    "StorageFull",
    "TimedOut",
    "Uncategorized",
    "UnexpectedEof",
];

/// The names under which atoom's code logs the text of an error.
const ERROR_FIELDS: &[&str] = &["cause", "err", "error"];

fn digits(s: &str) -> bool {
    (1..=6).contains(&s.len()) && s.bytes().all(|b| b.is_ascii_digit())
}

/// `23505`, `SQLSTATE 23505` or `SQLITE 5`.
fn database_code(s: &str) -> bool {
    if let Some(n) = s.strip_prefix("SQLITE ") {
        return digits(n);
    }
    let s = s.strip_prefix("SQLSTATE ").unwrap_or(s);
    s.len() == 5
        && s.bytes()
            .all(|b| b.is_ascii_digit() || b.is_ascii_uppercase())
}

/// `v1.2.3`, with `-rc.1`, `-alpha`, `-beta` or `-dev` after it, or the pseudo-version of a Go module, and `+dirty`; or
/// `(devel)`: what the Go module takes.
fn version(s: &str) -> bool {
    if s == "(devel)" {
        return true;
    }
    let s = s.strip_suffix("+dirty").unwrap_or(s);
    let s = s.strip_prefix('v').unwrap_or(s);
    let (release, pre) = s.split_once('-').unwrap_or((s, ""));
    let mut parts = release.split('.');
    let three = parts.by_ref().take(3).filter(|p| digits(p)).count() == 3;
    let pre = pre.is_empty()
        || pseudo(pre)
        || ["rc", "alpha", "beta", "dev"].iter().any(|word| {
            pre.strip_prefix(word).is_some_and(|rest| {
                rest.is_empty() || digits(rest.strip_prefix('.').unwrap_or(rest))
            })
        });
    three && parts.next().is_none() && pre
}

/// `[0.]20060102150405-0123456789ab`: the end of a pseudo-version.
fn pseudo(s: &str) -> bool {
    let s = match s.split_once('.') {
        Some((n, rest)) if !n.is_empty() && n.bytes().all(|b| b.is_ascii_digit()) => rest,
        _ => s,
    };
    s.split_once('-').is_some_and(|(time, commit)| {
        time.len() == 14
            && time.bytes().all(|b| b.is_ascii_digit())
            && commit.len() == 12
            && commit
                .bytes()
                .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
    })
}

fn name(s: &str, first: fn(&u8) -> bool, rest: fn(u8) -> bool) -> bool {
    s.len() <= 68 && s.as_bytes().first().is_some_and(first) && s.bytes().all(rest)
}

/// `atoom.<package>...<Name>Service/<Method>`.
fn procedure(s: &str) -> bool {
    let Some((service, method)) = s.split_once('/') else {
        return false;
    };
    let camel = |s: &str| name(s, u8::is_ascii_uppercase, |b| b.is_ascii_alphabetic());
    let mut parts: Vec<&str> = service.split('.').collect();
    let Some(service) = parts.pop() else {
        return false;
    };
    camel(method)
        && camel(service)
        && service.ends_with("Service")
        && parts.first() == Some(&"atoom")
        && (2..=6).contains(&parts.len())
        && parts[1..].iter().all(|p| {
            name(p, u8::is_ascii_lowercase, |b| {
                b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'_'
            })
        })
}

fn number(s: &str) -> bool {
    !s.is_empty() && s.parse::<f64>().is_ok_and(f64::is_finite)
}

/// What a duration prints in Rust and in Go: numbers, each with a unit.
fn duration(mut s: &str) -> bool {
    if s.is_empty() || s.len() > 32 {
        return false;
    }
    while !s.is_empty() {
        let end = s
            .find(|c: char| !c.is_ascii_digit() && c != '.')
            .unwrap_or(0);
        let (value, rest) = s.split_at(end);
        let Some(unit) = ["ns", "us", "µs", "ms", "s", "m", "h"]
            .iter()
            .find(|u| rest.starts_with(**u))
        else {
            return false;
        };
        if !number(value) {
            return false;
        }
        s = &rest[unit.len()..];
    }
    true
}

/// `2006-01-02T15:04:05[.999]Z` or with an offset.
fn time(s: &str) -> bool {
    let form = |s: &str, form: &str| {
        s.len() == form.len()
            && s.bytes().zip(form.bytes()).all(|(a, f)| match f {
                b'0' => a.is_ascii_digit(),
                _ => a == f,
            })
    };
    let Some((head, mut rest)) = s.split_at_checked(19) else {
        return false;
    };
    if !form(head, "0000-00-00T00:00:00") {
        return false;
    }
    if let Some(fraction) = rest.strip_prefix('.') {
        let end = fraction
            .find(|c: char| !c.is_ascii_digit())
            .unwrap_or(fraction.len());
        if !(1..=9).contains(&end) {
            return false;
        }
        rest = &fraction[end..];
    }
    rest == "Z" || (rest.len() == 6 && (form(&rest[1..], "00:00") && rest.starts_with(['+', '-'])))
}

impl Shape {
    /// Whether a field of this shape may carry the string `v`.
    fn allows(self, v: &str) -> bool {
        match self {
            Self::Number => false,
            Self::Word => WORDS.contains(&v),
            Self::Code => WORDS.contains(&v) || database_code(v),
            Self::Procedure => procedure(v),
            Self::Version => version(v),
            Self::Duration => duration(v),
            Self::Time => time(v),
        }
    }
}

/// The one word that says what an error was: the code word of Connect, or `other`.
fn error_type(e: &(dyn StdError + 'static)) -> &'static str {
    let mut next = Some(e);
    while let Some(e) = next {
        if let Some(c) = e.downcast_ref::<ConnectError>() {
            return c.code.as_str();
        }
        next = e.source();
    }
    "other"
}

/// The message and the allowed fields of an event.
#[derive(Default)]
struct Kept {
    message: Option<String>,
    fields: Vec<(&'static str, AnyValue)>,
}

impl Kept {
    /// A name is kept once: the first stands.
    fn add(&mut self, name: &'static str, value: AnyValue) {
        if !self.fields.iter().any(|(n, _)| *n == name) {
            self.fields.push((name, value));
        }
    }

    fn shape(field: &Field) -> Option<Shape> {
        FIELDS
            .iter()
            .find(|(n, _)| *n == field.name())
            .map(|(_, s)| *s)
    }

    fn number(&mut self, field: &Field, value: AnyValue) {
        if Self::shape(field).is_some() {
            self.add(field.name(), value);
        }
    }

    fn text(&mut self, field: &Field, value: &str) {
        if ERROR_FIELDS.contains(&field.name()) {
            // The text of an error: only that there was one is sent.
            if !value.is_empty() {
                self.add(ERROR_TYPE, "other".into());
            }
        } else if Self::shape(field).is_some_and(|s| s.allows(value)) {
            self.add(field.name(), value.to_owned().into());
        }
    }
}

impl Visit for Kept {
    fn record_i64(&mut self, field: &Field, value: i64) {
        self.number(field, value.into());
    }

    fn record_u64(&mut self, field: &Field, value: u64) {
        self.number(field, i64::try_from(value).unwrap_or(i64::MAX).into());
    }

    fn record_f64(&mut self, field: &Field, value: f64) {
        self.number(field, value.into());
    }

    fn record_bool(&mut self, field: &Field, value: bool) {
        self.number(field, value.into());
    }

    fn record_str(&mut self, field: &Field, value: &str) {
        if field.name() == "message" {
            self.message = Some(value.to_owned());
        } else {
            self.text(field, value);
        }
    }

    fn record_bytes(&mut self, _field: &Field, _value: &[u8]) {}

    fn record_error(&mut self, _field: &Field, value: &(dyn StdError + 'static)) {
        self.add(ERROR_TYPE, error_type(value).into());
    }

    fn record_debug(&mut self, field: &Field, value: &dyn fmt::Debug) {
        if field.name() == "message" {
            self.message = Some(format!("{value:?}"));
        } else if Self::shape(field).is_some() || ERROR_FIELDS.contains(&field.name()) {
            self.text(field, &format!("{value:?}"));
        }
    }
}

/// The layer that sends a filtered copy of the events. A main adds it to its subscriber, beside the layer that writes stderr. It
/// sends every level it sees: the main puts a filter of levels on it, or on the whole subscriber.
#[derive(Debug)]
pub struct LogLayer {
    pub(crate) logger: SdkLogger,
    /// The crates of the main whose events are sent, beside atoom's.
    pub(crate) targets: Vec<String>,
    /// Counts the lines given to the library.
    pub(crate) reporter: Arc<Reporter>,
}

impl LogLayer {
    fn sends(&self, target: &str) -> bool {
        // This crate's own faults stay on stderr.
        if target.starts_with("atoom_otel::report") {
            return false;
        }
        let root = target.split("::").next().unwrap_or(target);
        root.starts_with("atoom_") || self.targets.iter().any(|t| t == root)
    }
}

impl<S: Subscriber> Layer<S> for LogLayer {
    fn on_event(&self, event: &Event<'_>, _context: Context<'_, S>) {
        let meta = event.metadata();
        if !self.sends(meta.target()) {
            return;
        }
        let mut kept = Kept::default();
        event.record(&mut kept);
        let (severity, word) = match *meta.level() {
            Level::ERROR => (Severity::Error, "ERROR"),
            Level::WARN => (Severity::Warn, "WARN"),
            Level::INFO => (Severity::Info, "INFO"),
            Level::DEBUG => (Severity::Debug, "DEBUG"),
            Level::TRACE => (Severity::Trace, "TRACE"),
        };
        // The library takes the trace and span id from the context of the call that runs.
        let mut record = self.logger.create_log_record();
        record.set_timestamp(SystemTime::now());
        record.set_severity_number(severity);
        record.set_severity_text(word);
        if let Some(message) = kept.message {
            record.set_body(message.into());
        }
        for (name, value) in kept.fields {
            record.add_attribute(Key::from_static_str(name), value);
        }
        self.reporter.emitted();
        self.logger.emit(record);
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn the_table_is_the_file() {
        let shape = |s: &Shape| format!("{s:?}").to_lowercase();
        let mut lines: Vec<String> = FIELDS
            .iter()
            .map(|(n, s)| format!("field {n} {}", shape(s)))
            .collect();
        lines.sort();
        let mut words: Vec<String> = WORDS.iter().map(|w| format!("word {w}")).collect();
        words.sort();
        words.dedup();
        lines.extend(words);
        let file: Vec<&str> = include_str!("../testdata/fields.txt")
            .lines()
            .filter(|l| !l.starts_with('#'))
            .collect();
        assert_eq!(lines, file);
    }

    #[test]
    fn shapes() {
        let yes = [
            (Shape::Procedure, "atoom.store.v1alpha1.ItemService/Get"),
            (Shape::Version, "v1.2.3"),
            (Shape::Version, "0.37.0-rc.1"),
            (Shape::Version, "(devel)"),
            (Shape::Version, "v0.0.0-20261229101112-0123456789ab+dirty"),
            (Shape::Duration, "1.5s"),
            (Shape::Duration, "1h2m3.5s"),
            (Shape::Time, "2026-01-02T15:04:05Z"),
            (Shape::Time, "2026-01-02T15:04:05.25+01:00"),
            (Shape::Word, "not_found"),
            (Shape::Word, "NotFound"),
            (Shape::Code, "not_found"),
            (Shape::Code, "40P01"),
            (Shape::Code, "SQLSTATE 23505"),
            (Shape::Code, "SQLITE 5"),
        ];
        for (shape, v) in yes {
            assert!(shape.allows(v), "{shape:?} {v}");
        }
        let no = [
            (Shape::Procedure, "atoom.store.v1alpha1.ItemService/Get?x"),
            (Shape::Procedure, "other.ItemService/Get"),
            (Shape::Version, "1.2"),
            (Shape::Version, "1.2.3-secret"),
            (Shape::Duration, "s"),
            (Shape::Duration, "1 s"),
            (Shape::Time, "yesterday"),
            (Shape::Number, "1"),
            (Shape::Word, "a text"),
            (Shape::Word, "23505"),
            (Shape::Code, "a text"),
            (Shape::Code, "SQLSTATE 235051"),
            (Shape::Code, "SQLITE full"),
        ];
        for (shape, v) in no {
            assert!(!shape.allows(v), "{shape:?} {v}");
        }
    }

    /// atoom's code logs constant messages: a message put together would take its values to the collector.
    #[test]
    fn every_message_of_atoom_is_constant() {
        let root = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("..");
        if !root.join("go.work").exists() {
            return; // not in its repository
        }
        let mut found = Vec::new();
        let mut seen = 0;
        let mut directories = vec![root];
        while let Some(directory) = directories.pop() {
            for entry in std::fs::read_dir(directory).unwrap().map(Result::unwrap) {
                let path = entry.path();
                let name = entry.file_name().to_string_lossy().into_owned();
                if entry.file_type().unwrap().is_dir() {
                    if !(name.starts_with('.')
                        || ["target", "gen", "node_modules"].contains(&&*name))
                    {
                        directories.push(path);
                    }
                } else if name.ends_with(".rs") {
                    let source = std::fs::read_to_string(&path).unwrap();
                    seen += scan(&source, &path.display().to_string(), &mut found);
                }
            }
        }
        assert!(seen > 30, "the scan found {seen} lines of the log");
        assert_eq!(found, Vec::<String>::new(), "a message with a value in it");
    }

    /// The calls of the macros of `tracing` in a source; those whose message holds a value are added to `found`.
    fn scan(source: &str, file: &str, found: &mut Vec<String>) -> usize {
        let mut seen = 0;
        for level in ["error", "warn", "info", "debug", "trace"] {
            let open = format!("tracing::{level}!(");
            for (at, _) in source.match_indices(&open) {
                let message = message(&source[at + open.len()..]);
                let Some(message) = message else { continue };
                seen += 1;
                if message.contains('{') {
                    found.push(format!("{file}: {message}"));
                }
            }
        }
        seen
    }

    /// The first string that is an argument of its own, not the value of a field.
    fn message(args: &str) -> Option<&str> {
        let (mut depth, mut start_of_argument) = (0_usize, true);
        let mut chars = args.char_indices();
        while let Some((at, c)) = chars.next() {
            match c {
                '"' => {
                    let mut end = None;
                    while let Some((i, c)) = chars.next() {
                        match c {
                            '\\' => {
                                chars.next();
                            }
                            '"' => {
                                end = Some(i);
                                break;
                            }
                            _ => {}
                        }
                    }
                    if depth == 0 && start_of_argument {
                        return Some(&args[at + 1..end?]);
                    }
                    start_of_argument = false;
                }
                '(' | '[' | '{' => {
                    depth += 1;
                    start_of_argument = false;
                }
                ')' | ']' | '}' => depth = depth.checked_sub(1)?,
                ',' if depth == 0 => start_of_argument = true,
                c if c.is_whitespace() => {}
                _ => start_of_argument = false,
            }
        }
        None
    }

    #[test]
    fn the_scan_reads_messages() {
        assert_eq!(message(r#""a {x}")"#), Some("a {x}"));
        assert_eq!(
            message(r#"error = %format!("{e:#}"), "kept")"#),
            Some("kept")
        );
        assert_eq!(message(r"code = e.code.as_str())"), None);
    }
}
