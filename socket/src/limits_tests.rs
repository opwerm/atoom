//! The limits of the connections: streams, frames, and the time an answer may take to be taken. The cases of the Go
//! `socket/answer_linux_test.go`.

use std::collections::HashMap;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, AtomicU32, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use atoom_common::atoom::common::v1alpha1::{Refusal, RefusalView};
use connectrpc::client::{CallOptions, call_server_stream, call_unary};
use connectrpc::error::ErrorCode;
use connectrpc::interceptor::{Interceptor, Next, UnaryRequest, UnaryResponse, async_trait};
use connectrpc::{CodecFormat, ConnectError, Payload};
use connectrpc::{RequestContext, Response, Router, ServiceStream, Spec, StreamType};
use connectrpc::{bidi_streaming_handler_fn, handler_fn, streaming_handler_fn};
use futures::StreamExt as _;
use futures::future::BoxFuture;
use rustls::pki_types::pem::PemObject as _;
use rustls::pki_types::{CertificateDer, ServerName};
use tokio::io::{AsyncRead, AsyncReadExt as _, AsyncWrite, AsyncWriteExt as _};
use tokio::net::UnixStream;

use super::{Limits, Stalled, Watch, answered};
use crate::guard::{Refuse, Refuser};
use crate::testing::pki::Ca;
use crate::{
    Allow, Authenticator, Client, DialConfig, ServerConfig, TlsConfig, TlsState, Workload, dial,
    dial_tls, serve, serve_tls,
};
use hyper_util::rt::TokioIo;

const UNARY: Spec = Spec::client("/atoom.test.v1.Limits/Unary", StreamType::Unary);
const STREAM: Spec = Spec::client("/atoom.test.v1.Limits/Stream", StreamType::ServerStream);
const UNARY_PATH: &str = "/atoom.test.v1.Limits/Unary";

const DATA: u8 = 0;
const HEADERS: u8 = 1;
const SETTINGS: u8 = 4;
const WINDOW_UPDATE: u8 = 8;
const CONTINUATION: u8 = 9;
const LARGEST_FRAME: usize = 16 << 10;

/// `Unary` answers a message of as many bytes as `field_path` says (the message it was sent when it says nothing), after all of
/// `together` calls arrived; `Stream` sends five messages with a pause of as many milliseconds as `field_path` says.
fn router(together: usize) -> Router {
    let arrived = Arc::new(tokio::sync::Barrier::new(together));
    Router::new()
        .route(
            "atoom.test.v1.Limits",
            "Unary",
            handler_fn(move |_: RequestContext, r: Refusal| {
                let arrived = arrived.clone();
                async move {
                    arrived.wait().await;
                    let reason = r.field_path.parse().map_or(r.reason, |n| "a".repeat(n));
                    Response::ok(Refusal {
                        reason,
                        ..Refusal::default()
                    })
                }
            }),
        )
        .route_server_stream(
            "atoom.test.v1.Limits",
            "Stream",
            streaming_handler_fn(|_: RequestContext, r: Refusal| async move {
                let pause = Duration::from_millis(r.field_path.parse().unwrap_or(0));
                let s: ServiceStream<Refusal> =
                    Box::pin(futures::stream::unfold(0, move |n| async move {
                        if n == 5 {
                            return None;
                        }
                        tokio::time::sleep(pause).await;
                        Some((Ok(Refusal::default()), n + 1))
                    }));
                Response::ok(s)
            }),
        )
        // `Bidi` answers each message as it comes.
        .route_bidi_stream(
            "atoom.test.v1.Limits",
            "Bidi",
            bidi_streaming_handler_fn(
                |_: RequestContext, requests: ServiceStream<Refusal>| async move {
                    let s: ServiceStream<Refusal> =
                        Box::pin(requests.map(|r| r.map(|_| Refusal::default())));
                    Response::ok(s)
                },
            ),
        )
}

struct Token;

impl Authenticator for Token {
    fn authenticate<'a>(
        &'a self,
        headers: &'a http::HeaderMap,
        _: &'a TlsState,
    ) -> BoxFuture<'a, Result<Workload, &'static str>> {
        Box::pin(async move {
            headers.get(http::header::AUTHORIZATION).ok_or("missing")?;
            Ok(Workload::new("https://issuer.example", "ns", "name"))
        })
    }
}

struct Net {
    addr: String,
    ca: Ca,
}

/// Serves the router on the network listener, until the test's runtime ends.
async fn serve_net(mut cfg: TlsConfig) -> Net {
    let ca = Ca::new("atoom test CA");
    (cfg.cert_file, cfg.key_file) = ca.server_files(&["127.0.0.1"]);
    cfg = cfg
        .with_authenticator(Token)
        .with_allow(Allow::check_caller(|_, _| Ok(())));
    let free = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    cfg.listen = free.local_addr().unwrap().to_string();
    drop(free);
    let addr = cfg.listen.clone();
    tokio::spawn(serve_tls(cfg, router(1), std::future::pending()));
    while tokio::net::TcpStream::connect(&addr).await.is_err() {
        tokio::time::sleep(Duration::from_millis(10)).await;
    }
    Net { addr, ca }
}

/// Serves the router on a UNIX socket in a fresh directory.
async fn serve_unix(mut cfg: ServerConfig, together: usize) -> (tempfile::TempDir, PathBuf) {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("s");
    cfg.socket = path.clone();
    tokio::spawn(serve(cfg, router(together), std::future::pending()));
    while !path.exists() {
        tokio::time::sleep(Duration::from_millis(10)).await;
    }
    (dir, path)
}

trait Stream: AsyncRead + AsyncWrite + Unpin + Send {}
impl<T: AsyncRead + AsyncWrite + Unpin + Send> Stream for T {}

impl Net {
    async fn tls(&self, alpn: &str) -> Box<dyn Stream> {
        let mut roots = rustls::RootCertStore::empty();
        for c in CertificateDer::pem_file_iter(self.ca.file()).unwrap() {
            roots.add(c.unwrap()).unwrap();
        }
        let provider = Arc::new(rustls::crypto::aws_lc_rs::default_provider());
        let mut tls = rustls::ClientConfig::builder_with_provider(provider)
            .with_safe_default_protocol_versions()
            .unwrap()
            .with_root_certificates(roots)
            .with_no_client_auth();
        tls.alpn_protocols = vec![alpn.as_bytes().to_vec()];
        let tcp = tokio::net::TcpStream::connect(&self.addr).await.unwrap();
        let s = tokio_rustls::TlsConnector::from(Arc::new(tls))
            .connect(ServerName::try_from("127.0.0.1").unwrap(), tcp)
            .await
            .unwrap();
        Box::new(s)
    }

    async fn peer(&self, window: u32) -> Peer2 {
        Peer2::new(self.tls("h2").await, window).await
    }
}

async fn unix_peer(path: &Path, window: u32) -> Peer2 {
    Peer2::new(Box::new(UnixStream::connect(path).await.unwrap()), window).await
}

#[derive(Default)]
struct Seen {
    /// How many streams the server allows.
    streams: AtomicU32,
    /// Streams whose answer arrived whole.
    ended: AtomicUsize,
    data: AtomicUsize,
    closed: AtomicBool,
    /// The receive window of a stream the server announced (`SETTINGS`), and what it added to the window of the connection.
    window: AtomicU32,
    granted: AtomicU32,
}

/// A client of HTTP/2 written by hand, so that it decides what it takes.
struct Peer2 {
    write: tokio::io::WriteHalf<Box<dyn Stream>>,
    seen: Arc<Seen>,
    reader: tokio::task::JoinHandle<()>,
}

impl Drop for Peer2 {
    fn drop(&mut self) {
        self.reader.abort();
    }
}

fn frame(kind: u8, flags: u8, stream: u32, payload: &[u8]) -> Vec<u8> {
    let len = u32::try_from(payload.len()).unwrap().to_be_bytes();
    let mut out = vec![len[1], len[2], len[3], kind, flags];
    out.extend_from_slice(&stream.to_be_bytes());
    out.extend_from_slice(payload);
    out
}

impl Peer2 {
    async fn new(stream: Box<dyn Stream>, window: u32) -> Self {
        let (mut read, mut write) = tokio::io::split(stream);
        let mut hello = b"PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n".to_vec();
        let mut setting = vec![0, 4];
        setting.extend_from_slice(&window.to_be_bytes());
        hello.extend(frame(SETTINGS, 0, 0, &setting));
        // The acknowledgement of the server's settings, sent ahead: it is all this client would ever have to answer.
        write.write_all(&hello).await.unwrap();
        write.flush().await.unwrap();
        let seen = Arc::new(Seen::default());
        let s = seen.clone();
        let reader = tokio::spawn(async move {
            let mut head = [0; 9];
            while read.read_exact(&mut head).await.is_ok() {
                let len = u32::from_be_bytes([0, head[0], head[1], head[2]]) as usize;
                let mut body = vec![0; len];
                if read.read_exact(&mut body).await.is_err() {
                    break;
                }
                if head[3] == SETTINGS && head[4] & 1 == 0 {
                    for c in body.as_chunks::<6>().0 {
                        let value = u32::from_be_bytes([c[2], c[3], c[4], c[5]]);
                        if c[..2] == [0, 3] {
                            s.streams.store(value, Ordering::SeqCst);
                        }
                        if c[..2] == [0, 4] {
                            s.window.store(value, Ordering::SeqCst);
                        }
                    }
                }
                if head[3] == WINDOW_UPDATE && head[5..] == [0; 4] {
                    let add = u32::from_be_bytes([body[0], body[1], body[2], body[3]]);
                    s.granted.fetch_add(add, Ordering::SeqCst);
                }
                if head[3] == DATA {
                    s.data.fetch_add(len, Ordering::SeqCst);
                    if head[4] & 1 != 0 {
                        s.ended.fetch_add(1, Ordering::SeqCst);
                    }
                }
            }
            s.closed.store(true, Ordering::SeqCst);
        });
        let mut p = Self {
            write,
            seen,
            reader,
        };
        wait("the server's settings", || {
            p.seen.streams.load(Ordering::SeqCst) != 0
        })
        .await;
        p.send(&frame(SETTINGS, 1, 0, &[])).await;
        p
    }

