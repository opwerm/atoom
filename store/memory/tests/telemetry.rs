//! The telemetry of `store-memory`, through the binary (`atoom_otel::testing`): nothing of an item goes to it.

#![cfg(unix)]

use std::ffi::OsString;
use std::path::Path;

use atoom_otel::testing::{Call, Main};

/// The key `w/canary-5d1e0a7c` in base64, as a call in JSON carries it.
const KEY: &str = "dy9jYW5hcnktNWQxZTBhN2M=";
/// The value of the item, and its bytes in base64.
const VALUE: &str = "canary-value-9b3f";
const VALUE_BASE64: &str = "Y2FuYXJ5LXZhbHVlLTliM2Y=";

fn args(dir: &Path) -> Vec<OsString> {
    vec!["--socket".into(), dir.join("s").into()]
}

#[test]
fn telemetry_leaves_only_with_an_address_and_no_item_does() {
    let call = |method: &str, body: String| Call {
        socket: "s",
        procedure: if method == "Get" {
            "atoom.store.v1alpha1.ItemService/Get"
        } else {
            "atoom.store.v1alpha1.ItemService/Transact"
        },
        body,
        status: 200,
    };
    Main {
        bin: env!("CARGO_BIN_EXE_store-memory"),
        service: "atoom-store-memory",
        args: &args,
        sockets: &["s"],
        calls: &[
            call(
                "Transact",
                format!(r#"{{"puts":[{{"key":"{KEY}","value":"{VALUE_BASE64}"}}]}}"#),
            ),
            call("Get", format!(r#"{{"key":"{KEY}"}}"#)),
        ],
        log: "listening",
        canaries: &["canary-5d1e0a7c", KEY, VALUE, VALUE_BASE64],
    }
    .check();
}
