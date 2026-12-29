//! `source-file`: the thin main of the file driver of the source port.
//!
//! ```text
//! source-file serve --socket P --dir DIR
//! source-file check --dir DIR
//! source-file version                          # and --version
//! ```
//!
//! The socket is guarded (`docs/socket-guard.md`): its mode is 0600 and it admits the callers of this process's uid, unless `serve` is
//! given the guard flags `--allow-uid UID` (repeatable), `--allow-any-uid`, `--socket-gid GID` and `--socket-mode MODE`. A caller
//! outside the set is refused with the reason `caller`. `version` prints the version of the build.
//!
//! `serve` opens the directory (no directory, no service), serves the source contract on the UNIX socket P (mode 0600: the owner of
//! the process is the only caller) until SIGINT or SIGTERM. `check` opens the directory and says whether it can be served; it exits 3 when it cannot.
//!
//! Started by Lambda as the extension `atoom-source-file` (no argument, `AWS_LAMBDA_RUNTIME_API` set), it runs `serve` with the flags
//! of `ATOOM_SOURCE_FILE_ARGS`, a JSON array (`["--dir","/opt/<project>/config"]`), on `/tmp/atoom/source-file.sock` unless they name
//! `--socket`, registers with the Extensions API once the socket answers and stops on `SHUTDOWN` (`atoom_socket::lambda`, record 0038).
//!
//! `serve` has telemetry (`atoom-otel`): **nothing leaves the machine unless an address is set** in the standard variables of
//! OpenTelemetry. `--metrics HOST:PORT|unix:PATH` gives the metrics to be read, and `--otel-allow-plain-http` lets an `http`
//! address name a host that is not loopback. Neither the name of a document nor its bytes are sent or counted.

use std::path::PathBuf;
use std::process::ExitCode;

use anyhow::Context;
use atoom_socket::cli::{self, GuardArgs};
use atoom_source_file::Dir;
use atoom_source_file::service::Service;
use clap::{Arg, Args as _, Command, FromArgMatches as _, value_parser};

fn command() -> Command {
    let dir = || {
        Arg::new("dir")
            .long("dir")
            .value_name("DIR")
            .required(true)
            .value_parser(value_parser!(PathBuf))
            .help("The directory of config documents (<name>.jws)")
    };
    Command::new("source-file")
        .version(atoom_socket::VERSION)
        .about("The file driver of the source port")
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
                .about("Check that the directory can be served")
                .arg(dir()),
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

/// Serves the source contract until SIGINT or SIGTERM.
async fn serve(m: &clap::ArgMatches) -> anyhow::Result<()> {
    let socket = m
        .get_one::<PathBuf>("socket")
        .context("--socket is required")?;
    let dir = m.get_one::<PathBuf>("dir").context("--dir is required")?;
    // The directory is checked before the socket exists: no directory, no service.
    let dir = Dir::open(dir)?;
    atoom_socket::serve(
        GuardArgs::from_arg_matches(m)?.config(socket),
        Service(dir).router(),
        shutdown_signal(),
    )
    .await
}

/// What `serve` says of itself to the telemetry.
fn telemetry() -> atoom_otel::Options {
    let mut options = atoom_otel::Options::new("atoom-source-file");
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
    // Started by Lambda as the extension atoom-source-file, `serve` with the flags of ATOOM_SOURCE_FILE_ARGS (record 0038).
    let matches = command().get_matches_from(atoom_socket::lambda::args_os(&["serve"]));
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
            let dir = m.get_one::<PathBuf>("dir").context("--dir is required")?;
            // A failed check is a refusal, not a crash: exit 3, so that a script tells it from a bad flag (1) and a usage error (2).
            if let Err(e) = Dir::open(dir) {
                eprintln!("source-file: check failed: {e:#}");
                std::process::exit(3);
            }
            println!("config directory ok");
            Ok(ExitCode::SUCCESS)
        }
        Some(("version", _)) => {
            cli::print_version("source-file");
            Ok(ExitCode::SUCCESS)
        }
        _ => unreachable!("a subcommand is required"),
    }
}