    async fn send(&mut self, b: &[u8]) {
        // A connection the server dropped takes nothing more: what the test asserts is that it was dropped.
        let _ = tokio::time::timeout(Duration::from_secs(10), async {
            self.write.write_all(b).await?;
            self.write.flush().await
        })
        .await;
    }

    fn closed(&self) -> bool {
        self.seen.closed.load(Ordering::SeqCst)
    }

    /// Takes the answer of the stream very slowly until the server gives up, and says how long that took.
    async fn take_slowly(&mut self, id: u32, limit: Duration) -> Duration {
        let begin = Instant::now();
        while !self.closed() {
            assert_eq!(
                self.seen.ended.load(Ordering::SeqCst),
                0,
                "the answer arrived whole: the client was not slow enough"
            );
            assert!(
                begin.elapsed() < limit,
                "the stream is still open after {limit:?}, {} bytes taken",
                self.seen.data.load(Ordering::SeqCst)
            );
            self.send(&frame(WINDOW_UPDATE, 0, id, &1_u32.to_be_bytes()))
                .await;
            tokio::time::sleep(Duration::from_millis(200)).await;
        }
        begin.elapsed()
    }
}

async fn wait(what: &str, ok: impl Fn() -> bool) {
    let begin = Instant::now();
    while !ok() {
        assert!(
            begin.elapsed() < Duration::from_secs(20),
            "not in time: {what}"
        );
        tokio::time::sleep(Duration::from_millis(10)).await;
    }
}

/// A header field, not indexed and not compressed.
fn literal(out: &mut Vec<u8>, name: &str, value: &str) {
    out.push(0);
    for s in [name, value] {
        let mut n = s.len();
        if n < 127 {
            out.push(u8::try_from(n).unwrap());
        } else {
            out.push(127);
            n -= 127;
            while n >= 128 {
                out.push(u8::try_from(n & 0x7f).unwrap() | 0x80);
                n >>= 7;
            }
            out.push(u8::try_from(n).unwrap());
        }
        out.extend_from_slice(s.as_bytes());
    }
}

/// The frames of one request: its head, with a header of `pad` bytes, and its body.
fn request(id: u32, token: bool, pad: usize, body: &[u8], end: bool) -> Vec<u8> {
    let mut head = vec![0x83, 0x87]; // :method POST, :scheme https
    literal(&mut head, ":path", UNARY_PATH);
    literal(&mut head, ":authority", "localhost");
    literal(&mut head, "content-type", "application/json");
    if token {
        literal(&mut head, "authorization", "Bearer ns/name");
    }
    if pad > 0 {
        literal(&mut head, "x-pad", &"x".repeat(pad));
    }
    let mut out = Vec::new();
    let pieces: Vec<&[u8]> = head.chunks(LARGEST_FRAME).collect();
    for (i, piece) in pieces.iter().enumerate() {
        let mut flags = if i + 1 == pieces.len() { 4 } else { 0 };
        if i == 0 && end && body.is_empty() {
            flags |= 1;
        }
        let kind = if i == 0 { HEADERS } else { CONTINUATION };
        out.extend(frame(kind, flags, id, piece));
    }
    let pieces: Vec<&[u8]> = body.chunks(LARGEST_FRAME).collect();
    for (i, piece) in pieces.iter().enumerate() {
        let flags = u8::from(i + 1 == pieces.len() && end);
        out.extend(frame(DATA, flags, id, piece));
    }
    out
}

#[cfg(target_os = "linux")]
fn resident_mib() -> usize {
    let status = std::fs::read_to_string("/proc/self/status").unwrap();
    let kib = status
        .lines()
        .find_map(|l| l.strip_prefix("VmRSS:"))
        .and_then(|v| v.split_whitespace().next())
        .unwrap();
    kib.parse::<usize>().unwrap() >> 10
}

/// Runs in a process of its own, so that the memory it measures is its own.
#[cfg(target_os = "linux")] // /proc
#[test]
fn refused_streams_are_bounded() {
    const ALONE: &str = "ATOOM_LIMITS_ALONE";
    if std::env::var_os(ALONE).is_none() {
        let status = std::process::Command::new(std::env::current_exe().unwrap())
            .args([
                "limits::tests::refused_streams_are_bounded",
                "--exact",
                "--nocapture",
            ])
            .env(ALONE, "1")
            .status()
            .unwrap();
        assert!(status.success(), "{status}");
        return;
    }
    tokio::runtime::Builder::new_multi_thread()
        .worker_threads(3)
        .enable_all()
        .build()
        .unwrap()
        .block_on(async {
            for conns in [64, 128] {
                for (shape, pad, body) in [
                    ("long headers", 30 << 10, 0),
                    ("the largest frame", 0, LARGEST_FRAME),
                ] {
                    let mut cfg = acceptance(0, Duration::from_secs(3));
                    cfg.refusal_timeout = Duration::from_secs(3);
                    let n = serve_net(cfg).await;
                    let start = resident_mib();
                    let (mut peak, mut sent) = (0, 0);
                    // Each client writes on its own: a server that reads no further blocks a write until it closes the connection.
                    let mut writes = tokio::task::JoinSet::new();
                    let mut frames = Arc::new(Vec::new());
                    for _ in 0..conns {
                        let mut p = n.peer(0).await;
                        let streams = p.seen.streams.load(Ordering::SeqCst);
                        if frames.is_empty() {
                            let mut all = Vec::new();
                            for s in 0..streams {
                                let b = vec![0; body];
                                all.extend(request(2 * s + 1, false, pad, &b, body == 0));
                            }
                            frames = Arc::new(all);
                        }
                        let frames = frames.clone();
                        writes.spawn(async move {
                            p.send(&frames).await;
                            p
                        });
                        sent += streams;
                        peak = peak.max(resident_mib().saturating_sub(start));
                    }
                    let peers = writes.join_all().await;
                    for _ in 0..10 {
                        tokio::time::sleep(Duration::from_millis(50)).await;
                        peak = peak.max(resident_mib().saturating_sub(start));
                    }
                    println!("{conns} connections, {shape}: {sent} streams, at most {peak} MiB above the start");
                    assert!(peak < 150, "{peak} MiB above the start; want below 150");
                    wait("every connection ended", || peers.iter().all(Peer2::closed)).await;
                }
            }
        });
}

fn short_refusal_long_answer() -> (TlsConfig, ServerConfig) {
    let mut net = TlsConfig::new("", "", "");
    let mut unix = ServerConfig::new("");
    net.refusal_timeout = Duration::from_secs(1);
    unix.refusal_timeout = Duration::from_secs(1);
    net.answer_timeout = Duration::from_secs(60);
    unix.answer_timeout = Duration::from_secs(60);
    (net, unix)
}

#[tokio::test]
async fn a_refused_call_has_a_fixed_time() {
    let (net, mut unix) = short_refusal_long_answer();
    unix.allow = Allow::Uids(Vec::new());
    let n = serve_net(net).await;
    let (_dir, path) = serve_unix(unix, 1).await;
    for (name, mut p) in [
        ("the network listener", n.peer(0).await),
        ("a UNIX socket", unix_peer(&path, 0).await),
    ] {
        p.send(&request(1, false, 0, b"{}", true)).await;
        let took = p.take_slowly(1, Duration::from_secs(8)).await;
        println!("{name}: ended after {took:?}");
    }
}

/// Over HTTP/1.1 the fixed time of a refusal stands while it waits in the buffer of the connection, and ends once it is written.
#[tokio::test]
async fn an_http1_refusal_in_the_buffer_keeps_its_time() {
    let fixed = Duration::from_millis(500);
    let limits = Limits::new(0, 0, Duration::from_secs(60), fixed, 100).unwrap();
    let service = connectrpc::ConnectRpcService::new(Router::new()).with_interceptor(Refuser);
    for taken in [false, true] {
        // A transport that holds 16 bytes: the rest stays with the server until the client reads.
        let (mut client, server) = tokio::io::duplex(16);
        let watch = Arc::new(Watch::default());
        let (service, answers) = (service.clone(), watch.clone());
        let svc = hyper::service::service_fn(move |req: http::Request<hyper::body::Incoming>| {
            let refuse = Refuse {
                code: connectrpc::error::ErrorCode::PermissionDenied,
                reason: "caller",
            };
            answered(service.clone(), req, Err(refuse), answers.clone(), limits)
        });
        let conn = hyper::server::conn::http1::Builder::new().serve_connection(
            TokioIo::new(Stalled::new(server, limits.answer, watch.clone())),
            svc,
        );
        let conn = tokio::spawn(conn);
        let head = format!(
            "POST {UNARY_PATH} HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{{}}"
        );
        client.write_all(head.as_bytes()).await.unwrap();
        let reader = tokio::spawn(async move {
            let mut got = [0; 4096];
            while taken && client.read(&mut got).await.is_ok_and(|n| n > 0) {}
            std::future::pending::<()>().await;
        });
        let late = tokio::time::timeout(fixed * 6, watch.late()).await;
        assert_eq!(late.is_err(), taken, "the refusal was taken: {taken}");
        reader.abort();
        conn.abort();
    }
}

#[tokio::test]
async fn a_call_over_the_read_limit_has_a_fixed_time() {
    let (net, _) = short_refusal_long_answer();
    let n = serve_net(net.with_read_max_bytes(1 << 10)).await;
    let mut p = n.peer(0).await;
    p.send(&request(1, true, 0, &[b' '; 4 << 10], true)).await;
    p.take_slowly(1, Duration::from_secs(8)).await;
}

