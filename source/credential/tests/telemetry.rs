//! The telemetry of `source-credential serve`, through the binary (`atoom_otel::testing`): neither the name nor the value of a
//! credential goes to it.

#![allow(clippy::unwrap_used, clippy::expect_used)] // a failed unwrap in a test is the failure

use std::ffi::OsString;
use std::os::unix::fs::PermissionsExt;
use std::path::Path;

use atoom_otel::testing::{Call, Main};

/// The name of a credential.
const NAME: &str = "canary-name-5d1e0a7c";
/// A name that no credential has.
const ABSENT: &str = "canary-absent-5d1e0a7c";
/// The value of the credential.
const VALUE: &str = "canary-value-9b3f";
/// The value in base64, as an answer in JSON carries it.
const VALUE_BASE64: &str = "Y2FuYXJ5LXZhbHVlLTliM2Y=";

fn args(dir: &Path) -> Vec<OsString> {
    let credentials = dir.join("credentials");
    std::fs::create_dir(&credentials).unwrap();
    std::fs::set_permissions(&credentials, std::fs::Permissions::from_mode(0o700)).unwrap();
    let file = credentials.join(NAME);
    std::fs::write(&file, VALUE).unwrap();
    std::fs::set_permissions(&file, std::fs::Permissions::from_mode(0o400)).unwrap();
    vec![
        "serve".into(),
        "--socket".into(),
        dir.join("s").into(),
        "--dir".into(),
        credentials.into(),
    ]
}

#[test]
fn telemetry_leaves_only_with_an_address_and_no_credential_does() {
    let read = |name: &str, status| Call {
        socket: "s",
        procedure: "atoom.source.v1alpha1.SourceService/Read",
        body: format!(r#"{{"name":"{name}"}}"#),
        status,
    };
    Main {
        bin: env!("CARGO_BIN_EXE_source-credential"),
        service: "atoom-source-credential",
        args: &args,
        sockets: &["s"],
        calls: &[read(NAME, 200), read(ABSENT, 404)],
        log: "listening",
        canaries: &[NAME, ABSENT, VALUE, VALUE_BASE64],
    }
    .check();
}
