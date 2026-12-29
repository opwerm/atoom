//! The telemetry of `blob-fs serve`, through the binary: without an address no connection, and with one the log and the calls arrive
//! at a collector on loopback, the page of `--metrics` counts them, and nothing of an object goes to either.

#![allow(clippy::unwrap_used, clippy::expect_used)] // a failed unwrap in a test is the failure

use std::io::{Read, Write};
use std::net::{TcpListener, TcpStream};
use std::os::unix::fs::PermissionsExt;
use std::os::unix::net::UnixStream;
use std::path::Path;
use std::process::{Child, Command, Stdio};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

const BIN: &str = env!("CARGO_BIN_EXE_blob-fs");

/// Stands for what a caller keeps: in the name of the object and in its bytes. No telemetry may hold it.
const CANARY: &str = "canary-5d1e0a7c";
/// The same bytes in base64, as a call in JSON carries them.
const CANARY_BASE64: &str = "Y2FuYXJ5LTVkMWUwYTdj";

/// What a collector was sent: each request, head and body.
type Sent = Arc<Mutex<Vec<Vec<u8>>>>;

/// A TEST ONLY collector: it takes every request.
fn collector() -> (u16, Sent) {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let port = listener.local_addr().unwrap().port();
    let sent: Sent = Arc::default();
    let into = sent.clone();
    std::thread::spawn(move || {
        for stream in listener.incoming().map_while(Result::ok) {
            let into = into.clone();
            std::thread::spawn(move || take(stream, &into));
        }
    });
    (port, sent)
}

fn take(mut stream: TcpStream, into: &Sent) {
    let mut bytes = Vec::new();
    let mut chunk = [0; 4096];
    loop {
        let whole = loop {
            if let Some(n) = whole(&bytes) {
                break bytes.drain(..n).collect::<Vec<u8>>();
            }
            match stream.read(&mut chunk) {
                Ok(0) | Err(_) => return,
                Ok(n) => bytes.extend_from_slice(&chunk[..n]),
            }
        };
        into.lock().unwrap().push(whole);
        if stream
            .write_all(b"HTTP/1.1 200 OK\r\ncontent-length: 0\r\n\r\n")
            .is_err()
        {
            return;
        }
    }
}

/// The length of the first whole request in `bytes`.
fn whole(bytes: &[u8]) -> Option<usize> {
    let head = bytes.windows(4).position(|w| w == b"\r\n\r\n")? + 4;
    let length: usize = String::from_utf8_lossy(&bytes[..head])
        .lines()
        .find_map(|l| {
            let (name, value) = l.split_once(':')?;
            name.eq_ignore_ascii_case("content-length")
                .then(|| value.trim().parse().ok())?
        })
        .unwrap_or(0);
    (bytes.len() >= head + length).then_some(head + length)
}

fn holds(sent: &[Vec<u8>], text: &str) -> bool {
    sent.iter()
        .any(|s| s.windows(text.len()).any(|w| w == text.as_bytes()))
}

/// What one run of the program left.
struct Ran {
    stderr: String,
    page: String,
}

/// Starts `blob-fs serve` with `env` and none of the machine's telemetry, creates one object, reads the metrics when asked to, and
/// stops it as a service manager does.
fn program(metrics: bool, level: Option<&str>, env: &[(&str, String)]) -> Ran {
    let dir = tempfile::tempdir().unwrap();
    let root = dir.path().join("root");
    std::fs::create_dir(&root).unwrap();
    std::fs::set_permissions(&root, std::fs::Permissions::from_mode(0o750)).unwrap();
    let (socket, page) = (dir.path().join("s"), dir.path().join("m"));
    let mut command = Command::new(BIN);
    command
        .args(["serve", "--socket"])
        .arg(&socket)
        .arg("--root")
        .arg(&root)
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::piped());
    if metrics {
        command
            .arg("--metrics")
            .arg(format!("unix:{}", page.display()));
    }
    for (name, _) in std::env::vars_os() {
        if name.to_string_lossy().starts_with("OTEL_") {
            command.env_remove(name);
        }
    }
    command.env_remove("RUST_LOG");
    if let Some(level) = level {
        command.env("RUST_LOG", level);
    }
    command.envs(env.iter().cloned());
    let mut child = Running(command.spawn().expect("run the binary"));
    let until = Instant::now() + Duration::from_secs(20);
    while UnixStream::connect(&socket).is_err() {
        if let Some(status) = child.0.try_wait().unwrap() {
            panic!("the main ended before it served: {status}");
        }
        assert!(Instant::now() < until, "no socket in 20 seconds");
        std::thread::sleep(Duration::from_millis(20));
    }

    let body = format!(r#"{{"path":"w/{CANARY}","data":"{CANARY_BASE64}"}}"#);
    let answer = exchange(
        &socket,
        &format!(
            "POST /atoom.blob.v1alpha1.BlobService/Create HTTP/1.1\r\nHost: unix\r\nContent-Type: application/json\r\n\
             Connect-Protocol-Version: 1\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
            body.len()
        ),
    );
    assert!(answer.starts_with("HTTP/1.1 200 "), "{answer}");
    let text = if metrics {
        let answer = exchange(&page, "GET /metrics HTTP/1.1\r\nHost: unix\r\n\r\n");
        assert!(answer.starts_with("HTTP/1.1 200 "), "{answer}");
        answer
    } else {
        assert!(!page.exists(), "a listener without --metrics");
        String::new()
    };

    let pid = rustix::process::Pid::from_child(&child.0);
    rustix::process::kill_process(pid, rustix::process::Signal::TERM).unwrap();
    let mut stderr = String::new();
    child
        .0
        .stderr
        .take()
        .unwrap()
        .read_to_string(&mut stderr)
        .unwrap();
    assert!(child.0.wait().unwrap().success(), "{stderr}");
    assert!(!page.exists(), "the socket of the metrics is left behind");
    Ran { stderr, page: text }
}