#[tokio::test]
async fn an_answer_that_makes_no_progress_is_ended() {
    let limit = Duration::from_secs(1);
    let n = serve_net(TlsConfig::new("", "", "").with_connection_limits(0, 0, limit)).await;
    let cfg = ServerConfig::new("").with_connection_limits(0, 0, limit);
    let (_dir, path) = serve_unix(cfg, 1).await;
    let ask = br#"{"fieldPath":"100000"}"#;
    for mut p in [n.peer(0).await, unix_peer(&path, 0).await] {
        p.send(&request(1, true, 0, ask, true)).await;
        wait("nothing taken", || p.closed()).await;
    }
    for mut p in [n.peer(0).await, unix_peer(&path, 0).await] {
        p.send(&request(1, true, 0, ask, true)).await;
        p.take_slowly(1, Duration::from_secs(10)).await;
    }
}

/// `Duration::MAX` is no limit, as it is for the accept timeout.
#[tokio::test]
async fn an_answer_timeout_of_the_maximum_is_no_limit() {
    let none = Duration::MAX;
    let n = serve_net(TlsConfig::new("", "", "").with_connection_limits(0, 0, none)).await;
    let cfg = ServerConfig::new("").with_connection_limits(0, 0, none);
    let (_dir, path) = serve_unix(cfg, 1).await;
    for mut p in [n.peer(1 << 16).await, unix_peer(&path, 1 << 16).await] {
        p.send(&request(1, true, 0, b"{}", true)).await;
        wait("the answer", || p.seen.ended.load(Ordering::SeqCst) == 1).await;
        assert!(!p.closed());
    }
}

