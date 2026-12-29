//! The telemetry of `blob-fsreadonly serve`, through the binary (`atoom_otel::testing`): nothing of an object goes to it.

#![allow(clippy::unwrap_used, clippy::expect_used)] // a failed unwrap in a test is the failure

use std::ffi::OsString;
use std::os::unix::fs::PermissionsExt;
use std::path::Path;

use atoom_otel::testing::{Call, Main};

/// Stands for what a caller keeps: in the name of the object and in its bytes. No telemetry may hold it.
const CANARY: &str = "canary-5d1e0a7c";
/// The same bytes in base64, as an answer in JSON carries them.
const CANARY_BASE64: &str = "Y2FuYXJ5LTVkMWUwYTdj";

fn args(dir: &Path) -> Vec<OsString> {
    let root = dir.join("root");
    std::fs::create_dir(&root).unwrap();
    std::fs::set_permissions(&root, std::fs::Permissions::from_mode(0o750)).unwrap();
    // What blob-fs would have made: a directory and an object of its modes.
    let w = root.join("w");
    std::fs::create_dir(&w).unwrap();
    std::fs::set_permissions(&w, std::fs::Permissions::from_mode(0o750)).unwrap();
    let object = w.join(CANARY);
    std::fs::write(&object, CANARY).unwrap();
    std::fs::set_permissions(&object, std::fs::Permissions::from_mode(0o640)).unwrap();
    vec![
        "serve".into(),
        "--socket".into(),
        dir.join("s").into(),
        "--root".into(),
        root.into(),
    ]
}

#[test]
fn telemetry_leaves_only_with_an_address_and_no_object_does() {
    Main {
        bin: env!("CARGO_BIN_EXE_blob-fsreadonly"),
        service: "atoom-blob-fsreadonly",
        args: &args,
        sockets: &["s"],
        calls: &[Call {
            socket: "s",
            procedure: "atoom.blob.v1alpha1.BlobService/Get",
            body: format!(r#"{{"path":"w/{CANARY}"}}"#),
            status: 200,
        }],
        log: "listening",
        canaries: &[CANARY, CANARY_BASE64],
    }
    .check();
}
