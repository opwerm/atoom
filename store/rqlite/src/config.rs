//! The settings of the driver, the duration syntax of its flags, and (feature `cli`) the flags themselves.
//!
//! [`Settings::new`] is the library's way in; the flags are for a main, ours or a host's, that reads them: a host adds them to its own
//! command line with [`flags`] and reads them with [`Settings::from_matches`].

use std::time::Duration;

use anyhow::Context;
#[cfg(feature = "cli")]
use clap::{Arg, ArgMatches, Command};

use crate::client::Rq;
use crate::service::Driver;
use crate::sql::Ns;

/// Adds the driver's flags to the command line. They are global, so `store-rqlite serve --namespace
/// durable` and `store-rqlite --namespace durable serve` both work.
#[cfg(feature = "cli")]
pub fn flags(cmd: Command) -> Command {
    // planned: TLS and auth for the rqlite client
    let global = |a: Arg| a.global(true);
    cmd.arg(global(
        Arg::new("rqlite-url")
            .long("rqlite-url")
            .value_name("URL")
            .help("rqlite's client API, http://HOST:PORT (plain, or with basic authentication)"),
    ))
    .arg(global(
        Arg::new("namespace")
            .long("namespace")
            .value_name("NS")
            .value_parser(["durable", "temp"])
            .help("The port this driver serves: durable or temp"),
    ))
    .arg(global(
        Arg::new("sweep-interval")
            .long("sweep-interval")
            .value_name("DURATION")
            .default_value("30s")
            .help("How often the leader's driver frees expired items, e.g. 30s"),
    ))
    .arg(global(
        Arg::new("changelog-retention")
            .long("changelog-retention")
            .value_name("DURATION")
            .default_value("1h")
            .help("How long change-log rows are kept, e.g. 1h; at most 168h. A watcher that was away longer lists again"),
    ))
    .arg(global(
        Arg::new("allow-restore")
            .long("allow-restore")
            .action(clap::ArgAction::SetTrue)
            .help("Serve Restore, which writes items at the versions they had. Whoever reaches the socket can then name a version: turn it on for a restore or a move"),
    ))
    .arg(global(
        Arg::new("export-max-duration")
            .long("export-max-duration")
            .value_name("DURATION")
            .default_value("1h")
            .help("The longest one Export may take, e.g. 1h: a longer one is ended and its copy dropped"),
    ))
    .arg(global(
        Arg::new("basic-auth-file")
            .long("basic-auth-file")
            .value_name("FILE")
            .help("A file holding user:password for rqlite's basic authentication"),
    ))
}

/// What the flags say.
pub struct Settings {
    /// The driver over rqlite.
    pub driver: Driver,
    /// `--sweep-interval`.
    pub sweep_interval: Duration,
    /// `--changelog-retention`.
    pub retention: Duration,
}

impl Settings {
    /// The settings for the rqlite node at `url` (`http://HOST:PORT`) and the namespace `namespace` (`durable` or `temp`), with the
    /// credentials `basic_auth` (`user:password`, one line, taken as it is) when rqlite asks for authentication.
    ///
    /// # Errors
    ///
    /// For a bad URL or namespace, or a retention above [`MAX_RETENTION`] (the message begins `--changelog-retention`). The error never
    /// shows a credential.
    pub fn new(
        url: &str,
        namespace: &str,
        basic_auth: Option<&str>,
        sweep_interval: Duration,
        retention: Duration,
    ) -> anyhow::Result<Self> {
        Ok(Self {
            driver: Driver::new(Rq::new(url, basic_auth)?, Ns::new(namespace)?),
            sweep_interval: or_default(sweep_interval, DEFAULT_SWEEP_INTERVAL),
            // The message names the flag, as it did when this code lived in sluis: the operator reads it at start.
            retention: check_retention(or_default(retention, DEFAULT_RETENTION))
                .context("--changelog-retention")?,
        })
    }

    /// Reads the flags of [`flags`].
    ///
    /// # Errors
    ///
    /// For a missing or malformed flag, or an unreadable credential file. The error names the
    /// flag, never its value.
    #[cfg(feature = "cli")]
    pub fn from_matches(m: &ArgMatches) -> anyhow::Result<Self> {
        let get = |name: &str| m.get_one::<String>(name).cloned();
        let url = get("rqlite-url").context("--rqlite-url is required")?;
        let ns = get("namespace").context("--namespace is required")?;
        let auth = match get("basic-auth-file") {
            Some(path) => Some(
                atoom_common::secretfile::read(&path)
                    .map_err(anyhow::Error::from)
                    .and_then(|s| String::from_utf8(s).map_err(|_| anyhow::anyhow!("not text")))
                    .context("--basic-auth-file")?,
            ),
            None => None,
        };
        let duration = |name: &str| -> anyhow::Result<Duration> {
            parse_duration(&get(name).unwrap_or_default()).with_context(|| format!("--{name}"))
        };
        let mut settings = Self::new(
            &url,
            &ns,
            auth.as_deref(),
            duration("sweep-interval")?,
            duration("changelog-retention")?,
        )?;
        settings.driver = settings
            .driver
            .with_allow_restore(m.get_flag("allow-restore"))
            .with_export_max_duration(or_default(
                duration("export-max-duration")?,
                crate::export::DEFAULT_MAX_DURATION,
            ));
        Ok(settings)
    }
}

