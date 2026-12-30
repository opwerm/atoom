//! The age of something in a process that may stand still, so that what has a limit is not used past it. The Go twin is the package
//! `atoom.id/common/age`.
//!
//! [`Instant`] does not advance while a process is frozen (AWS Lambda, between two calls) or a machine sleeps. [`SystemTime`] does,
//! but it can be set back. Neither alone is safe for a limit.

use std::time::{Duration, Instant, SystemTime};

/// A moment, by both clocks.
#[derive(Clone, Copy, Debug)]
pub struct Moment {
    /// The wall clock.
    pub wall: SystemTime,
    /// The monotonic clock; none for a moment of a clock that a host gave, which then decides alone.
    pub mono: Option<Instant>,
}

impl Moment {
    /// This moment, by both clocks.
    #[must_use]
    pub fn now() -> Self {
        Self {
            wall: SystemTime::now(),
            mono: Some(Instant::now()),
        }
    }

    /// A moment of a clock that a host gave.
    #[must_use]
    pub fn of_wall(wall: SystemTime) -> Self {
        Self { wall, mono: None }
    }

    /// How old `then` is at `self`: the longer of the two ages. A wall clock that reads before `then` was set back: the age is not
    /// known and is [`Duration::MAX`], past every limit. Read `self` after `then` was stored (under the same lock).
    #[must_use]
    pub fn age_of(&self, then: Moment) -> Duration {
        let Ok(wall) = self.wall.duration_since(then.wall) else {
            return Duration::MAX;
        };
        match (self.mono, then.mono) {
            (Some(now), Some(then)) => wall.max(now.saturating_duration_since(then)),
            _ => wall,
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn the_age_of_a_process_that_stood_still() {
        let then = Moment::now();
        let mono = then.mono.unwrap();
        let minute = Duration::from_secs(60);
        let at = |wall, mono| Moment {
            wall,
            mono: Some(mono),
        };
        // It ran: both clocks moved.
        assert_eq!(at(then.wall + minute, mono + minute).age_of(then), minute);
        // It was frozen: the wall clock moved alone.
        assert_eq!(at(then.wall + minute, mono).age_of(then), minute);
        // The wall clock was set back, a little or past the start.
        assert_eq!(at(then.wall, mono + minute).age_of(then), minute);
        assert_eq!(at(then.wall - minute, mono).age_of(then), Duration::MAX);
        // A host's clock decides alone.
        let host = Moment::of_wall(then.wall);
        assert_eq!(Moment::of_wall(then.wall + minute).age_of(host), minute);
    }
}
