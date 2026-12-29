//! `source-credential`: the thin main of the credential driver of the source port.
//!
//! ```text
//! source-credential serve --socket P [--dir DIR]   # DIR defaults to $CREDENTIALS_DIRECTORY
//! source-credential check [--dir DIR]              # opens DIR and reads every credential in it, printing no value
//! source-credential version                          # and --version
//! ```
//!
//! The socket is guarded (`docs/socket-guard.md`): its mode is 0600 and it admits the callers of this process's uid, unless `serve` is
//! given the guard flags `--allow-uid UID` (repeatable), `--allow-any-uid`, `--socket-gid GID` and `--socket-mode MODE`. A caller
//! outside the set is refused with the reason `caller`. `version` prints the version of the build.
//!
//! `serve` opens the directory (no directory, no service), serves the source contract on the UNIX socket P (mode 0600: the owner of
//! the process is the only caller) until SIGINT or SIGTERM. `check` opens the directory by the rules of `serve` and reads every
//! credential in it by the rules of a `Read`, so that a directory systemd made in a way the driver refuses is found here and not by
//! the first call; it exits 3 when the directory cannot be served.
//!
//! `serve` has telemetry (`atoom-otel`): **nothing leaves the machine unless an address is set** in the standard variables of
//! OpenTelemetry. `--metrics HOST:PORT|unix:PATH` gives the metrics to be read, and `--otel-allow-plain-http` lets an `http`
//! address name a host that is not loopback. Neither a name nor a value of a credential is sent or counted.

use std::path::PathBuf;
use std::process::ExitCode;

use anyhow::{Context, bail};
use atoom_socket::cli::{self, GuardArgs};
use atoom_source_credential::Dir;
use atoom_source_credential::service::Service;
use clap::{Arg, Args as _, Command, FromArgMatches as _, value_parser};

fn command() -> Command {
    let dir = || {
        Arg::new("dir")
            .long("dir")
            .value_name("DIR")
            .value_parser(value_parser!(PathBuf))
            .help("The credentials directory; default $CREDENTIALS_DIRECTORY")
    };
    Command::new("source-credential")
        .version(atoom_socket::VERSION)
        .about("The credential driver of the source port")
        .subcommand_required(true)
        .subcommand(cli::version_command())
        .subcommand(
            atoom_otel::Args::augment_args(GuardArgs::augment_args(Command::new("serve")))
                .about("Serve the source contract on a UNIX socket")
                .arg(
                    Arg::new("socket")
                        .long("socket")
                        .value_name("PATH")
                        .required(true)
                        .value_parser(value_parser!(PathBuf))
                        .help("The UNIX socket to serve on (mode 0600 by default)"),
                )
                .arg(dir()),
        )
        .subcommand(
            Command::new("check")
                .about("Open the credentials directory and read every credential in it")
                .arg(dir()),
        )
}

/// The flag, else `$CREDENTIALS_DIRECTORY` (set by systemd for a unit with `LoadCredential=`).
fn dir(m: &clap::ArgMatches) -> anyhow::Result<PathBuf> {
    if let Some(d) = m
        .get_one::<PathBuf>("dir")
        .filter(|d| !d.as_os_str().is_empty())
    {
        return Ok(d.clone());
    }
    match std::env::var_os("CREDENTIALS_DIRECTORY") {
        Some(d) if !d.is_empty() => Ok(PathBuf::from(d)),
        _ => bail!("--dir is required when CREDENTIALS_DIRECTORY is not set"),
    }
}

/// Resolves at SIGINT or SIGTERM.
async fn shutdown_signal() {
    use tokio::signal::unix::{SignalKind, signal};
    let (Ok(mut term), Ok(mut int)) = (
        signal(SignalKind::terminate()),
        signal(SignalKind::interrupt()),
    ) else {
        // Without signal handlers the process stops by the default action of the signal.
        std::future::pending::<()>().await;
        return;
    };
    tokio::select! {
        _ = term.recv() => {},
        _ = int.recv() => {},
    }
}

/// Serves the source contract until SIGINT or SIGTERM.
async fn serve(m: &clap::ArgMatches) -> anyhow::Result<()> {
    let socket = m
        .get_one::<PathBuf>("socket")
        .context("--socket is required")?;
    // The directory is checked before the socket exists: no directory, no service.
    let dir = Dir::open(&dir(m)?)?;
    atoom_socket::serve(
        GuardArgs::from_arg_matches(m)?.config(socket),
        Service(dir).router(),
        shutdown_signal(),
    )
    .await
}

/// What `serve` says of itself to the telemetry.
fn telemetry() -> atoom_otel::Options {
    let mut options = atoom_otel::Options::new("atoom-source-credential");
    options.version = atoom_socket::VERSION.to_owned();
    options.targets = vec![env!("CARGO_CRATE_NAME").to_owned()];
    options.ports = Some(atoom_otel::Ports {
        serves: vec!["atoom.source.v1alpha1.SourceService".to_owned()],
        ..atoom_otel::Ports::default()
    });
    options
}

#[tokio::main]
async fn main() -> anyhow::Result<ExitCode> {
    let matches = command().get_matches();
    if let Some(("serve", m)) = matches.subcommand() {
        let args = atoom_otel::Args::from_arg_matches(m)?;
        return Ok(atoom_otel::run(telemetry(), &args, serve(m)).await);
    }
    tracing_subscriber::fmt()
        .with_env_filter(tracing_subscriber::EnvFilter::from_default_env())
        .with_writer(std::io::stderr)
        .init();
    match matches.subcommand() {
        Some(("check", m)) => {
            // A failed check is a refusal, not a crash: exit 3, so that a script tells it from a bad flag (1) and a usage error (2).
            match dir(m).and_then(|d| Dir::open(&d)).and_then(|d| d.verify()) {
                Ok(n) => {
                    println!("credentials directory ok: {n} credentials readable");
                    Ok(ExitCode::SUCCESS)
                }
                Err(e) => {
                    eprintln!("source-credential: check failed: {e:#}");
                    std::process::exit(3);
                }
            }
        }
        Some(("version", _)) => {
            cli::print_version("source-credential");
            Ok(ExitCode::SUCCESS)
        }
        _ => unreachable!("a subcommand is required"),
    }
}
