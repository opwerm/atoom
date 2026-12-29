//! The telemetry of `index-sqlite serve`, through the binary (`atoom_otel::testing`): nothing of a row or a query goes to it.

#![allow(clippy::unwrap_used, clippy::expect_used)] // a failed unwrap in a test is the failure

use std::ffi::OsString;
use std::os::unix::fs::PermissionsExt;
use std::path::Path;

use atoom_otel::testing::{Call, Main};

/// Stands for what a caller keeps and asks for: a log's name and the words of a query. No telemetry may hold it.
const CANARY: &str = "canary-5d1e0a7c";

fn args(dir: &Path) -> Vec<OsString> {
    let state = dir.join("state");
    std::fs::create_dir(&state).unwrap();
    std::fs::set_permissions(&state, std::fs::Permissions::from_mode(0o700)).unwrap();
    let declaration = dir.join("declaration.json");
    std::fs::write(&declaration, atoom_index_sqlite::suite::DECLARATION).unwrap();
    vec![
        "serve".into(),
        "--socket".into(),
        dir.join("s").into(),
        "--read-socket".into(),
        dir.join("r").into(),
        "--state-dir".into(),
        state.into(),
        "--declaration".into(),
        declaration.into(),
    ]
}

#[test]
fn telemetry_leaves_only_with_an_address_and_no_row_does() {
    Main {
        bin: env!("CARGO_BIN_EXE_index-sqlite"),
        service: "atoom-index-sqlite",
        args: &args,
        sockets: &["s", "r"],
        calls: &[
            Call {
                socket: "s",
                procedure: "atoom.index.v1alpha2.IndexService/GetCursor",
                body: format!(
                    r#"{{"log":{{"scope":"{CANARY}","kind":"events","log":"{CANARY}"}}}}"#
                ),
                status: 200,
            },
            Call {
                socket: "r",
                procedure: "atoom.index.v1alpha2.IndexReadService/Search",
                body: format!(
                    r#"{{"partitions":[{{"scope":"{CANARY}","kind":"events"}}],"tenants":["*"],"q":"{CANARY}"}}"#
                ),
                status: 200,
            },
        ],
        log: "listening",
        canaries: &[CANARY],
    }
    .check();
}