#[tokio::test]
async fn an_http1_answer_that_is_not_read_is_ended() {
    let limit = Duration::from_secs(1);
    let n = serve_net(TlsConfig::new("", "", "").with_connection_limits(0, 0, limit)).await;
    let mut c = n.tls("http/1.1").await;
    let body = format!(r#"{{"fieldPath":"{}"}}"#, 32 << 20);
    let head = format!(
        "POST {UNARY_PATH} HTTP/1.1\r\nHost: localhost\r\nAuthorization: Bearer ns/name\r\nContent-Type: application/json\r\nContent-Length: {}\r\n\r\n{body}",
        body.len()
    );
    c.write_all(head.as_bytes()).await.unwrap();
    c.flush().await.unwrap();
    tokio::time::sleep(Duration::from_secs(5)).await;
    let mut got = Vec::new();
    let _ = tokio::time::timeout(Duration::from_secs(10), c.read_to_end(&mut got))
        .await
        .expect("the connection is closed");
    assert!(got.len() < 32 << 20, "the whole answer arrived");
}

/// A reader that takes a little at a time gets the whole answer: what counts is that bytes go on leaving, not that a third of a
/// send buffer of the system is free within the time.
#[cfg(target_os = "linux")]
#[tokio::test]
async fn a_slow_reader_over_http1_gets_the_whole_answer() {
    const SIZE: usize = 16 << 20;
    let limit = Duration::from_secs(3);
    let n = serve_net(TlsConfig::new("", "", "").with_connection_limits(0, 0, limit)).await;
    let mut c = n.tls("http/1.1").await;
    let body = format!(r#"{{"fieldPath":"{SIZE}"}}"#);
    let head = format!(
        "POST {UNARY_PATH} HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\nAuthorization: Bearer ns/name\r\nContent-Type: application/json\r\nContent-Length: {}\r\n\r\n{body}",
        body.len()
    );
    c.write_all(head.as_bytes()).await.unwrap();
    c.flush().await.unwrap();
    // 256 KiB a second for 12 seconds, then as fast as it comes.
    let until = Instant::now() + Duration::from_secs(12);
    let (mut got, mut buf) = (0, vec![0u8; 128 << 10]);
    loop {
        if Instant::now() < until {
            tokio::time::sleep(Duration::from_millis(500)).await;
        }
        let mut filled = 0;
        while filled < buf.len() {
            match c.read(&mut buf[filled..]).await {
                Ok(0) | Err(_) => break,
                Ok(m) => filled += m,
            }
        }
        got += filled;
        if filled < buf.len() {
            break;
        }
    }
    assert!(got > SIZE, "{got} of {SIZE} bytes arrived");
}

async fn large_and_slow(c: Client, what: &str) {
    let big = "a".repeat((4 << 20) - 64);
    let begin = Instant::now();
    let got = call_unary::<_, Refusal, RefusalView>(
        &c.transport(),
        &c.config(),
        UNARY,
        Refusal {
            reason: big.clone(),
            ..Refusal::default()
        },
        CallOptions::default(),
    )
    .await
    .unwrap()
    .into_view()
    .to_owned_message();
    assert!(got.reason == big, "{what}: the message changed");
    println!("{what}: 4 MiB each way in {:?}", begin.elapsed());
    let mut stream = call_server_stream::<_, Refusal, RefusalView>(
        &c.transport(),
        &c.config(),
        STREAM,
        Refusal {
            field_path: "2500".into(),
            ..Refusal::default()
        },
        CallOptions::default(),
    )
    .await
    .unwrap();
    let mut n = 0;
    while stream.message().await.unwrap().is_some() {
        n += 1;
    }
    assert_eq!(n, 5, "{what}: a slow stream");
}

/// The times are wide, for a busy machine: each piece of an answer has 2 s, and the stream is quiet for longer than that.
#[tokio::test]
async fn large_honest_messages_and_slow_streams_arrive() {
    let limit = Duration::from_secs(2);
    let n = serve_net(TlsConfig::new("", "", "").with_connection_limits(0, 0, limit)).await;
    let dir = tempfile::tempdir().unwrap();
    let token = dir.path().join("token");
    crate::testing::pki::write_file(&token, b"ns/name\n");
    large_and_slow(
        dial_tls(DialConfig::new(&n.addr, n.ca.file(), &token)).unwrap(),
        "TLS",
    )
    .await;
    let cfg = ServerConfig::new("").with_connection_limits(0, 0, limit);
    let (_dir, path) = serve_unix(cfg, 1).await;
    large_and_slow(dial(&path), "UNIX").await;
}

#[tokio::test]
async fn http1_keep_alive_outlives_the_answer_timeout() {
    // Wide times, for a busy machine.
    let cfg = ServerConfig::new("").with_connection_limits(0, 0, Duration::from_secs(2));
    let (_dir, path) = serve_unix(cfg, 1).await;
    let mut c = UnixStream::connect(&path).await.unwrap();
    for _ in 0..3 {
        call_http1(&mut c).await;
        tokio::time::sleep(Duration::from_secs(3)).await;
    }
}

const HTTP1_HEAD: &str = "POST /atoom.test.v1.Limits/Unary HTTP/1.1\r\nHost: localhost\r\n\
                          Content-Type: application/json\r\nContent-Length: 2\r\n\r\n";

/// One call over HTTP/1.1 on `c`, and its whole answer.
async fn call_http1(c: &mut UnixStream) {
    c.write_all(format!("{HTTP1_HEAD}{{}}").as_bytes())
        .await
        .unwrap();
    http1_answer(c).await;
}

async fn http1_answer(c: &mut (impl AsyncRead + Unpin)) {
    let mut got = Vec::new();
    // The answer comes in chunks; the last one is empty.
    while !got.ends_with(b"0\r\n\r\n") {
        let mut b = [0; 1024];
        let n = tokio::time::timeout(Duration::from_secs(10), c.read(&mut b))
            .await
            .unwrap_or_else(|_| panic!("no whole answer: {}", String::from_utf8_lossy(&got)))
            .unwrap();
        assert_ne!(n, 0, "the connection was closed: {got:?}");
        got.extend_from_slice(&b[..n]);
    }
    assert!(got.starts_with(b"HTTP/1.1 200"), "{got:?}");
}

#[tokio::test]
async fn a_unix_connection_with_no_whole_head_in_time_ends() {
    let time = Duration::from_secs(2);
    let mut cfg = ServerConfig::new("");
    cfg.head_timeout = time;
    let (_dir, path) = serve_unix(cfg, 1).await;
    let ends = async |sent: &[u8]| {
        let begin = Instant::now();
        let mut c = UnixStream::connect(&path).await.unwrap();
        c.write_all(sent).await.unwrap();
        assert!(
            closed_within(&mut c, Duration::from_secs(20)).await,
            "kept: {sent:?}"
        );
        assert!(begin.elapsed() >= time, "{:?} {sent:?}", begin.elapsed());
    };
    tokio::join!(
        ends(b""),
        ends(b"POST /atoom.test.v1.Limits/Unary HTTP/1.1\r\nHost: localhost\r\n"),
        ends(b"PRI * HT"),
    );
}

/// What began in time stays, however quiet it is then. The times are wide, for a busy machine.
#[tokio::test]
async fn a_unix_connection_that_began_is_kept_while_quiet() {
    let time = Duration::from_secs(5);
    let quiet = time + Duration::from_secs(3);
    let mut cfg = ServerConfig::new("");
    cfg.head_timeout = time;
    let (_dir, path) = serve_unix(cfg, 1).await;
    let keep_alive = async {
        let mut c = UnixStream::connect(&path).await.unwrap();
        call_http1(&mut c).await;
        tokio::time::sleep(quiet).await;
        call_http1(&mut c).await;
    };
    let slow_body = async {
        let mut c = UnixStream::connect(&path).await.unwrap();
        c.write_all(HTTP1_HEAD.as_bytes()).await.unwrap();
        tokio::time::sleep(quiet).await;
        c.write_all(b"{}").await.unwrap();
        http1_answer(&mut c).await;
    };
    // The preface of HTTP/2 and no call yet, as a client that connects ahead of its calls.
    let no_call_yet = async {
        let mut p = unix_peer(&path, 1 << 16).await;
        tokio::time::sleep(quiet).await;
        assert!(!p.closed());
        p.send(&request(1, true, 0, b"{}", true)).await;
        wait("the call", || p.seen.ended.load(Ordering::SeqCst) == 1).await;
    };
    let long_stream = async {
        let c = dial(&path);
        let pause = (quiet.as_millis() / 4).to_string();
        let mut stream = call_server_stream::<_, Refusal, RefusalView>(
            &c.transport(),
            &c.config(),
            STREAM,
            Refusal {
                field_path: pause,
                ..Refusal::default()
            },
            CallOptions::default(),
        )
        .await
        .unwrap();
        let mut got = 0;
        while stream.message().await.unwrap().is_some() {
            got += 1;
        }
        assert_eq!(got, 5);
    };
    tokio::join!(keep_alive, slow_body, no_call_yet, long_stream);
}

const HTTP1_TOKEN_HEAD: &str = "POST /atoom.test.v1.Limits/Unary HTTP/1.1\r\nHost: localhost\r\n\
                                Authorization: Bearer ns/name\r\n\
                                Content-Type: application/json\r\nContent-Length: 2\r\n\r\n";

/// Between two calls over HTTP/1.1 a connection of the network listener has the idle time, not the time of a head.
#[tokio::test]
async fn a_quiet_http1_connection_of_the_network_listener_is_kept() {
    let n = serve_net(TlsConfig::new("", "", "")).await;
    let mut c = n.tls("http/1.1").await;
    for quiet in [0, 12] {
        tokio::time::sleep(Duration::from_secs(quiet)).await;
        c.write_all(format!("{HTTP1_TOKEN_HEAD}{{}}").as_bytes())
            .await
            .unwrap();
        c.flush().await.unwrap();
        http1_answer(&mut c).await;
    }
}

/// The preface of HTTP/2 and no call yet, as a client that connects ahead of its calls: the preface time does not end it.
#[tokio::test]
async fn a_network_connection_with_its_preface_and_no_call_yet_is_kept() {
    let time = Duration::from_secs(3);
    let mut cfg = acceptance(0, Duration::from_secs(60));
    cfg.preface_timeout = time;
    let n = serve_net(cfg).await;
    let mut p = n.peer(1 << 16).await;
    tokio::time::sleep(time + Duration::from_secs(2)).await;
    assert!(!p.closed());
    p.send(&request(1, true, 0, b"{}", true)).await;
    wait("the call", || p.seen.ended.load(Ordering::SeqCst) == 1).await;
}

/// A head that has begun and is not whole ends: on a new connection with the preface time, after a call with the idle time, and
/// while the connection is not accepted with its accept time.
#[tokio::test]
async fn a_half_head_on_the_network_listener_ends() {
    let half = &HTTP1_TOKEN_HEAD.as_bytes()[..60];
    let time = Duration::from_secs(3);
    // The preface time alone: the others stay long.
    let mut cfg = acceptance(0, Duration::from_secs(60));
    cfg.preface_timeout = time;
    let new = serve_net(cfg).await;
    // The idle time after a call.
    let mut cfg = TlsConfig::new("", "", "");
    cfg.idle_timeout = time;
    let called = serve_net(cfg).await;
    // The accept time, with a head after a refused call.
    let never = serve_net(acceptance(0, time)).await;
    let ends = async |n: &Net, first: Option<&str>| {
        let begin = Instant::now();
        let mut c = n.tls("http/1.1").await;
        if let Some(head) = first {
            c.write_all(format!("{head}{{}}").as_bytes()).await.unwrap();
            c.flush().await.unwrap();
            let mut b = [0; 1024];
            let mut got = Vec::new();
            while !got.ends_with(b"0\r\n\r\n") && !got.ends_with(b"}") {
                let n = c.read(&mut b).await.unwrap();
                assert_ne!(n, 0, "closed before the answer: {got:?}");
                got.extend_from_slice(&b[..n]);
            }
        }
        c.write_all(half).await.unwrap();
        c.flush().await.unwrap();
        assert!(
            closed_within(&mut c, Duration::from_secs(30)).await,
            "kept after {first:?}"
        );
        assert!(begin.elapsed() >= time, "{:?} {first:?}", begin.elapsed());
    };
    tokio::join!(
        ends(&new, None),
        ends(&called, Some(HTTP1_TOKEN_HEAD)),
        ends(&never, Some(HTTP1_HEAD)),
    );
}

#[tokio::test]
async fn the_head_of_a_request_on_a_unix_socket_is_bounded() {
    let (_dir, path) = serve_unix(ServerConfig::new(""), 1).await;
    // The bound is that of the buffer, which is filled in reads of up to its size: a head of less than twice of it may pass.
    for (pad, status) in [(32 << 10, "HTTP/1.1 200"), (200 << 10, "HTTP/1.1 431")] {
        let mut c = UnixStream::connect(&path).await.unwrap();
        let head = HTTP1_HEAD.replace("Host:", &format!("X-Pad: {}\r\nHost:", "x".repeat(pad)));
        // A server that refuses may close before all of it is written.
        let _ = c.write_all(format!("{head}{{}}").as_bytes()).await;
        let mut got = [0; 12];
        tokio::time::timeout(Duration::from_secs(20), c.read_exact(&mut got))
            .await
            .expect("an answer")
            .unwrap();
        assert_eq!(String::from_utf8_lossy(&got), status, "{pad} bytes");
    }
}

#[tokio::test]
async fn the_receive_window_is_announced() {
    let window = 1 << 18;
    let mut cfg = TlsConfig::new("", "", "");
    cfg.receive_window = window;
    let n = serve_net(cfg).await;
    let p = n.peer(1 << 16).await;
    wait("the window of the connection", || {
        p.seen.granted.load(Ordering::SeqCst) != 0
    })
    .await;
    assert_eq!(p.seen.window.load(Ordering::SeqCst), window);
    assert_eq!(p.seen.granted.load(Ordering::SeqCst), window - 65_535);
}

/// 0 is the default of the read limit, on both listeners.
#[tokio::test]
async fn a_read_limit_of_zero_is_the_default() {
    let n = serve_net(TlsConfig::new("", "", "").with_read_max_bytes(0)).await;
    let (_dir, path) = serve_unix(ServerConfig::new("").with_read_max_bytes(0), 1).await;
    let dir = tempfile::tempdir().unwrap();
    let token = dir.path().join("token");
    crate::testing::pki::write_file(&token, b"ns/name\n");
    let net = dial_tls(DialConfig::new(&n.addr, n.ca.file(), &token)).unwrap();
    for c in [net, dial(&path)] {
        for (size, taken) in [(1, true), (5 << 20, false)] {
            let answer = call_unary::<_, Refusal, RefusalView>(
                &c.transport(),
                &c.config(),
                UNARY,
                Refusal {
                    reason: "a".repeat(size),
                    ..Refusal::default()
                },
                CallOptions::default(),
            )
            .await;
            assert_eq!(answer.is_ok(), taken, "{size} bytes: {:?}", answer.err());
        }
    }
}

/// A host's interceptor that answers by itself, as from a cache.
struct Cached;

#[async_trait]
impl Interceptor for Cached {
    async fn intercept_unary(
        &self,
        req: UnaryRequest,
        next: Next<'_>,
    ) -> Result<UnaryResponse, ConnectError> {
        if req.ctx.headers().get("x-pad").is_none() {
            return next.run(req).await;
        }
        let answer = format!(r#"{{"reason":"{}"}}"#, "a".repeat(2 << 20));
        Ok(connectrpc::Response::new(Payload::new(
            answer.into(),
            CodecFormat::Json,
        )))
    }
}

/// The answer of a host's interceptor is the answer of an admitted call: it has the time of each piece, not the one time of a
/// refusal.
#[tokio::test]
async fn an_answer_of_a_hosts_interceptor_is_not_a_refusal() {
    let (net, unix) = short_refusal_long_answer();
    let n = serve_net(net.with_interceptor(Cached)).await;
    let (_dir, path) = serve_unix(unix.with_interceptor(Cached), 1).await;
    for mut p in [n.peer(1 << 16).await, unix_peer(&path, 1 << 16).await] {
        p.send(&request(1, true, 1, b"{}", true)).await;
        // 64 KiB each 100 ms: longer than the 1 s of a refusal, however fast the machine is.
        let more = (1_u32 << 16).to_be_bytes();
        let begin = Instant::now();
        let mut other = false;
        while p.seen.ended.load(Ordering::SeqCst) < 2 {
            assert!(!p.closed(), "closed after {:?}", begin.elapsed());
            assert!(begin.elapsed() < Duration::from_secs(30));
            p.send(&frame(WINDOW_UPDATE, 0, 0, &more)).await;
            p.send(&frame(WINDOW_UPDATE, 0, 1, &more)).await;
            tokio::time::sleep(Duration::from_millis(100)).await;
            if !other && begin.elapsed() > Duration::from_millis(1500) {
                p.send(&request(3, true, 0, b"{}", true)).await;
                other = true;
            }
        }
        assert!(p.seen.data.load(Ordering::SeqCst) > 2 << 20);
    }
}

/// An authenticator that answers nothing until it is ready, as one that waits for its key set.
struct Late {
    ready: Arc<AtomicBool>,
    asked: Arc<AtomicUsize>,
}

impl Authenticator for Late {
    fn authenticate<'a>(
        &'a self,
        headers: &'a http::HeaderMap,
        tls: &'a TlsState,
    ) -> BoxFuture<'a, Result<Workload, &'static str>> {
        self.asked.fetch_add(1, Ordering::SeqCst);
        if self.ready.load(Ordering::SeqCst) {
            Token.authenticate(headers, tls)
        } else {
            Box::pin(std::future::pending())
        }
    }
}

/// Calls that the client gave up during the check give their turn to later ones: a connection that is not accepted yet goes on
/// being examined, and its first call succeeds once the authenticator can verify it.
#[tokio::test(flavor = "multi_thread", worker_threads = 3)]
async fn calls_given_up_during_the_check_leave_room_for_others() {
    let ready = Arc::new(AtomicBool::new(false));
    let asked = Arc::new(AtomicUsize::new(0));
    let ca = Ca::new("atoom test CA");
    let (cert, key) = ca.server_files(&["127.0.0.1"]);
    let free = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let addr = free.local_addr().unwrap().to_string();
    drop(free);
    let cfg = TlsConfig::new(&addr, &cert, &key)
        .with_acceptance_limits(0, Duration::from_secs(60))
        .with_authenticator(Late {
            ready: ready.clone(),
            asked: asked.clone(),
        })
        .with_allow(Allow::check_caller(|_, _| Ok(())));
    tokio::spawn(serve_tls(cfg, router(1), std::future::pending()));
    while tokio::net::TcpStream::connect(&addr).await.is_err() {
        tokio::time::sleep(Duration::from_millis(10)).await;
    }
    let dir = tempfile::tempdir().unwrap();
    let token = dir.path().join("token");
    crate::testing::pki::write_file(&token, b"ns/name\n");
    let c = dial_tls(DialConfig::new(&addr, ca.file(), &token)).unwrap();
    let call = async |deadline: Duration| {
        call_unary::<_, Refusal, RefusalView>(
            &c.transport(),
            &c.config(),
            UNARY,
            Refusal::default(),
            CallOptions::default().with_timeout(deadline),
        )
        .await
        .map(|_| ())
    };
    // Far more than the 16 of one connection.
    let begin = Instant::now();
    while asked.load(Ordering::SeqCst) < 40 {
        assert!(
            begin.elapsed() < Duration::from_secs(30),
            "only {} calls were examined",
            asked.load(Ordering::SeqCst)
        );
        let round = (0..8).map(|_| call(Duration::from_millis(500)));
        assert!(
            futures::future::join_all(round)
                .await
                .iter()
                .all(Result::is_err)
        );
    }
    ready.store(true, Ordering::SeqCst);
    call(Duration::from_secs(20)).await.unwrap();
}

/// A check that ends with a refusal leaves a connection that may be closed for one that waits in the line.
#[tokio::test]
async fn the_end_of_a_check_gives_the_place_to_the_line() {
    let mut cfg = acceptance(1, Duration::from_secs(60));
    cfg.place_hold = Duration::from_millis(100);
    let (n, counts) = serve_timed(cfg, Duration::from_secs(3)).await;
    let mut held = n.peer(1 << 16).await;
    held.send(&request(1, false, 0, b"{}", true)).await;
    wait("its call", || counts.asked.load(Ordering::SeqCst) == 1).await;
    let _waits = from(&n.addr, "127.0.0.1").await;
    wait("the place taken back", || held.closed()).await;
}

#[tokio::test(flavor = "multi_thread", worker_threads = 3)]
async fn one_connection_of_a_unix_socket_carries_200_calls_at_once() {
    // The handler answers once all 200 are in it, so they are all open at once.
    let (_dir, path) = serve_unix(ServerConfig::new(""), 200).await;
    let c = dial(&path);
    let calls = (0..200).map(|_| {
        let c = c.clone();
        async move {
            call_unary::<_, Refusal, RefusalView>(
                &c.transport(),
                &c.config(),
                UNARY,
                Refusal::default(),
                CallOptions::default(),
            )
            .await
            .map(|_| ())
        }
    });
    let all = tokio::time::timeout(Duration::from_secs(20), futures::future::join_all(calls))
        .await
        .expect("200 calls at once");
    assert!(all.iter().all(Result::is_ok), "{all:?}");
}

#[tokio::test]
async fn a_limit_of_the_connections_out_of_range_is_refused_at_the_start() {
    let ca = Ca::new("ca");
    let (cert, key) = ca.server_files(&["127.0.0.1"]);
    let dir = tempfile::tempdir().unwrap();
    for (streams, size) in [(10_001, 0), (0, 1024), (0, 1 << 24)] {
        let unix = ServerConfig::new(dir.path().join("s")).with_connection_limits(
            streams,
            size,
            Duration::ZERO,
        );
        assert!(serve(unix, router(1), async {}).await.is_err());
        let net = TlsConfig::new("127.0.0.1:0", &cert, &key)
            .with_authenticator(Token)
            .with_allow(Allow::check_caller(|_, _| Ok(())))
            .with_connection_limits(streams, size, Duration::ZERO);
        assert!(serve_tls(net, router(1), async {}).await.is_err());
    }
    let n = serve_net(TlsConfig::new("", "", "")).await;
    let (_dir, path) = serve_unix(ServerConfig::new(""), 1).await;
    let allowed = |p: &Peer2| p.seen.streams.load(Ordering::SeqCst);
    assert_eq!(allowed(&n.peer(0).await), 100);
    assert_eq!(allowed(&unix_peer(&path, 0).await), 250);
}

/// A receive window out of range is said before the address is bound: here the address is another listener's already.
#[tokio::test]
async fn a_receive_window_out_of_range_is_refused_before_the_address_is_bound() {
    let ca = Ca::new("ca");
    let (cert, key) = ca.server_files(&["127.0.0.1"]);
    let taken = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let addr = taken.local_addr().unwrap().to_string();
    let mut cfg = TlsConfig::new(&addr, &cert, &key)
        .with_authenticator(Token)
        .with_allow(Allow::check_caller(|_, _| Ok(())));
    cfg.receive_window = 1;
    let err = serve_tls(cfg, router(1), async {}).await.unwrap_err();
    assert!(format!("{err:#}").contains("receive_window"), "{err:#}");
}

/// The calls of a cold connection beyond the first sixteen wait for one of those to be accepted, then all go on at once: the
/// whole takes two rounds of a slow check, not one for every sixteen calls.
#[tokio::test(flavor = "multi_thread", worker_threads = 3)]
async fn the_calls_that_wait_go_on_together_once_a_check_succeeded() {
    let takes = Duration::from_secs(1);
    let (n, _) = serve_timed(TlsConfig::new("", "", ""), takes).await;
    let dir = tempfile::tempdir().unwrap();
    let file = dir.path().join("token");
    crate::testing::pki::write_file(&file, b"ns/name");
    let c = dial_tls(DialConfig::new(&n.addr, n.ca.file(), &file)).unwrap();
    let begin = Instant::now();
    futures::future::join_all((0..100).map(|_| upload(c.clone(), 1))).await;
    assert!(begin.elapsed() < takes * 4, "{:?}", begin.elapsed());
}

/// A connection to the network listener from the loopback address `ip`, before the handshake.
async fn from(addr: &str, ip: &str) -> tokio::net::TcpStream {
    let s = tokio::net::TcpSocket::new_v4().unwrap();
    s.bind(format!("{ip}:0").parse().unwrap()).unwrap();
    s.connect(addr.parse().unwrap()).await.unwrap()
}

/// Whether the server closes the connection within `limit`.
async fn closed_within(c: &mut (impl AsyncRead + Unpin), limit: Duration) -> bool {
    let gone = async {
        let mut b = [0; 4096];
        while c.read(&mut b).await.is_ok_and(|n| n > 0) {}
    };
    tokio::time::timeout(limit, gone).await.is_ok()
}

/// The limits of the connections not accepted.
fn acceptance(places: i32, time: Duration) -> TlsConfig {
    TlsConfig::new("", "", "").with_acceptance_limits(places, time)
}

#[cfg(target_os = "linux")] // the other loopback addresses
#[tokio::test]
async fn places_are_shared_between_addresses() {
    let hold = Duration::from_millis(200);
    let mut cfg = acceptance(8, Duration::from_secs(60));
    cfg.place_hold = hold;
    let n = serve_net(cfg).await;
    let mut other = from(&n.addr, "127.0.0.3").await; // the oldest of all
    let mut many = Vec::new();
    for _ in 0..40 {
        many.push(from(&n.addr, "127.0.0.2").await);
    }
    assert!(closed_within(&mut many[0], Duration::from_secs(5)).await);
    tokio::time::sleep(hold * 10).await; // every one of them has had its turn
    let short = Duration::from_millis(300);
    assert!(!closed_within(&mut other, short).await, "the other address");
    // The newest is never turned away.
    assert!(!closed_within(many.last_mut().unwrap(), short).await);
}

#[tokio::test]
async fn a_newcomer_waits_for_a_place() {
    let hold = Duration::from_secs(1);
    let mut cfg = acceptance(2, Duration::from_secs(60));
    cfg.place_hold = hold;
    let n = serve_net(cfg).await;
    // The connections that `serve_net` itself made to see the server listen are gone by now.
    tokio::time::sleep(Duration::from_millis(100)).await;
    let mut first = from(&n.addr, "127.0.0.1").await;
    let mut second = from(&n.addr, "127.0.0.1").await;
    let begin = Instant::now();
    let mut newcomer = Box::pin(n.peer(1 << 16));
    tokio::select! {
        _ = &mut newcomer => panic!("no place was free"),
        closed = closed_within(&mut first, hold / 2) => {
            assert!(!closed, "closed before it had its place for the whole time");
        }
    }
    // Nothing but the time passes, and the newcomer gets the place of the oldest.
    let _newcomer = newcomer.await;
    assert!(begin.elapsed() < hold * 5, "{:?}", begin.elapsed());
    assert!(closed_within(&mut first, Duration::from_secs(5)).await);
    assert!(!closed_within(&mut second, Duration::from_millis(100)).await);
}

/// While no place is free and the line is full, hundreds of newcomers can still connect.
#[tokio::test]
async fn hundreds_of_newcomers_can_connect_while_no_place_is_free() {
    let mut cfg = acceptance(1, Duration::MAX);
    cfg.place_hold = Duration::from_secs(3600);
    let n = serve_net(cfg).await;
    let connects = (0..400).map(|_| {
        tokio::time::timeout(
            Duration::from_millis(900),
            tokio::net::TcpStream::connect(&n.addr),
        )
    });
    let all = futures::future::join_all(connects).await;
    let connected = all.iter().filter(|c| matches!(c, Ok(Ok(_)))).count();
    assert_eq!(connected, 400);
}

/// Places are shared between addresses: each time within a few times the time a place is held.
#[cfg(target_os = "linux")] // the other loopback addresses
#[tokio::test(flavor = "multi_thread", worker_threads = 3)]
async fn every_address_gets_a_turn() {
    let mut cfg = acceptance(4, Duration::from_secs(60));
    cfg.place_hold = Duration::from_millis(200);
    let n = serve_net(cfg).await;
    let many: Vec<_> = (0..60)
        .map(|_| {
            let addr = n.addr.clone();
            tokio::spawn(async move {
                loop {
                    let mut c = from(&addr, "127.0.0.2").await;
                    closed_within(&mut c, Duration::from_secs(60)).await;
                }
            })
        })
        .collect();
    tokio::time::sleep(Duration::from_millis(500)).await;
    for i in 0..10 {
        tokio::time::timeout(Duration::from_secs(2), n.tls("http/1.1"))
            .await
            .unwrap_or_else(|_| panic!("handshake {i} of the other address"));
    }
    for t in many {
        t.abort();
    }
}

/// A listener whose one place is held by a connection whose call is being checked, so that all others wait in the line.
#[cfg(target_os = "linux")]
async fn held(accept_timeout: Duration) -> (Net, Peer2) {
    let cfg = acceptance(1, accept_timeout);
    let (n, counts) = serve_timed(cfg, Duration::from_secs(600)).await;
    tokio::time::sleep(Duration::from_millis(200)).await;
    let mut holder = n.peer(1 << 16).await;
    holder.send(&request(1, true, 0, b"{}", true)).await;
    wait("the call", || counts.asked.load(Ordering::SeqCst) == 1).await;
    (n, holder)
}

/// The line of one place holds 16 connections. When it is full, the newest one of the address with the most in it goes.
#[cfg(target_os = "linux")] // the other loopback addresses
#[tokio::test]
async fn a_full_line_is_shared_between_addresses() {
    let (n, _holder) = held(Duration::from_secs(60)).await;
    let mut one = Vec::new();
    for _ in 0..16 {
        one.push(from(&n.addr, "127.0.0.2").await);
    }
    let short = Duration::from_millis(300);
    assert!(!closed_within(one.last_mut().unwrap(), short).await);
    let mut other = from(&n.addr, "127.0.0.3").await;
    assert!(closed_within(&mut one[15], Duration::from_secs(5)).await);
    let mut late = from(&n.addr, "127.0.0.2").await;
    assert!(closed_within(&mut late, Duration::from_secs(5)).await);
    assert!(!closed_within(&mut other, short).await, "the other address");
    for c in &mut one[..15] {
        assert!(!closed_within(c, Duration::from_millis(20)).await);
    }
}

#[cfg(target_os = "linux")] // the other loopback addresses
#[tokio::test]
async fn a_connection_waits_in_the_line_no_longer_than_the_accept_timeout() {
    let time = Duration::from_secs(1);
    let (n, holder) = held(time).await;
    let begin = Instant::now();
    let mut waits = from(&n.addr, "127.0.0.2").await;
    assert!(closed_within(&mut waits, Duration::from_secs(8)).await);
    assert!(begin.elapsed() >= time, "{:?}", begin.elapsed());
    assert!(!holder.closed(), "the holder's call is still checked");
}

/// The time a connection has to be accepted starts when it gets its place, not when it came.
#[tokio::test]
async fn the_time_to_be_accepted_starts_with_the_place() {
    let time = Duration::from_secs(4);
    let mut cfg = acceptance(1, time);
    cfg.place_hold = Duration::from_secs(3600);
    let n = serve_net(cfg).await;
    tokio::time::sleep(Duration::from_millis(100)).await;
    let mut first = from(&n.addr, "127.0.0.1").await;
    // The second one comes after half of the time of the first, and gets the place when the first is closed: it is open for the
    // whole of the time from then. The two are compared with each other, so that a late start of either does not count; were
    // its time to start when it came, it would be closed half of the time after the first.
    let ends = async |c: &mut tokio::net::TcpStream| {
        assert!(closed_within(c, Duration::from_secs(30)).await);
        Instant::now()
    };
    let (first_ends, second_ends) = tokio::join!(ends(&mut first), async {
        tokio::time::sleep(time / 2).await;
        let mut second = from(&n.addr, "127.0.0.1").await;
        ends(&mut second).await
    });
    let open = second_ends.saturating_duration_since(first_ends);
    assert!(open >= time * 3 / 4, "{open:?}");
}

/// A shutdown closes the connections of the line at once, before the grace period of the calls; none of them had a task.
#[cfg(target_os = "linux")] // the other loopback addresses
#[tokio::test]
async fn a_shutdown_closes_the_line_at_once() {
    let ca = Ca::new("atoom test CA");
    let (cert, key) = ca.server_files(&["127.0.0.1"]);
    let free = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let addr = free.local_addr().unwrap().to_string();
    drop(free);
    let counts = Arc::new(Counts::default());
    let cfg = TlsConfig::new(&addr, &cert, &key)
        .with_acceptance_limits(1, Duration::from_secs(60))
        .with_authenticator(Timed {
            takes: Duration::from_secs(600),
            counts: counts.clone(),
        })
        .with_allow(Allow::check_caller(|_, _| Ok(())));
    let (stop, stopped) = tokio::sync::oneshot::channel::<()>();
    let server = tokio::spawn(serve_tls(cfg, router(1), async {
        let _ = stopped.await;
    }));
    while tokio::net::TcpStream::connect(&addr).await.is_err() {
        tokio::time::sleep(Duration::from_millis(10)).await;
    }
    let n = Net {
        addr: addr.clone(),
        ca,
    };
    tokio::time::sleep(Duration::from_millis(200)).await;
    let mut holder = n.peer(1 << 16).await;
    holder.send(&request(1, true, 0, b"{}", true)).await;
    wait("the call", || counts.asked.load(Ordering::SeqCst) == 1).await;
    let tasks = || {
        tokio::runtime::Handle::current()
            .metrics()
            .num_alive_tasks()
    };
    let before = tasks();
    let mut waiting = Vec::new();
    for _ in 0..8 {
        waiting.push(from(&addr, "127.0.0.2").await);
    }
    assert!(!closed_within(&mut waiting[7], Duration::from_millis(300)).await);
    assert_eq!(tasks(), before, "a task for a connection of the line");
    stop.send(()).unwrap();
    // The grace period of the calls is 5 seconds.
    for c in &mut waiting {
        assert!(closed_within(c, Duration::from_secs(3)).await);
    }
    server.await.unwrap().unwrap();
    assert!(tokio::net::TcpStream::connect(&addr).await.is_err());
}

#[tokio::test]
async fn a_place_that_is_freed_is_taken() {
    let mut cfg = acceptance(1, Duration::MAX);
    cfg.place_hold = Duration::from_secs(3600);
    let n = serve_net(cfg).await;
    tokio::time::sleep(Duration::from_millis(100)).await;
    let first = from(&n.addr, "127.0.0.1").await;
    tokio::time::sleep(Duration::from_millis(100)).await;
    let mut waits = Box::pin(n.peer(1 << 16));
    let early = tokio::time::timeout(Duration::from_millis(300), &mut waits).await;
    assert!(early.is_err(), "no place was free");
    drop(first);
    tokio::time::timeout(Duration::from_secs(5), waits)
        .await
        .expect("the freed place");
}

/// A connection keeps its place while a call of it is being checked, however long it had it.
#[tokio::test]
async fn a_connection_whose_call_is_checked_keeps_its_place() {
    let mut cfg = acceptance(1, Duration::from_secs(60));
    cfg.place_hold = Duration::from_millis(100);
    // The check is long, so that the second connection comes while it runs on a busy machine too.
    let (n, counts) = serve_timed(cfg, Duration::from_secs(3)).await;
    let mut first = n.peer(1 << 16).await;
    first.send(&request(1, true, 0, b"{}", true)).await;
    wait("its call", || counts.asked.load(Ordering::SeqCst) == 1).await;
    let mut second = n.peer(1 << 16).await;
    second.send(&request(1, true, 0, b"{}", true)).await;
    for p in [&first, &second] {
        wait("its call", || p.seen.ended.load(Ordering::SeqCst) == 1).await;
    }
}

#[tokio::test]
async fn the_time_of_a_check_does_not_count_against_the_time_to_be_accepted() {
    // Wide times, for a busy machine: the check is longer than the time to be accepted.
    let cfg = acceptance(0, Duration::from_secs(3));
    let (n, _) = serve_timed(cfg, Duration::from_secs(4)).await;
    let mut p = n.peer(1 << 16).await;
    p.send(&request(1, true, 0, b"{}", true)).await;
    wait("the call", || p.seen.ended.load(Ordering::SeqCst) == 1).await;
}

#[tokio::test]
async fn a_check_adds_no_more_than_its_allowance() {
    // Wide times, for a busy machine.
    let mut cfg = acceptance(0, Duration::from_secs(3));
    cfg.check_allowance = Duration::from_secs(3);
    let (n, _) = serve_timed(cfg, Duration::from_secs(600)).await;
    let mut p = n.peer(1 << 16).await;
    let begin = Instant::now();
    p.send(&request(1, true, 0, b"{}", true)).await;
    wait("closed", || p.closed()).await;
    assert!(
        begin.elapsed() < Duration::from_secs(18),
        "{:?}",
        begin.elapsed()
    );
}

/// More clients than there are places, and no more than the line holds, connect at the same moment: each gets its turn, and
/// none is closed for another.
#[tokio::test(flavor = "multi_thread", worker_threads = 3)]
async fn many_clients_at_once_all_succeed() {
    let (n, _) = serve_timed(acceptance(6, Duration::ZERO), Duration::from_millis(100)).await;
    let dir = tempfile::tempdir().unwrap();
    let file = dir.path().join("token");
    crate::testing::pki::write_file(&file, b"ns/name");
    futures::future::join_all((0..40).map(|_| {
        let c = dial_tls(DialConfig::new(&n.addr, n.ca.file(), &file)).unwrap();
        upload(c, 1)
    }))
    .await;
}

#[tokio::test]
async fn a_connection_with_no_accepted_call_ends_after_its_time() {
    let n = serve_net(acceptance(0, Duration::from_secs(1))).await;
    let mut silent = from(&n.addr, "127.0.0.1").await;
    let mut refused = n.peer(1 << 16).await;
    refused.send(&request(1, false, 0, b"{}", true)).await;
    assert!(closed_within(&mut silent, Duration::from_secs(5)).await);
    wait("the refused caller", || refused.closed()).await;
}

#[tokio::test]
async fn the_limits_of_the_connections_not_accepted_can_be_off() {
    let n = serve_net(acceptance(-1, Duration::MAX)).await;
    let mut silent = from(&n.addr, "127.0.0.1").await;
    assert!(!closed_within(&mut silent, Duration::from_secs(2)).await);
}

#[tokio::test]
async fn an_accepted_connection_stays() {
    // Wide, for a busy machine: the handshake and the first head must fit into it.
    let time = Duration::from_secs(3);
    let n = serve_net(acceptance(2, time)).await;
    let mut p = n.peer(1 << 16).await;
    // A first message that arrives slowly, longer than the time a connection has to be accepted.
    let mut head = request(1, true, 0, b"", false);
    head.extend(frame(DATA, 0, 1, b"{"));
    p.send(&head).await;
    for _ in 0..4 {
        tokio::time::sleep(time / 2).await;
        p.send(&frame(DATA, 0, 1, b" ")).await;
    }
    p.send(&frame(DATA, 1, 1, b"}")).await;
    wait("the slow call", || p.seen.ended.load(Ordering::SeqCst) == 1).await;
    // Others come and go, and refusals on it end nothing.
    let _others = [
        from(&n.addr, "127.0.0.1").await,
        from(&n.addr, "127.0.0.1").await,
        from(&n.addr, "127.0.0.1").await,
    ];
    for i in 1..=20 {
        p.send(&request(2 * i + 1, false, 0, b"{}", true)).await;
    }
    tokio::time::sleep(Duration::from_millis(1500)).await;
    assert!(!p.closed());
    p.send(&request(43, true, 0, b"{}", true)).await;
    wait("a later call", || p.seen.ended.load(Ordering::SeqCst) == 22).await;
}

#[tokio::test]
async fn a_connection_not_accepted_ends_at_its_sixteenth_refused_call() {
    let n = serve_net(acceptance(0, Duration::from_secs(60))).await;
    let mut p = n.peer(1 << 16).await;
    for i in 0..15 {
        p.send(&request(2 * i + 1, false, 0, b"{}", true)).await;
    }
    wait("15 refusals", || p.seen.ended.load(Ordering::SeqCst) == 15).await;
    tokio::time::sleep(Duration::from_millis(1500)).await;
    assert!(!p.closed(), "closed after 15 refused calls");
    p.send(&request(31, false, 0, b"{}", true)).await;
    wait("closed", || p.closed()).await;
}

/// Refuses every call with its word, at once, and counts for each connection how often it is asked.
struct Word {
    word: &'static str,
    asked: Arc<Mutex<HashMap<usize, usize>>>,
}

impl Authenticator for Word {
    fn authenticate<'a>(
        &'a self,
        _: &'a http::HeaderMap,
        tls: &'a TlsState,
    ) -> BoxFuture<'a, Result<Workload, &'static str>> {
        *self
            .asked
            .lock()
            .unwrap()
            .entry(std::ptr::from_ref(tls) as usize)
            .or_insert(0) += 1;
        Box::pin(std::future::ready(Err(self.word)))
    }
}

/// Every caller of a connection that is refused is told why, or that its call was not examined: never that the server failed.
#[tokio::test(flavor = "multi_thread", worker_threads = 3)]
async fn every_caller_of_a_refused_connection_is_told_why() {
    for (word, codes) in [
        ("keys", &[ErrorCode::Unavailable][..]),
        (
            "expired",
            &[ErrorCode::Unauthenticated, ErrorCode::Unavailable][..],
        ),
    ] {
        let ca = Ca::new("atoom test CA");
        let (cert, key) = ca.server_files(&["127.0.0.1"]);
        let free = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = free.local_addr().unwrap().to_string();
        drop(free);
        let asked = Arc::new(Mutex::new(HashMap::new()));
        let cfg = TlsConfig::new(&addr, &cert, &key)
            .with_authenticator(Word {
                word,
                asked: asked.clone(),
            })
            .with_allow(Allow::check_caller(|_, _| Ok(())));
        tokio::spawn(serve_tls(cfg, router(1), std::future::pending()));
        while tokio::net::TcpStream::connect(&addr).await.is_err() {
            tokio::time::sleep(Duration::from_millis(10)).await;
        }
        let dir = tempfile::tempdir().unwrap();
        let token = dir.path().join("token");
        crate::testing::pki::write_file(&token, b"ns/name\n");
        let c = dial_tls(DialConfig::new(&addr, ca.file(), &token)).unwrap();
        let call = async || {
            let Err(error) = call_unary::<_, Refusal, RefusalView>(
                &c.transport(),
                &c.config(),
                UNARY,
                Refusal::default(),
                CallOptions::default(),
            )
            .await
            else {
                panic!("a refusal expected");
            };
            assert!(codes.contains(&error.code), "{word}: {error:?}");
            // A reset stream is `unavailable` to this client too: the message tells an answer from it.
            let message = error.message.as_deref().unwrap_or_default();
            let reason = match message {
                "keys" | "token" => message,
                "not examined: try again on a new connection" => crate::REASON_NOT_EXAMINED,
                _ => panic!("{word}: {error:?}"),
            };
            assert_eq!(
                atoom_common::refusal::reason(&error).as_deref(),
                Some(reason),
                "{word}: {error:?}"
            );
        };
        call().await; // the others share its connection
        futures::future::join_all((0..40).map(|_| call())).await;
        let asked = asked.lock().unwrap();
        assert!(asked.values().all(|n| *n <= 16), "{word}: {asked:?}");
    }
}

/// Calls sent together with the ones that end a connection get an answer each, examined or not.
#[tokio::test]
async fn calls_that_are_not_examined_are_answered() {
    let (n, counts) = serve_timed(TlsConfig::new("", "", ""), Duration::from_millis(100)).await;
    let mut p = n.peer(1 << 16).await;
    let mut frames = Vec::new();
    for i in 0..41 {
        frames.extend(request(2 * i + 1, false, 0, b"{}", true));
    }
    p.send(&frames).await;
    wait("41 answers", || p.seen.ended.load(Ordering::SeqCst) == 41).await;
    wait("closed", || p.closed()).await;
    assert_eq!(counts.asked.load(Ordering::SeqCst), 16);
}

/// A client that keeps sending after its connection had its last refused call is answered until the connection closes, a
/// moment later, and no longer.
#[tokio::test]
async fn a_client_that_keeps_sending_after_the_last_refusal_is_closed() {
    let (n, counts) = serve_timed(TlsConfig::new("", "", ""), Duration::ZERO).await;
    let mut p = n.peer(1 << 16).await;
    let begin = Instant::now();
    let mut id = 1;
    while !p.closed() && begin.elapsed() < Duration::from_secs(20) {
        p.send(&request(id, false, 0, b"{}", true)).await;
        id += 2;
        tokio::time::sleep(Duration::from_millis(1)).await;
    }
    assert!(p.closed(), "the connection is still open");
    assert_eq!(counts.asked.load(Ordering::SeqCst), 16);
}

async fn upload(c: Client, size: usize) {
    call_unary::<_, Refusal, RefusalView>(
        &c.transport(),
        &c.config(),
        UNARY,
        Refusal {
            reason: "a".repeat(size),
            // The answer is small: one byte.
            field_path: "1".into(),
            ..Refusal::default()
        },
        CallOptions::default(),
    )
    .await
    .unwrap();
}

/// A client may send 100 calls before it knows how many the server takes: 50 uploads at once succeed on a new client and on
/// one that has called before.
#[tokio::test]
async fn many_uploads_at_once_arrive() {
    let n = serve_net(TlsConfig::new("", "", "")).await;
    let dir = tempfile::tempdir().unwrap();
    let token = dir.path().join("token");
    crate::testing::pki::write_file(&token, b"ns/name\n");
    for warm in [false, true] {
        let c = dial_tls(DialConfig::new(&n.addr, n.ca.file(), &token)).unwrap();
        if warm {
            upload(c.clone(), 1).await;
        }
        futures::future::join_all((0..50).map(|_| upload(c.clone(), 200 << 10))).await;
    }
}

/// A reader that stops for less than the answer's time goes on: 1 s of 3 s here, as 40 s of the 2 minutes by default.
#[tokio::test]
async fn a_reader_that_pauses_gets_the_whole_stream() {
    const { assert!(crate::limits::DEFAULT_ANSWER_TIMEOUT.as_secs() >= 60) };
    let limit = Duration::from_secs(3);
    let n = serve_net(TlsConfig::new("", "", "").with_connection_limits(0, 0, limit)).await;
    let dir = tempfile::tempdir().unwrap();
    let token = dir.path().join("token");
    crate::testing::pki::write_file(&token, b"ns/name\n");
    let c = dial_tls(DialConfig::new(&n.addr, n.ca.file(), &token)).unwrap();
    let mut stream = call_server_stream::<_, Refusal, RefusalView>(
        &c.transport(),
        &c.config(),
        STREAM,
        Refusal {
            field_path: "10".into(),
            ..Refusal::default()
        },
        CallOptions::default(),
    )
    .await
    .unwrap();
    let mut got = 0;
    while stream.message().await.unwrap().is_some() {
        got += 1;
        if got == 2 {
            tokio::time::sleep(Duration::from_secs(1)).await;
        }
    }
    assert_eq!(got, 5);
}

/// A connection that its client closed is free at once, with calls still open on it: the listener then stops without
/// waiting for any.
#[tokio::test]
async fn a_closed_connection_is_free() {
    let ca = Ca::new("atoom test CA");
    let (cert, key) = ca.server_files(&["127.0.0.1"]);
    let free = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let addr = free.local_addr().unwrap().to_string();
    drop(free);
    let cfg = TlsConfig::new(&addr, &cert, &key)
        .with_authenticator(Token)
        .with_allow(Allow::check_caller(|_, _| Ok(())));
    let (stop, stopped) = tokio::sync::oneshot::channel::<()>();
    let server = tokio::spawn(serve_tls(cfg, router(1), async {
        let _ = stopped.await;
    }));
    while tokio::net::TcpStream::connect(&addr).await.is_err() {
        tokio::time::sleep(Duration::from_millis(10)).await;
    }
    let n = Net { addr, ca };
    let mut peers = Vec::new();
    for _ in 0..20 {
        let mut p = n.peer(0).await;
        for i in 0..4 {
            // A body that does not end, and headers of some size.
            p.send(&request(2 * i + 1, true, 8 << 10, b"{", false))
                .await;
        }
        peers.push(p);
    }
    tokio::time::sleep(Duration::from_millis(300)).await;
    for mut p in peers {
        p.write.shutdown().await.unwrap();
    }
    tokio::time::sleep(Duration::from_millis(300)).await;
    let begin = Instant::now();
    stop.send(()).unwrap();
    server.await.unwrap().unwrap();
    assert!(
        begin.elapsed() < Duration::from_secs(2),
        "{:?}",
        begin.elapsed()
    );
}

/// What [`Timed`] counts.
#[derive(Default)]
struct Counts {
    asked: AtomicUsize,
    /// Calls of the authenticator that are over, finished or dropped.
    over: AtomicUsize,
}

struct Over(Arc<Counts>);

impl Drop for Over {
    fn drop(&mut self) {
        self.0.over.fetch_add(1, Ordering::SeqCst);
    }
}

/// [`Token`] that takes a time, and counts.
struct Timed {
    takes: Duration,
    counts: Arc<Counts>,
}

impl Authenticator for Timed {
    fn authenticate<'a>(
        &'a self,
        headers: &'a http::HeaderMap,
        tls: &'a TlsState,
    ) -> BoxFuture<'a, Result<Workload, &'static str>> {
        self.counts.asked.fetch_add(1, Ordering::SeqCst);
        let over = Over(self.counts.clone());
        Box::pin(async move {
            let _over = over;
            tokio::time::sleep(self.takes).await;
            Token.authenticate(headers, tls).await
        })
    }
}

