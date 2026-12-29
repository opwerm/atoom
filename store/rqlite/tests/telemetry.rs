//! The telemetry of `store-rqlite serve`, through the binary (`atoom_otel::testing`) over a real rqlited: nothing of an item goes
//! to it. Without the binary the test says so and returns, as `tests/driver.rs` does.

#![cfg(target_os = "linux")]
#![allow(clippy::unwrap_used, clippy::expect_used)] // a failed unwrap in a test is the failure

use std::ffi::OsString;
use std::net::{TcpListener, TcpStream};
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Stdio};
use std::time::{Duration, Instant};

use atoom_otel::testing::{Call, Main};

/// The key `w/canary-5d1e0a7c` in base64, as a call in JSON carries it.
const KEY: &str = "dy9jYW5hcnktNWQxZTBhN2M=";
/// The value of the item, and its bytes in base64.
const VALUE: &str = "canary-value-9b3f";
const VALUE_BASE64: &str = "Y2FuYXJ5LXZhbHVlLTliM2Y=";

fn rqlited() -> Option<PathBuf> {
    let arch = match std::env::consts::ARCH {
        "x86_64" => "amd64",
        "aarch64" => "arm64",
        other => panic!("no rqlite release for {other}"),
    };
    let bin = Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../..")
        .join(".cache/rqlite")
        .join(format!("linux-{arch}/rqlited"));
    if bin.is_file() {
        return Some(bin);
    }
    assert!(
        std::env::var_os("ATOOM_REQUIRE_RQLITED").is_none(),
        "rqlited is not fetched ({}) and the test is required to run: run just rqlite-fetch",
        bin.display()
    );
    println!("SKIP: rqlited not fetched; run just rqlite-fetch");
    None
}

/// A rqlited of one node that dies with the test.
struct Node(Child);

impl Drop for Node {
    fn drop(&mut self) {
        let _ = self.0.kill();
        let _ = self.0.wait();
    }
}

fn free_port() -> u16 {
    TcpListener::bind("127.0.0.1:0")
        .unwrap()
        .local_addr()
        .unwrap()
        .port()
}

#[test]
fn telemetry_leaves_only_with_an_address_and_no_item_does() {
    let Some(bin) = rqlited() else {
        return;
    };
    let dir = tempfile::tempdir().unwrap();
    let (http, raft) = (free_port(), free_port());
    let mut node = Node(
        Command::new(bin)
            .args(["-node-id", "n1", "-http-addr"])
            .arg(format!("127.0.0.1:{http}"))
            .arg("-raft-addr")
            .arg(format!("127.0.0.1:{raft}"))
            .arg(dir.path().join("data"))
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .spawn()
            .expect("start rqlited"),
    );
    // The main waits until it leads; here it is enough that it listens.
    let until = Instant::now() + Duration::from_secs(30);
    while TcpStream::connect(("127.0.0.1", http)).is_err() {
        assert!(node.0.try_wait().unwrap().is_none(), "rqlited ended");
        assert!(Instant::now() < until, "rqlited does not listen");
        std::thread::sleep(Duration::from_millis(50));
    }

    let args = |dir: &Path| -> Vec<OsString> {
        vec![
            "serve".into(),
            "--socket".into(),
            dir.join("s").into(),
            "--rqlite-url".into(),
            format!("http://127.0.0.1:{http}").into(),
            "--namespace".into(),
            "temp".into(),
        ]
    };
    let call = |procedure, body| Call {
        socket: "s",
        procedure,
        body,
        status: 200,
    };
    Main {
        bin: env!("CARGO_BIN_EXE_store-rqlite"),
        service: "atoom-store-rqlite",
        args: &args,
        sockets: &["s"],
        calls: &[
            // The runs share the database: a put with no condition holds in each.
            call(
                "atoom.store.v1alpha1.ItemService/Transact",
                format!(r#"{{"puts":[{{"key":"{KEY}","value":"{VALUE_BASE64}"}}]}}"#),
            ),
            call(
                "atoom.store.v1alpha1.ItemService/Get",
                format!(r#"{{"key":"{KEY}"}}"#),
            ),
        ],
        log: "listening",
        canaries: &["canary-5d1e0a7c", KEY, VALUE, VALUE_BASE64],
    }
    .check();
}
