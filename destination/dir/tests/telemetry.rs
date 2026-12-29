//! The telemetry of `destination-dir serve`, through the binary (`atoom_otel::testing`): nothing of a document goes to it.

#![cfg(unix)]
#![allow(clippy::unwrap_used, clippy::expect_used)] // a failed unwrap in a test is the failure

use std::ffi::OsString;
use std::os::unix::fs::PermissionsExt;
use std::path::Path;

use atoom_otel::testing::{Call, Main};

/// Stands for what a caller keeps: in the address of the document and in its bytes. No telemetry may hold it.
const CANARY: &str = "canary-5d1e0a7c";
/// The same bytes in base64, as a call in JSON carries them.
const CANARY_BASE64: &str = "Y2FuYXJ5LTVkMWUwYTdj";

fn args(dir: &Path) -> Vec<OsString> {
    let (root, state) = (dir.join("root"), dir.join("state"));
    for d in [&root, &state] {
        std::fs::create_dir(d).unwrap();
        std::fs::set_permissions(d, std::fs::Permissions::from_mode(0o700)).unwrap();
    }
    vec![
        "serve".into(),
        "--socket".into(),
        dir.join("s").into(),
        "--root".into(),
        root.into(),
        "--state-dir".into(),
        state.into(),
    ]
}

#[test]
fn telemetry_leaves_only_with_an_address_and_no_document_does() {
    Main {
        bin: env!("CARGO_BIN_EXE_destination-dir"),
        service: "atoom-destination-dir",
        args: &args,
        sockets: &["s"],
        calls: &[Call {
            socket: "s",
            procedure: "atoom.destination.v1alpha1.DestinationService/Put",
            body: format!(
                r#"{{"address":"w/{CANARY}","contentType":"text/plain","cacheControl":"no-store","body":"{CANARY_BASE64}"}}"#
            ),
            status: 200,
        }],
        log: "listening",
        canaries: &[CANARY, CANARY_BASE64],
    }
    .check();
}
