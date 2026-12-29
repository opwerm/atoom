//! The telemetry of `source-file serve`, through the binary (`atoom_otel::testing`): neither the name of a document nor its bytes
//! go to it.

#![allow(clippy::unwrap_used, clippy::expect_used)] // a failed unwrap in a test is the failure

use std::ffi::OsString;
use std::path::Path;

use atoom_otel::testing::{Call, Main};

/// The name of a document.
const NAME: &str = "canary-name-5d1e0a7c";
/// A name that no document has.
const ABSENT: &str = "canary-absent-5d1e0a7c";
/// The bytes of the document.
const VALUE: &str = "canary-value-9b3f";
/// The bytes in base64, as an answer in JSON carries them.
const VALUE_BASE64: &str = "Y2FuYXJ5LXZhbHVlLTliM2Y=";

fn args(dir: &Path) -> Vec<OsString> {
    let config = dir.join("config");
    std::fs::create_dir(&config).unwrap();
    std::fs::write(config.join(format!("{NAME}.jws")), VALUE).unwrap();
    vec![
        "serve".into(),
        "--socket".into(),
        dir.join("s").into(),
        "--dir".into(),
        config.into(),
    ]
}

#[test]
fn telemetry_leaves_only_with_an_address_and_no_document_does() {
    let read = |name: &str, status| Call {
        socket: "s",
        procedure: "atoom.source.v1alpha1.SourceService/Read",
        body: format!(r#"{{"name":"{name}"}}"#),
        status,
    };
    Main {
        bin: env!("CARGO_BIN_EXE_source-file"),
        service: "atoom-source-file",
        args: &args,
        sockets: &["s"],
        calls: &[read(NAME, 200), read(ABSENT, 404)],
        log: "listening",
        canaries: &[NAME, ABSENT, VALUE, VALUE_BASE64],
    }
    .check();
}
