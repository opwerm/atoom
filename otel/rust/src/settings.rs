//! The settings are the standard environment variables of OpenTelemetry. The Rust libraries read none of those that switch a signal
//! off, and send to localhost when no address is set, so an exporter is made only for a signal that these functions say is on. Every
//! error names the variable and never its value: an address can hold a secret.

use std::time::Duration;

use http::Uri;

use crate::Error;

const PREFIX: &str = "OTEL_EXPORTER_OTLP_";

/// The time limit of one request, when `OTEL_EXPORTER_OTLP_TIMEOUT` is not set.
pub(crate) const TIMEOUT: Duration = Duration::from_secs(10);

/// What reads a variable.
pub(crate) type Getenv<'a> = &'a dyn Fn(&str) -> Option<String>;

/// A file that a variable names, with the name of the variable for an error.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct File {
    pub(crate) path: String,
    pub(crate) variable: String,
}

/// Where one signal is sent.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct Target {
    /// The full address of the requests.
    pub(crate) endpoint: Uri,
    pub(crate) timeout: Duration,
    pub(crate) ca: Option<File>,
    /// The client's certificate and its key.
    pub(crate) identity: Option<(File, File)>,
}

/// The settings of the three signals: `None` is a signal that is not sent.
#[derive(Debug, Default, PartialEq, Eq)]
pub(crate) struct Settings {
    pub(crate) disabled: bool,
    pub(crate) logs: Option<Target>,
    pub(crate) metrics: Option<Target>,
    pub(crate) traces: Option<Target>,
}

/// An empty variable is not set.
fn set(getenv: Getenv<'_>, name: &str) -> Option<String> {
    getenv(name).filter(|v| !v.is_empty())
}

/// Reads the variables. `allow_plain` lets an address with `http` name a host that is not loopback.
pub(crate) fn read(getenv: Getenv<'_>, allow_plain: bool) -> Result<Settings, Error> {
    // The specification: only "true", in any case, is true.
    if set(getenv, "OTEL_SDK_DISABLED").is_some_and(|v| v.eq_ignore_ascii_case("true")) {
        return Ok(Settings {
            disabled: true,
            ..Settings::default()
        });
    }
    // The base address is checked also when every signal has its own.
    address(getenv, &format!("{PREFIX}ENDPOINT"))?;
    Ok(Settings {
        disabled: false,
        logs: target(getenv, "LOGS", allow_plain)?,
        metrics: target(getenv, "METRICS", allow_plain)?,
        traces: target(getenv, "TRACES", allow_plain)?,
    })
}

fn target(getenv: Getenv<'_>, signal: &str, allow_plain: bool) -> Result<Option<Target>, Error> {
    let on = exporter_on(getenv, signal)?;
    if let Some((value, from)) = first(getenv, signal, "PROTOCOL")
        && value != "http/protobuf"
    {
        return Err(Error::new(format!(
            "{from} is http/protobuf: no other protocol is built in"
        )));
    }
    // The address of the signal is used as it is; the base address gets the path of the signal.
    let mut name = format!("{PREFIX}{signal}_ENDPOINT");
    let endpoint = match address(getenv, &name)? {
        Some(uri) => Some(uri),
        None => {
            name = format!("{PREFIX}ENDPOINT");
            match address(getenv, &name)? {
                Some(base) => Some(joined(&base, signal, &name)?),
                None => None,
            }
        }
    };
    let Some(endpoint) = endpoint.filter(|_| on) else {
        return Ok(None);
    };
    let https = endpoint.scheme_str() == Some("https");
    if !https && !allow_plain && !endpoint.host().is_some_and(loopback) {
        return Err(Error::new(format!(
            "{name}: http to a host that is not loopback needs the main's leave (Options::allow_plain_http)"
        )));
    }
    let timeout = match first(getenv, signal, "TIMEOUT") {
        None => TIMEOUT,
        Some((value, from)) => match value.parse::<u64>() {
            Ok(ms) if ms > 0 && ms <= 3_600_000 => Duration::from_millis(ms),
            _ => {
                return Err(Error::new(format!(
                    "{from} is a number of milliseconds above 0"
                )));
            }
        },
    };
    let file = |(path, variable)| File { path, variable };
    let ca = first(getenv, signal, "CERTIFICATE").map(file);
    // A client certificate is a pair: that of the signal, else the general one.
    let mut identity = None;
    for prefix in [format!("{PREFIX}{signal}_"), PREFIX.to_owned()] {
        let cert = format!("{prefix}CLIENT_CERTIFICATE");
        let key = format!("{prefix}CLIENT_KEY");
        match (set(getenv, &cert), set(getenv, &key)) {
            (None, None) => continue,
            (Some(c), Some(k)) => {
                identity = Some((file((c, cert)), file((k, key))));
                break;
            }
            _ => return Err(Error::new(format!("{cert} and {key} are set together"))),
        }
    }
    if !https && let Some(set) = ca.as_ref().or(identity.as_ref().map(|i| &i.0)) {
        return Err(Error::new(format!(
            "{} is set, and the address of {} is http",
            set.variable,
            signal.to_lowercase()
        )));
    }
    Ok(Some(Target {
        endpoint,
        timeout,
        ca,
        identity,
    }))
}