/// [`serve_net`] with an authenticator of the caller's choice.
async fn serve_timed(mut cfg: TlsConfig, takes: Duration) -> (Net, Arc<Counts>) {
    let ca = Ca::new("atoom test CA");
    (cfg.cert_file, cfg.key_file) = ca.server_files(&["127.0.0.1"]);
    let counts = Arc::new(Counts::default());
    cfg = cfg
        .with_authenticator(Timed {
            takes,
            counts: counts.clone(),
        })
        .with_allow(Allow::check_caller(|_, _| Ok(())));
    let free = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    cfg.listen = free.local_addr().unwrap().to_string();
    drop(free);
    let addr = cfg.listen.clone();
    tokio::spawn(serve_tls(cfg, router(1), std::future::pending()));
    while tokio::net::TcpStream::connect(&addr).await.is_err() {
        tokio::time::sleep(Duration::from_millis(10)).await;
    }
    (Net { addr, ca }, counts)
}

/// The first calls of a client, sent together before it knows anything of the server, all succeed.
#[tokio::test(flavor = "multi_thread", worker_threads = 3)]
async fn the_first_calls_of_a_client_all_succeed() {
    let long = format!("ns/{}", "a".repeat(16 << 10));
    for takes in [Duration::ZERO, Duration::from_millis(300)] {
        let cfg = TlsConfig::new("", "", "").with_read_max_bytes(16 << 20);
        let (n, _) = serve_timed(cfg, takes).await;
        for (calls, size, token) in [
            (100, 1, "ns/name"),
            (1, 8 << 20, "ns/name"),
            (50, 1 << 20, "ns/name"),
            (100, 1, long.as_str()),
        ] {
            let dir = tempfile::tempdir().unwrap();
            let file = dir.path().join("token");
            crate::testing::pki::write_file(&file, token.as_bytes());
            let c = dial_tls(DialConfig::new(&n.addr, n.ca.file(), &file)).unwrap();
            futures::future::join_all((0..calls).map(|_| upload(c.clone(), size))).await;
        }
    }
}

