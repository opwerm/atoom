//! `blob-fs`: the thin main of the fs driver of the blob port.
//!
//! ```text
//! blob-fs serve --socket PATH --root DIR [--pointer NAME]...   # serves the blob contract on the UNIX socket PATH (mode 0600) until SIGINT or SIGTERM
//! blob-fs check --root DIR [--pointer NAME]...                 # opens DIR by the rules of serve; exit 3 when it cannot be served
//! blob-fs version                          # and --version
//! ```
//!
//! The socket is guarded (`docs/socket-guard.md`): its mode is 0600 and it admits the callers of this process's uid, unless `serve` is
//! given the guard flags `--allow-uid UID` (repeatable), `--allow-any-uid`, `--socket-gid GID` and `--socket-mode MODE`. A caller
//! outside the set is refused with the reason `caller`. `version` prints the version of the build.
//!
//! `serve` has telemetry (`atoom-otel`): **nothing leaves the machine unless an address is set** in the standard variables of
//! OpenTelemetry. `--metrics HOST:PORT|unix:PATH` gives the metrics to be read, and `--otel-allow-plain-http` lets an `http`
//! address name a host that is not loopback.
//!
//! `--pointer NAME` (repeatable) declares a pointer: an object whose last path segment is NAME may be overwritten by a conditional
//! `Put`. Without it every object is written once and every `Put` is refused. A name that is not one path segment is refused at the start.
//!
//! `serve` opens the directory before the socket exists (no directory, no service) and removes the temporary files an earlier crash
//! left behind, those written over an hour ago (a younger one may be a live write of another driver on the same root); a removal
//! that fails is logged as a warning and the driver serves. The root must be a directory owned by this process's uid and closed to
//! others (mode no wider than 0750).

use std::path::PathBuf;
use std::process::ExitCode;

use anyhow::Context;
use atoom_blob_fs::Fs;
use atoom_blob_fs::service::Service;
use atoom_socket::cli::{self, GuardArgs};
use clap::{Arg, Args as _, Command, FromArgMatches as _, value_parser};

fn command() -> Command {
    let root = || {
        Arg::new("root")
            .long("root")
            .value_name("DIR")
            .required(true)
            .value_parser(value_parser!(PathBuf))
            .help("The blob directory")
    };
    let pointer = || {
        Arg::new("pointer")
            .long("pointer")
            .value_name("NAME")
            .action(clap::ArgAction::Append)
            .help("Declare a pointer: an object whose last path segment is NAME may be overwritten (repeatable)")
    };
    Command::new("blob-fs")
        .version(atoom_socket::VERSION)
        .about("The fs driver of the blob port")
        .subcommand_required(true)
        .subcommand(cli::version_command())
        .subcommand(
            atoom_otel::Args::augment_args(GuardArgs::augment_args(Command::new("serve")))
                .about("Serve the blob contract on a UNIX socket")
                .arg(
                    Arg::new("socket")
                        .long("socket")
                        .value_name("PATH")
                        .required(true)
                        .value_parser(value_parser!(PathBuf))
                        .help("The UNIX socket to serve on (mode 0600 by default)"),
                )
                .arg(root())
                .arg(pointer()),
        )
        .subcommand(
            Command::new("check")
                .about("Open the blob directory by the rules of serve")
                .arg(root())
                .arg(pointer()),
        )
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

/// Opens the directory and declares the pointers of `--pointer`.
fn open(root: &std::path::Path, m: &clap::ArgMatches) -> anyhow::Result<Fs> {
    let names: Vec<String> = m
        .get_many::<String>("pointer")
        .map(|v| v.cloned().collect())
        .unwrap_or_default();
    Fs::open(root)?.with_pointers(names).map_err(|_| {
        anyhow::anyhow!(
            "a --pointer is not one path segment, or there are more than {}",
            atoom_blob_fs::MAX_POINTERS
        )
    })
}

/// Serves the blob contract until SIGINT or SIGTERM.
async fn serve(m: &clap::ArgMatches) -> anyhow::Result<()> {
    let socket = m
        .get_one::<PathBuf>("socket")
        .context("--socket is required")?;
    let root = m.get_one::<PathBuf>("root").context("--root is required")?;
    // The root is checked before the socket exists: no directory, no service.
    let fs = open(root, m)?;
    // A crash can leave temporary files; serve is the one command that removes them, and only those written over an hour ago, so
    // that a live write of another driver on the same root is left alone. No call sees them, so a removal that fails is a warning,
    // not a reason to stay down.
    match fs.sweep() {
        Ok(swept) => tracing::info!(swept, "temporary files of an earlier run removed"),
        Err(e) => tracing::warn!(
            error = %e,
            "the temporary files of an earlier run were not all removed; serving all the same"
        ),
    }
    atoom_socket::serve(
        GuardArgs::from_arg_matches(m)?.config(socket),
        Service(fs).router(),
        shutdown_signal(),
    )
    .await
}

/// What `serve` says of itself to the telemetry.
fn telemetry() -> atoom_otel::Options {
    let mut options = atoom_otel::Options::new("atoom-blob-fs");
    options.version = atoom_socket::VERSION.to_owned();
    options.targets = vec![env!("CARGO_CRATE_NAME").to_owned()];
    options.ports = Some(atoom_otel::Ports {
        serves: vec!["atoom.blob.v1alpha1.BlobService".to_owned()],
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
            let root = m.get_one::<PathBuf>("root").context("--root is required")?;
            match open(root, m) {
                Ok(_) => {
                    println!("blob directory ok");
                    Ok(ExitCode::SUCCESS)
                }
                Err(e) => {
                    eprintln!("blob-fs: check failed: {e:#}");
                    std::process::exit(3);
                }
            }
        }
        Some(("version", _)) => {
            cli::print_version("blob-fs");
            Ok(ExitCode::SUCCESS)
        }
        _ => unreachable!("a subcommand is required"),
    }
}