/// A main that serves; it is killed when dropped, which after its end does nothing.
struct Running(Child);

impl Drop for Running {
    fn drop(&mut self) {
        let _ = self.0.kill();
        let _ = self.0.wait();
    }
}

fn exchange(socket: &Path, request: &str) -> String {
    let mut s = UnixStream::connect(socket).unwrap();
    s.set_read_timeout(Some(Duration::from_secs(20))).unwrap();
    s.write_all(request.as_bytes()).unwrap();
    let mut out = String::new();
    s.read_to_string(&mut out).unwrap();
    out
}

#[test]
fn without_an_address_there_is_no_connection() {
    // The address the libraries take by themselves. When something of the machine holds the port, only the program is checked.
    let listener = TcpListener::bind("127.0.0.1:4318").ok();
    if let Some(l) = &listener {
        l.set_nonblocking(true).unwrap();
    } else {
        eprintln!("127.0.0.1:4318 is in use: the connections cannot be counted");
    }
    let ran = program(
        false,
        Some("info"),
        &[("OTEL_TRACES_EXPORTER", "otlp".to_owned())],
    );
    assert!(
        ran.stderr
            .contains("temporary files of an earlier run removed"),
        "{}",
        ran.stderr
    );
    if let Some(l) = listener {
        assert!(l.accept().is_err(), "a connection was made");
    }
}

#[test]
fn the_log_and_the_calls_arrive_and_no_object_does() {
    for (traces, paths) in [
        (false, &["/v1/logs", "/v1/metrics"][..]),
        (true, &["/v1/logs", "/v1/metrics", "/v1/traces"][..]),
    ] {
        let (port, sent) = collector();
        let mut env = vec![(
            "OTEL_EXPORTER_OTLP_ENDPOINT",
            format!("http://127.0.0.1:{port}"),
        )];
        if traces {
            env.push(("OTEL_TRACES_EXPORTER", "otlp".to_owned()));
        }
        // Without RUST_LOG: stderr has errors alone, and the log is sent from INFO.
        let ran = program(true, None, &env);
        assert!(!ran.stderr.contains("temporary files"), "{}", ran.stderr);
        let sent = sent.lock().unwrap().clone();
        let mut got: Vec<String> = sent
            .iter()
            .map(|s| {
                let line = String::from_utf8_lossy(s);
                line.split_whitespace()
                    .nth(1)
                    .unwrap_or_default()
                    .to_owned()
            })
            .collect();
        got.sort();
        got.dedup();
        assert_eq!(got, paths, "{}", ran.stderr);
        for want in [
            "atoom-blob-fs",
            "temporary files of an earlier run removed",
            "rpc.server.call.duration",
            "atoom.blob.v1alpha1.BlobService/Create",
        ] {
            assert!(holds(&sent, want), "{want} is not sent");
        }
        assert!(
            ran.page
                .contains(r#"rpc_method="atoom.blob.v1alpha1.BlobService/Create""#),
            "{}",
            ran.page
        );
        assert!(!holds(&sent, CANARY) && !holds(&sent, CANARY_BASE64));
        assert!(!ran.page.contains(CANARY));
    }
}

#[test]
fn rust_log_is_the_level_of_what_is_sent_too() {
    let (port, sent) = collector();
    let env = [(
        "OTEL_EXPORTER_OTLP_ENDPOINT",
        format!("http://127.0.0.1:{port}"),
    )];
    program(false, Some("error"), &env);
    let sent = sent.lock().unwrap();
    assert!(holds(&sent, "atoom-blob-fs"), "nothing is sent");
    assert!(!holds(&sent, "temporary files"), "a line below the level");
}