#[tokio::test]
async fn at_most_sixteen_calls_of_a_connection_not_accepted_are_asked_about() {
    let (n, counts) = serve_timed(TlsConfig::new("", "", ""), Duration::from_millis(200)).await;
    let mut p = n.peer(0).await;
    let mut frames = Vec::new();
    for i in 0..100 {
        frames.extend(request(2 * i + 1, false, 0, b"{}", true));
    }
    p.send(&frames).await;
    wait("the connection closed", || p.closed()).await;
    assert_eq!(counts.asked.load(Ordering::SeqCst), 16);
}

/// The calls of a connection that is closed are dropped with it.
#[tokio::test]
async fn the_calls_of_a_closed_connection_are_dropped() {
    // Closed by the server for its time, then closed by the client.
    for by_client in [false, true] {
        let time = Duration::from_secs(if by_client { 60 } else { 1 });
        let mut cfg = acceptance(0, time);
        cfg.check_allowance = Duration::ZERO; // the time of the calls that are checked counts, so that the time is over soon
        let (n, counts) = serve_timed(cfg, Duration::from_secs(600)).await;
        let mut peers = Vec::new();
        for _ in 0..5 {
            let mut p = n.peer(0).await;
            for i in 0..20 {
                p.send(&request(2 * i + 1, true, 0, b"{}", true)).await;
            }
            peers.push(p);
        }
        wait("the calls are in", || {
            counts.asked.load(Ordering::SeqCst) == 5 * 16
        })
        .await;
        if by_client {
            for p in &mut peers {
                p.write.shutdown().await.unwrap();
            }
        }
        wait("the calls are dropped", || {
            counts.over.load(Ordering::SeqCst) == 5 * 16
        })
        .await;
    }
}

