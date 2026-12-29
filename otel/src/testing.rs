//! Test support (feature `testing`): the one test of the telemetry of a thin main, through its binary. Without an address no
//! connection is made. With one, the log and the calls of the port arrive at a collector on loopback, spans only when traces are
//! on, the page of `--metrics` counts the calls, and no canary is in what is sent, read or written to stderr. A main takes it as a
//! development dependency alone.

#![allow(clippy::unwrap_used, clippy::expect_used, clippy::panic)] // a failed unwrap in a test is the failure

use std::ffi::OsString;
use std::io::{Read, Write};
use std::net::{TcpListener, TcpStream};
use std::os::unix::net::UnixStream;
use std::path::Path;
use std::process::{Child, Command, Stdio};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

/// A main and what its test does with it.
pub struct Main<'a> {
    /// The binary: `env!("CARGO_BIN_EXE_<name>")`.
    pub bin: &'a str,
    /// `service.name`.
    pub service: &'a str,
    /// Prepares the empty directory of one run and gives the arguments of the program, from the subcommand on, without
    /// `--metrics`.
    pub args: &'a dyn Fn(&Path) -> Vec<OsString>,
    /// The sockets the program serves, by their names in that directory.
    pub sockets: &'a [&'a str],
    /// The calls of one run.
    pub calls: &'a [Call<'a>],
    /// The message of a line that the program logs from `info`.
    pub log: &'a str,
    /// What the calls keep, send or get back: no telemetry may hold any of it. Give each form it can take, base64 too.
    pub canaries: &'a [&'a str],
}

/// One call in Connect's JSON.
pub struct Call<'a> {
    /// The socket's name.
    pub socket: &'a str,
    /// `atoom.<package>.<Name>Service/<Method>`.
    pub procedure: &'a str,
    /// The request.
    pub body: String,
    /// The HTTP status of the answer.
    pub status: u16,
}

/// What one run of the program left.
pub struct Ran {
    /// What it wrote to stderr.
    pub stderr: String,
    /// The answer of `GET /metrics`; empty without `--metrics`.
    pub page: String,
}

/// What a collector was sent: each request, head and body.
pub type Sent = Arc<Mutex<Vec<Vec<u8>>>>;

/// A TEST ONLY collector on loopback: it takes every request. Its port and what it takes.
#[must_use]
pub fn collector() -> (u16, Sent) {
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

/// Whether a request holds `text`.
#[must_use]
pub fn holds(sent: &[Vec<u8>], text: &str) -> bool {
    sent.iter()
        .any(|s| s.windows(text.len()).any(|w| w == text.as_bytes()))
}

impl Main<'_> {
    /// The test of the telemetry of this main.
    ///
    /// # Panics
    ///
    /// When the main does not do what the module says.
    pub fn check(&self) {
        self.without_an_address();
        self.with_an_address(false);
        self.with_an_address(true);
    }

    fn without_an_address(&self) {
        // The address the libraries take by themselves. When something of the machine holds the port, only the program is checked.
        let listener = TcpListener::bind("127.0.0.1:4318").ok();
        if let Some(l) = &listener {
            l.set_nonblocking(true).unwrap();
        } else {
            eprintln!("127.0.0.1:4318 is in use: the connections cannot be counted");
        }
        let traces = [("OTEL_TRACES_EXPORTER", "otlp".to_owned())];
        let ran = self.run(false, Some("info"), &traces);
        assert!(ran.stderr.contains(self.log), "{}", ran.stderr);
        self.no_canary("stderr", &ran.stderr);
        if let Some(l) = listener {
            assert!(l.accept().is_err(), "a connection was made");
        }
    }

    fn with_an_address(&self, traces: bool) {
        let (port, sent) = collector();
        let mut env = vec![(
            "OTEL_EXPORTER_OTLP_ENDPOINT",
            format!("http://127.0.0.1:{port}"),
        )];
        let mut paths = vec!["/v1/logs", "/v1/metrics"];
        if traces {
            env.push(("OTEL_TRACES_EXPORTER", "otlp".to_owned()));
            paths.push("/v1/traces");
        }
        // Without RUST_LOG: stderr has errors alone, and the log is sent from INFO.
        let ran = self.run(true, None, &env);
        assert!(!ran.stderr.contains(self.log), "{}", ran.stderr);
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
        for want in [self.service, self.log, "rpc.server.call.duration"] {
            assert!(holds(&sent, want), "{want} is not sent");
        }
        for call in self.calls {
            assert!(
                holds(&sent, call.procedure),
                "{} is not sent",
                call.procedure
            );
            // Other counters of a procedure start at 0; only a call makes a count of its duration.
            let label = format!(r#"rpc_method="{}""#, call.procedure);
            let counted = ran.page.lines().any(|l| {
                l.starts_with("rpc_server_call_duration_seconds_count{") && l.contains(&label)
            });
            assert!(counted, "{} is not counted: {}", call.procedure, ran.page);
        }
        for canary in self.canaries {
            assert!(!holds(&sent, canary), "{canary} is sent");
        }
        self.no_canary("the page of the metrics", &ran.page);
        self.no_canary("stderr", &ran.stderr);
    }

    fn no_canary(&self, place: &str, text: &str) {
        for canary in self.canaries {
            assert!(!text.contains(canary), "{canary} is in {place}: {text}");
        }
    }

    /// Starts the program with `env` and none of the machine's telemetry, makes the calls, reads the metrics when `metrics`, and
    /// stops it as a service manager does.
    ///
    /// # Panics
    ///
    /// When the program does not serve, answers a call with another status, or does not end well.
    #[must_use]
    pub fn run(&self, metrics: bool, level: Option<&str>, env: &[(&str, String)]) -> Ran {
        let dir = tempfile::tempdir().unwrap();
        let page = dir.path().join("m");
        let mut command = Command::new(self.bin);
        command
            .args((self.args)(dir.path()))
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
        command.env_remove("AWS_LAMBDA_RUNTIME_API");
        if let Some(level) = level {
            command.env("RUST_LOG", level);
        }
        command.envs(env.iter().cloned());
        let mut child = Running(command.spawn().expect("run the binary"));
        // A main may wait for a server of its own before it serves.
        let until = Instant::now() + Duration::from_secs(90);
        for socket in self.sockets {
            while UnixStream::connect(dir.path().join(socket)).is_err() {
                if let Some(status) = child.0.try_wait().unwrap() {
                    panic!("the main ended before it served: {status}");
                }
                assert!(Instant::now() < until, "no socket {socket} in 90 seconds");
                std::thread::sleep(Duration::from_millis(20));
            }
        }

        for call in self.calls {
            let answer = exchange(
                &dir.path().join(call.socket),
                &format!(
                    "POST /{} HTTP/1.1\r\nHost: unix\r\nContent-Type: application/json\r\nConnect-Protocol-Version: 1\r\n\
                     Content-Length: {}\r\nConnection: close\r\n\r\n{}",
                    call.procedure,
                    call.body.len(),
                    call.body
                ),
            );
            let status = format!("HTTP/1.1 {} ", call.status);
            assert!(answer.starts_with(&status), "{}: {answer}", call.procedure);
        }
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
