//! `store-conformance --socket P [--durability strict|lossy|none] [--counter-idempotent] [--restore] [--export snapshot|interval]`:
//! runs the item suite against the driver that serves on the UNIX socket P, and fails when a case fails or none ran. The driver may be
//! written in any language: the suite speaks the contract and nothing else. `--durability` holds the driver to the durability its
//! documentation gives it (record 0012); `--counter-idempotent` holds it to the idempotency key of an add (record 0044); `--restore`
//! holds it to `Restore`, which its host turned on; `--export` holds it to the guarantee its documentation gives `Export`.
//!
//! `store-conformance move --from P --to Q`: fills the driver on P, moves the items to the driver on Q with `Export` and `Restore` and
//! back, and compares them. Both must serve both calls.

use std::path::PathBuf;
use std::process::ExitCode;

use atoom_store::atoom::store::v1alpha1::{Durability, ExportGuarantee};
use clap::{Parser, Subcommand, ValueEnum};

#[derive(Parser)]
#[command(
    name = "store-conformance",
    version,
    about = "Runs the item-port conformance suite against a driver's socket",
    args_conflicts_with_subcommands = true,
    subcommand_negates_reqs = true
)]
struct Args {
    /// The UNIX socket the driver serves the item contract on.
    #[arg(long, value_name = "PATH", required = true)]
    socket: Option<PathBuf>,
    /// The durability the driver must declare: strict, lossy, or none (a driver from before the field). Without it the driver is held only
    /// to the values of record 0012.
    #[arg(long, value_enum)]
    durability: Option<Declared>,
    /// The driver must declare that it serves the idempotency key of an add (record 0044), so that its cases run and are not skipped.
    #[arg(long)]
    counter_idempotent: bool,
    /// The driver must declare that it serves Restore, so that its cases run and are not skipped: start it with --allow-restore.
    #[arg(long)]
    restore: bool,
    /// The guarantee the driver must declare for Export, so that its cases run and are not skipped.
    #[arg(long, value_enum)]
    export: Option<Guarantee>,
    #[command(subcommand)]
    command: Option<Command>,
}

#[derive(Subcommand)]
enum Command {
    /// Moves a set of items from one driver to another and back, and compares them item by item. Both drivers must serve Export and
    /// Restore.
    Move {
        /// The UNIX socket of the driver the kit fills.
        #[arg(long, value_name = "PATH")]
        from: PathBuf,
        /// The UNIX socket of the driver the items go to.
        #[arg(long, value_name = "PATH")]
        to: PathBuf,
    },
}

/// A durability as the command line spells it.
#[derive(Clone, Copy, ValueEnum)]
enum Declared {
    Strict,
    Lossy,
    None,
}

impl From<Declared> for Durability {
    fn from(d: Declared) -> Self {
        match d {
            Declared::Strict => Self::DURABILITY_STRICT,
            Declared::Lossy => Self::DURABILITY_LOSSY,
            Declared::None => Self::DURABILITY_UNSPECIFIED,
        }
    }
}

/// The guarantee of an export as the command line spells it.
#[derive(Clone, Copy, ValueEnum)]
enum Guarantee {
    Snapshot,
    Interval,
}

impl From<Guarantee> for ExportGuarantee {
    fn from(g: Guarantee) -> Self {
        match g {
            Guarantee::Snapshot => Self::EXPORT_GUARANTEE_SNAPSHOT,
            Guarantee::Interval => Self::EXPORT_GUARANTEE_INTERVAL,
        }
    }
}

#[tokio::main]
async fn main() -> ExitCode {
    let args = Args::parse();
    let cases = match (args.command, args.socket) {
        (Some(Command::Move { from, to }), _) => {
            atoom_store_conformance::move_suite(atoom_socket::dial(&from), atoom_socket::dial(&to))
                .await
        }
        (None, Some(socket)) => {
            let expect = atoom_store_conformance::Claims {
                durability: args.durability.map(Durability::from),
                counter_idempotent: args.counter_idempotent,
                restore: args.restore,
                export: args.export.map(ExportGuarantee::from),
            };
            atoom_store_conformance::item_suite_expecting(atoom_socket::dial(&socket), expect).await
        }
        // clap requires --socket without a subcommand; no case is a failure of the report.
        (None, None) => Vec::new(),
    };
    match atoom_store_conformance::report(&cases, &mut std::io::stdout()) {
        Ok(()) => ExitCode::SUCCESS,
        Err(e) => {
            eprintln!("store-conformance: {e:#}");
            ExitCode::FAILURE
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_run_names_one_socket_and_a_move_names_two() {
        let suite = Args::try_parse_from(["t", "--socket", "/a", "--restore"]).unwrap();
        assert!(suite.restore && suite.command.is_none() && suite.socket.is_some());
        let moved = Args::try_parse_from(["t", "move", "--from", "/a", "--to", "/b"]).unwrap();
        assert!(matches!(moved.command, Some(Command::Move { .. })));
        for bad in [
            &["t"][..],
            &["t", "--restore"],
            &["t", "move", "--from", "/a"],
            &["t", "--socket", "/a", "move", "--from", "/a", "--to", "/b"],
        ] {
            assert!(Args::try_parse_from(bad).is_err(), "{bad:?}");
        }
    }
}