/// The same over HTTP/1.1.
#[tokio::test]
async fn the_call_of_a_closed_http1_connection_is_dropped() {
    let head = format!(
        "POST {UNARY_PATH} HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/json\r\n\
         Authorization: Bearer ns/name\r\nContent-Length: 2\r\n\r\n{{}}"
    );
    // Closed by the server for its time, then closed by the client.
    for by_client in [false, true] {
        let time = Duration::from_secs(if by_client { 60 } else { 1 });
        let mut cfg = acceptance(0, time);
        cfg.check_allowance = Duration::ZERO;
        let (n, counts) = serve_timed(cfg, Duration::from_secs(600)).await;
        let mut clients = Vec::new();
        for _ in 0..5 {
            let mut c = n.tls("http/1.1").await;
            c.write_all(head.as_bytes()).await.unwrap();
            c.flush().await.unwrap();
            clients.push(c);
        }
        wait("the calls are in", || {
            counts.asked.load(Ordering::SeqCst) == 5
        })
        .await;
        if by_client {
            for c in &mut clients {
                c.shutdown().await.unwrap();
            }
        }
        wait("the calls are dropped", || {
            counts.over.load(Ordering::SeqCst) == 5
        })
        .await;
    }
}

/// The deadline of a call of a bidirectional stream runs until the handler has begun its answer: the stream is read on after it.
/// The Go listener stops reading at the deadline.
#[tokio::test]
async fn the_deadline_of_a_bidirectional_stream_ends_when_the_answer_has_begun() {
    let deadline = Duration::from_millis(500);
    let n = serve_net(TlsConfig::new("", "", "")).await;
    let mut p = n.peer(1 << 20).await;
    let mut head = vec![0x83, 0x87]; // :method POST, :scheme https
    literal(&mut head, ":path", "/atoom.test.v1.Limits/Bidi");
    literal(&mut head, ":authority", "localhost");
    literal(&mut head, "content-type", "application/connect+json");
    literal(&mut head, "connect-protocol-version", "1");
    literal(&mut head, "connect-timeout-ms", "500");
    literal(&mut head, "authorization", "Bearer ns/name");
    p.send(&frame(HEADERS, 4, 1, &head)).await;
    let message = b"\x00\x00\x00\x00\x02{}";
    p.send(&frame(DATA, 0, 1, message)).await;
    wait("the first answer", || {
        p.seen.data.load(Ordering::SeqCst) > 0
    })
    .await;
    tokio::time::sleep(deadline * 4).await;
    assert_eq!(p.seen.ended.load(Ordering::SeqCst), 0, "the stream ended");
    assert!(!p.closed());
    let before = p.seen.data.load(Ordering::SeqCst);
    p.send(&frame(DATA, 0, 1, message)).await;
    wait("an answer after the deadline", || {
        p.seen.data.load(Ordering::SeqCst) > before
    })
    .await;
    p.send(&frame(DATA, 1, 1, &[])).await;
    wait("the end of the answer", || {
        p.seen.ended.load(Ordering::SeqCst) == 1
    })
    .await;
}