/// `OTEL_EXPORTER_OTLP_<signal>_<what>`, else `OTEL_EXPORTER_OTLP_<what>`, with the name that gave it.
fn first(getenv: Getenv<'_>, signal: &str, what: &str) -> Option<(String, String)> {
    [
        format!("{PREFIX}{signal}_{what}"),
        format!("{PREFIX}{what}"),
    ]
    .into_iter()
    .find_map(|name| set(getenv, &name).map(|v| (v, name)))
}

/// `OTEL_<signal>_EXPORTER`. Logs and metrics are on unless it is `none`. Traces are on only when it is `otlp`: the specification
/// makes `otlp` the default, and atoom does not.
fn exporter_on(getenv: Getenv<'_>, signal: &str) -> Result<bool, Error> {
    let name = format!("OTEL_{signal}_EXPORTER");
    match set(getenv, &name) {
        None => Ok(signal != "TRACES"),
        Some(v) if v.eq_ignore_ascii_case("otlp") => Ok(true),
        Some(v) if v.eq_ignore_ascii_case("none") => Ok(false),
        Some(_) => Err(Error::new(format!("{name} is otlp or none"))),
    }
}

/// An address, `None` when the variable is not set.
fn address(getenv: Getenv<'_>, name: &str) -> Result<Option<Uri>, Error> {
    let Some(value) = set(getenv, name) else {
        return Ok(None);
    };
    let refuse = |what: &str| Err(Error::new(format!("{name} {what}")));
    if value.contains(['?', '#']) {
        return refuse("holds no query or fragment");
    }
    let Ok(uri) = value.parse::<Uri>() else {
        return refuse("cannot be read as an address");
    };
    if !matches!(uri.scheme_str(), Some("http" | "https")) {
        return refuse("is an http or https address");
    }
    if uri.authority().is_some_and(|a| a.as_str().contains('@')) {
        return refuse("holds no user or password");
    }
    if uri.host().is_none_or(str::is_empty) {
        return refuse("names no host");
    }
    Ok(Some(uri))
}

fn joined(base: &Uri, signal: &str, name: &str) -> Result<Uri, Error> {
    let base = base.to_string();
    format!(
        "{}/v1/{}",
        base.trim_end_matches('/'),
        signal.to_lowercase()
    )
    .parse()
    .map_err(|_| Error::new(format!("{name} cannot be read as an address")))
}

/// Whether the host is `localhost` or a loopback address. A name is checked again at the address it resolves to (`client`).
fn loopback(host: &str) -> bool {
    host == "localhost"
        || host
            .trim_start_matches('[')
            .trim_end_matches(']')
            .parse::<std::net::IpAddr>()
            .is_ok_and(|ip| ip.is_loopback())
}