/// The time between two sweeps when none is said.
const DEFAULT_SWEEP_INTERVAL: Duration = Duration::from_secs(30);

/// How long the change log keeps a row when nothing is said.
const DEFAULT_RETENTION: Duration = Duration::from_secs(3600);

/// The longest the change log is kept (store/docs/store-port.md "The change log").
pub const MAX_RETENTION: Duration = Duration::from_secs(7 * 24 * 3600);

/// A retention of the change log within the maximum.
///
/// # Errors
///
/// For a retention above [`MAX_RETENTION`]: a longer log is storage nobody asked for.
pub fn check_retention(d: Duration) -> anyhow::Result<Duration> {
    anyhow::ensure!(d <= MAX_RETENTION, "at most 168h");
    Ok(d)
}

/// A duration as every setting writes one ([`atoom_common::duration`]), such as `200ms`, `30s` or
/// `1h30m`. `0` is taken: where a setting has a default it means the default.
///
/// # Errors
///
/// For anything else.
pub fn parse_duration(text: &str) -> anyhow::Result<Duration> {
    Ok(atoom_common::duration::parse(text)?)
}

/// `d`, or `default` when it is zero: a setting that says 0 is one that says nothing.
fn or_default(d: Duration, default: Duration) -> Duration {
    if d.is_zero() { default } else { d }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn the_retention_of_the_log_is_at_most_seven_days() {
        assert_eq!(
            check_retention(parse_duration("1h").unwrap()).unwrap(),
            Duration::from_secs(3600)
        );
        assert!(check_retention(parse_duration("168h").unwrap()).is_ok());
        assert!(check_retention(parse_duration("169h").unwrap()).is_err());
    }

    #[test]
    fn a_retention_above_the_maximum_is_refused_and_the_message_names_the_flag() {
        let new = |retention: &str| {
            Settings::new(
                "http://127.0.0.1:1",
                "durable",
                None,
                Duration::from_secs(30),
                parse_duration(retention).unwrap(),
            )
        };
        assert!(new("168h").is_ok());
        let Err(e) = new("169h") else {
            panic!("169h must be refused")
        };
        assert_eq!(format!("{e:#}"), "--changelog-retention: at most 168h");
    }

    #[cfg(feature = "cli")]
    #[test]
    fn the_retention_flag_is_an_hour_by_default() {
        let cmd = flags(clap::Command::new("t"));
        let m = cmd
            .try_get_matches_from([
                "t",
                "--rqlite-url",
                "http://127.0.0.1:1",
                "--namespace",
                "durable",
            ])
            .unwrap();
        assert_eq!(
            m.get_one::<String>("changelog-retention")
                .map(String::as_str),
            Some("1h")
        );
    }

    #[cfg(feature = "cli")]
    #[test]
    fn restore_is_off_until_its_flag_is_given() {
        for (more, want) in [(&[][..], false), (&["--allow-restore"][..], true)] {
            let args = [
                "t",
                "--rqlite-url",
                "http://127.0.0.1:1",
                "--namespace",
                "temp",
            ];
            let m = flags(clap::Command::new("t"))
                .try_get_matches_from(args.iter().chain(more))
                .unwrap();
            let s = Settings::from_matches(&m).unwrap();
            assert_eq!(s.driver.allows_restore(), want);
        }
    }

    #[test]
    fn durations() {
        assert_eq!(parse_duration("200ms").unwrap(), Duration::from_millis(200));
        assert_eq!(parse_duration("30s").unwrap(), Duration::from_secs(30));
        assert_eq!(parse_duration("5m").unwrap(), Duration::from_secs(300));
        assert_eq!(parse_duration("24h").unwrap(), Duration::from_secs(86_400));
        assert_eq!(parse_duration("1h30m").unwrap(), Duration::from_secs(5400));
        for bad in ["", "s", "30", "30x", "-1s", "1 s"] {
            assert!(parse_duration(bad).is_err(), "{bad:?}");
        }
    }

    #[test]
    fn zero_is_the_default() {
        let zero = parse_duration("0s").unwrap();
        let s = Settings::new("http://127.0.0.1:1", "durable", None, zero, zero).unwrap();
        assert_eq!(s.sweep_interval, DEFAULT_SWEEP_INTERVAL);
        assert_eq!(s.retention, DEFAULT_RETENTION);
    }
}