/// More is sent than a connection not accepted is read of.
#[tokio::test]
async fn a_connection_that_is_read_no_further_ends_after_its_time() {
    let n = serve_net(acceptance(0, Duration::from_secs(1))).await;
    let mut p = n.peer(0).await;
    let frames = frame(0xfa, 0, 0, &[0; LARGEST_FRAME]).repeat(256);
    let begin = Instant::now();
    p.send(&frames).await;
    wait("closed", || p.closed()).await;
    assert!(begin.elapsed() < Duration::from_secs(8));
}

#[tokio::test]
async fn an_incomplete_request_ends_with_its_connection() {
    let mut cfg = acceptance(0, Duration::from_secs(1));
    cfg.idle_timeout = Duration::from_secs(2);
    let n = serve_net(cfg).await;
    for accepted in [false, true] {
        let mut p = n.peer(1 << 16).await;
        let mut id = 1;
        if accepted {
            p.send(&request(id, true, 0, b"{}", true)).await;
            wait("the accepted call", || {
                p.seen.ended.load(Ordering::SeqCst) == 1
            })
            .await;
            id += 2;
        }
        let mut head = vec![0x83, 0x87];
        literal(&mut head, ":path", UNARY_PATH);
        p.send(&frame(HEADERS, 0, id, &head)).await;
        let mut more = Vec::new();
        literal(&mut more, "x-a", "b");
        let begin = Instant::now();
        while !p.closed() {
            assert!(
                begin.elapsed() < Duration::from_secs(20),
                "accepted {accepted}: the connection was kept"
            );
            p.send(&frame(CONTINUATION, 0, id, &more)).await;
            tokio::time::sleep(Duration::from_millis(100)).await;
        }
    }
}
