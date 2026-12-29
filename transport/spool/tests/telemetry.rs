//! The telemetry of `transport-spool serve`, through the binary (`atoom_otel::testing`): nothing of a message goes to it.

#![cfg(unix)]
#![allow(clippy::unwrap_used, clippy::expect_used)] // a failed unwrap in a test is the failure

use std::ffi::OsString;
use std::os::unix::fs::PermissionsExt;
use std::path::Path;

use atoom_otel::testing::{Call, Main};

/// The id of the message, and the name of its emitter.
const CANARY: &str = "canary-5d1e0a7c";
/// The message's bytes (`canary-value-9b3f`) in base64, as a call in JSON carries them.
const PAYLOAD: &str = "Y2FuYXJ5LXZhbHVlLTliM2Y=";

fn args(dir: &Path) -> Vec<OsString> {
    let root = dir.join("root");
    std::fs::create_dir(&root).unwrap();
    std::fs::set_permissions(&root, std::fs::Permissions::from_mode(0o700)).unwrap();
    vec![
        "serve".into(),
        "--socket-dir".into(),
        dir.into(),
        "--root".into(),
        root.into(),
        "--emitter".into(),
        CANARY.into(),
    ]
}

#[test]
fn telemetry_leaves_only_with_an_address_and_no_message_does() {
    Main {
        bin: env!("CARGO_BIN_EXE_transport-spool"),
        service: "atoom-transport-spool",
        args: &args,
        sockets: &["emit.sock", "receive.sock"],
        calls: &[Call {
            socket: "emit.sock",
            procedure: "atoom.transport.v1alpha1.TransportService/Emit",
            body: format!(
                r#"{{"message":{{"id":"{CANARY}","payload":"{PAYLOAD}"}},"blocking":true}}"#
            ),
            status: 200,
        }],
        log: "spool recovered",
        canaries: &[CANARY, "canary-value-9b3f", PAYLOAD],
    }
    .check();
}
