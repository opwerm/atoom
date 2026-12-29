//! The telemetry of `blob-fs serve`, through the binary (`atoom_otel::testing`): nothing of an object goes to it.

#![allow(clippy::unwrap_used, clippy::expect_used)] // a failed unwrap in a test is the failure

use std::ffi::OsString;
use std::os::unix::fs::PermissionsExt;
use std::path::Path;

use atoom_otel::testing::{Call, Main, collector, holds};

/// Stands for what a caller keeps: in the name of the object and in its bytes. No telemetry may hold it.
const CANARY: &str = "canary-5d1e0a7c";
/// The same bytes in base64, as a call in JSON carries them.
const CANARY_BASE64: &str = "Y2FuYXJ5LTVkMWUwYTdj";

fn args(dir: &Path) -> Vec<OsString> {
    let root = dir.join("root");
    std::fs::create_dir(&root).unwrap();
    std::fs::set_permissions(&root, std::fs::Permissions::from_mode(0o750)).unwrap();
    vec![
        "serve".into(),
        "--socket".into(),
        dir.join("s").into(),
        "--root".into(),
        root.into(),
    ]
}

fn with_main(test: impl FnOnce(&Main<'_>)) {
    let body = format!(r#"{{"path":"w/{CANARY}","data":"{CANARY_BASE64}"}}"#);
    test(&Main {
        bin: env!("CARGO_BIN_EXE_blob-fs"),
        service: "atoom-blob-fs",
        args: &args,
        sockets: &["s"],
        calls: &[Call {
            socket: "s",
            procedure: "atoom.blob.v1alpha1.BlobService/Create",
            body,
            status: 200,
        }],
        log: "temporary files of an earlier run removed",
        canaries: &[CANARY, CANARY_BASE64],
    });
}

#[test]
fn telemetry_leaves_only_with_an_address_and_no_object_does() {
    with_main(|main| main.check());
}

#[test]
fn rust_log_is_the_level_of_what_is_sent_too() {
    let (port, sent) = collector();
    let env = [(
        "OTEL_EXPORTER_OTLP_ENDPOINT",
        format!("http://127.0.0.1:{port}"),
    )];
    with_main(|main| drop(main.run(false, Some("error"), &env)));
    let sent = sent.lock().unwrap();
    assert!(holds(&sent, "atoom-blob-fs"), "nothing is sent");
    assert!(!holds(&sent, "temporary files"), "a line below the level");
}
