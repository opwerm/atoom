//! A duration that a person writes in a flag, a file or a variable: what Go's `time.ParseDuration` takes, so that one setting is
//! written one way in both languages, negative ones aside. Both are held to `common/testdata/durations.json`. A fraction finer
//! than a nanosecond may round differently in the two.
//!
//! What `0` means is the setting's: where it has a default, `0` is the same as not written.

use std::time::Duration;

/// The units, and their length in nanoseconds. A unit that is the start of another stands after it.
const UNITS: [(&str, u64); 8] = [
    ("ns", 1),
    ("us", 1_000),
    ("µs", 1_000),
    ("μs", 1_000),
    ("ms", 1_000_000),
    ("s", 1_000_000_000),
    ("m", 60_000_000_000),
    ("h", 3_600_000_000_000),
];

/// The text is not a duration.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Error;

impl std::fmt::Display for Error {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("not a duration such as 200ms, 30s, 5m or 1h30m")
    }
}

impl std::error::Error for Error {}

/// Reads a duration: `0`, or numbers that each have a unit (`ns`, `us`, `ms`, `s`, `m`, `h`), such as `30s`, `1h30m` or `1.5h`.
///
/// # Errors
///
/// For anything else, a negative duration (`-0` is zero), and one above the largest of Go (about 290 years).
pub fn parse(text: &str) -> Result<Duration, Error> {
    let negative = text.starts_with('-');
    let mut rest = text.strip_prefix(['+', '-']).unwrap_or(text);
    if rest == "0" {
        return Ok(Duration::ZERO);
    }
    if rest.is_empty() {
        return Err(Error);
    }
    let digits = |s: &str| s.find(|c: char| !c.is_ascii_digit()).unwrap_or(s.len());
    let mut total: u128 = 0;
    while !rest.is_empty() {
        let (whole, after) = rest.split_at(digits(rest));
        let (fraction, after) = match after.strip_prefix('.') {
            Some(a) => a.split_at(digits(a)),
            None => ("", after),
        };
        if whole.is_empty() && fraction.is_empty() {
            return Err(Error);
        }
        let (name, length) = UNITS
            .iter()
            .find(|(name, _)| after.starts_with(name))
            .ok_or(Error)?;
        let length = u128::from(*length);
        let whole: u128 = if whole.is_empty() {
            0
        } else {
            u128::from(whole.parse::<u64>().map_err(|_| Error)?)
        };
        // Eighteen digits of a fraction are below a nanosecond of an hour; further ones say nothing.
        let fraction = &fraction[..fraction.len().min(18)];
        let part = if fraction.is_empty() {
            0
        } else {
            fraction.parse::<u128>().map_err(|_| Error)? * length
                / 10_u128.pow(u32::try_from(fraction.len()).map_err(|_| Error)?)
        };
        total += whole * length + part;
        if total > i64::MAX.unsigned_abs().into() {
            return Err(Error);
        }
        rest = &after[name.len()..];
    }
    if negative && total != 0 {
        return Err(Error);
    }
    u64::try_from(total)
        .map(Duration::from_nanos)
        .map_err(|_| Error)
}

#[cfg(test)]
mod tests {
    use super::*;

    /// The cases that the Go twin reads too.
    #[test]
    fn the_shared_cases() {
        let doc: serde_json::Value =
            serde_json::from_str(include_str!("../testdata/durations.json")).unwrap();
        let cases = doc["cases"].as_array().unwrap();
        assert!(!cases.is_empty());
        for case in cases {
            let text = case["text"].as_str().unwrap();
            let want = case["ns"].as_u64().map(Duration::from_nanos);
            assert_eq!(parse(text).ok(), want, "{text:?}");
        }
    }
}
