//! The flag `--metrics` of a thin main: where it gives its metrics to be read, on a listener of its own. The twin of
//! `socket.Metrics` in Go. Without the flag nothing listens.
//!
//! ```text
//! --metrics HOST:PORT    TCP, without TLS and without a check of the caller; an empty host is every interface
//! --metrics unix:PATH    a UNIX socket of mode 0600
//! ```
//!
//! The listener answers `GET /metrics` without a body, and nothing else. What the page says is the program's: it gives a [`Page`],
//! so this module knows nothing about metrics.

use std::convert::Infallible;
use std::io;
use std::net::SocketAddr;
use std::path::PathBuf;
use std::sync::Arc;
use std::time::Duration;

use clap::Args;
use http::{Method, Request, Response, StatusCode, header};
use http_body_util::Full;
use hyper::body::{Body as _, Bytes, Incoming};
use hyper_util::rt::{TokioIo, TokioTimer};
use hyper_util::server::graceful::GracefulShutdown;
use tokio::io::{AsyncRead, AsyncWrite};
use tokio::net::{TcpListener, UnixListener};
use tokio::sync::oneshot;
use tokio::task::JoinHandle;

use crate::socket_file::SocketFile;

/// The one page of the listener.
const PATH: &str = "/metrics";

// The limits of the listener. A scrape is one short request without a body.
const HEADER_BYTES: usize = 8 << 10;
const READ_LIMIT: Duration = Duration::from_secs(10);
/// One connection: it is closed after its one answer, so this is the reading of the request and the writing of the answer.
const CONNECTION_LIMIT: Duration = Duration::from_secs(30);
const STOP_GRACE: Duration = Duration::from_secs(1);

/// The text that the listener answers with, made at each request.
pub type Page = Arc<dyn Fn() -> String + Send + Sync>;

/// The flag `--metrics`. Flatten it into a derive parser (`#[command(flatten)]`) or add it to a builder command with
/// [`clap::Args::augment_args`].
#[derive(Args, Clone, Debug, Default)]
pub struct MetricsArgs {
    /// Give the metrics to be read, on a listener of its own: host:port or unix:PATH. Without it nothing listens.
    #[arg(long = "metrics", value_name = "HOST:PORT|unix:PATH", value_parser = parse_address)]
    pub metrics: Option<MetricsAddress>,
}

/// Where the listener of the metrics is.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum MetricsAddress {
    /// `host:port`; an empty host is every interface.
    Tcp(String),
    /// The path of a UNIX socket.
    Unix(PathBuf),
}

fn parse_address(s: &str) -> Result<MetricsAddress, String> {
    if let Some(path) = s.strip_prefix("unix:") {
        if path.is_empty() {
            return Err("unix: needs a path".to_owned());
        }
        return Ok(MetricsAddress::Unix(path.into()));
    }
    match s.rsplit_once(':') {
        Some((host, port))
            if port.parse::<u16>().is_ok()
                && (!host.contains(':') || host.starts_with('[') && host.ends_with(']')) =>
        {
            Ok(MetricsAddress::Tcp(s.to_owned()))
        }
        _ => Err("host:port or unix:PATH".to_owned()),
    }
}

trait Stream: AsyncRead + AsyncWrite + Unpin + Send {}
impl<S: AsyncRead + AsyncWrite + Unpin + Send> Stream for S {}

enum Listener {
    Tcp(TcpListener),
    Unix(UnixListener),
}

impl Listener {
    async fn accept(&self) -> io::Result<Box<dyn Stream>> {
        Ok(match self {
            Self::Tcp(l) => Box::new(l.accept().await?.0),
            Self::Unix(l) => Box::new(l.accept().await?.0),
        })
    }
}

/// A listener of the metrics that runs, or nothing. It stops with [`MetricsServer::stop`], or when it is dropped.
#[derive(Debug, Default)]
pub struct MetricsServer {
    running: Option<(oneshot::Sender<()>, JoinHandle<()>)>,
    address: Option<SocketAddr>,
    file: Option<SocketFile>,
}

impl MetricsArgs {
    /// Whether the flag was given.
    #[must_use]
    pub fn wanted(&self) -> bool {
        self.metrics.is_some()
    }

    /// Listens and answers `GET /metrics` with `page` until the server is stopped. Without the flag it does nothing.
    ///
    /// # Errors
    ///
    /// The address cannot be listened on.
    pub async fn serve(&self, page: Page) -> anyhow::Result<MetricsServer> {
        let mut server = MetricsServer::default();
        let listener = match &self.metrics {
            None => return Ok(server),
            Some(MetricsAddress::Unix(path)) => {
                let (listener, file) = crate::server::listen(path, 0o600, None)?;
                server.file = Some(file);
                Listener::Unix(listener)
            }
            Some(MetricsAddress::Tcp(address)) => {
                let listener = match address.strip_prefix(':') {
                    // Every interface: IPv6 takes IPv4 too on the systems that have both.
                    Some(port) => match TcpListener::bind(format!("[::]:{port}")).await {
                        Ok(l) => Ok(l),
                        Err(_) => TcpListener::bind(format!("0.0.0.0:{port}")).await,
                    },
                    None => TcpListener::bind(address).await,
                }
                .map_err(|e| anyhow::anyhow!("metrics: listen on {address}: {e}"))?;
                server.address = listener.local_addr().ok();
                Listener::Tcp(listener)
            }
        };
        let (stop, stopped) = oneshot::channel();
        server.running = Some((stop, tokio::spawn(accept(listener, page, stopped))));
        Ok(server)
    }
}

impl MetricsServer {
    /// The address of a TCP listener, as it is bound.
    #[must_use]
    pub fn local_addr(&self) -> Option<SocketAddr> {
        self.address
    }

    /// Stops listening, gives a request that is being answered a second, and removes the socket file.
    pub async fn stop(mut self) {
        if let Some((stop, task)) = self.running.take() {
            let _ = stop.send(());
            let _ = task.await;
        }
        if let Some(file) = self.file.take() {
            file.remove();
        }
    }
}

async fn accept(listener: Listener, page: Page, mut stopped: oneshot::Receiver<()>) {
    let graceful = GracefulShutdown::new();
    loop {
        let stream = tokio::select! {
            _ = &mut stopped => break,
            accepted = listener.accept() => accepted,
        };
        let stream = match stream {
            Ok(s) => s,
            Err(e) => {
                tracing::debug!(error = %e, "metrics: a connection was not accepted");
                tokio::time::sleep(Duration::from_millis(100)).await;
                continue;
            }
        };
        let page = page.clone();
        let service = hyper::service::service_fn(move |request: Request<Incoming>| {
            let response = answer(&request, &page);
            async move { Ok::<_, Infallible>(response) }
        });
        let connection = hyper::server::conn::http1::Builder::new()
            .keep_alive(false)
            .max_buf_size(HEADER_BYTES)
            .timer(TokioTimer::new())
            .header_read_timeout(READ_LIMIT)
            .serve_connection(TokioIo::new(stream), service);
        let connection = graceful.watch(connection);
        tokio::spawn(async move {
            let _ = tokio::time::timeout(CONNECTION_LIMIT, connection).await;
        });
    }
    drop(listener);
    let _ = tokio::time::timeout(STOP_GRACE, graceful.shutdown()).await;
}

/// `GET /metrics` without a body gets the page; everything else is answered here.
fn answer(request: &Request<Incoming>, page: &Page) -> Response<Full<Bytes>> {
    let text = |status: StatusCode, body: &'static str| {
        let mut response = Response::new(Full::new(Bytes::from_static(body.as_bytes())));
        *response.status_mut() = status;
        response
    };
    if request.uri().path() != PATH {
        return text(StatusCode::NOT_FOUND, "not found\n");
    }
    if request.method() != Method::GET {
        let mut response = text(StatusCode::METHOD_NOT_ALLOWED, "method not allowed\n");
        response
            .headers_mut()
            .insert(header::ALLOW, header::HeaderValue::from_static("GET"));
        return response;
    }
    // The body is not read; the connection is not used again.
    if request.body().size_hint().exact() != Some(0) {
        return text(StatusCode::PAYLOAD_TOO_LARGE, "no body\n");
    }
    let mut response = Response::new(Full::new(Bytes::from(page())));
    response.headers_mut().insert(
        header::CONTENT_TYPE,
        header::HeaderValue::from_static("text/plain; version=0.0.4; charset=utf-8"),
    );
    response
}

#[cfg(test)]
mod tests {
    use std::io::{Read, Write};
    use std::os::unix::fs::PermissionsExt as _;
    use std::os::unix::net::UnixStream;

    use super::*;

    fn flag(value: &str) -> Result<MetricsAddress, String> {
        parse_address(value)
    }

    #[test]
    fn the_flag_takes_an_address_or_a_path() {
        for bad in ["", "unix:", "9100", "host", "host:", "host:x", "::1:9100"] {
            assert!(flag(bad).is_err(), "{bad}");
        }
        for good in [":9100", "127.0.0.1:0", "[::1]:9100", "localhost:9100"] {
            assert_eq!(flag(good), Ok(MetricsAddress::Tcp(good.to_owned())));
        }
        assert_eq!(
            flag("unix:/run/m"),
            Ok(MetricsAddress::Unix("/run/m".into()))
        );
    }

    #[tokio::test]
    async fn without_the_flag_nothing_listens() {
        let args = MetricsArgs::default();
        assert!(!args.wanted());
        let server = args.serve(Arc::new(String::new)).await.unwrap();
        assert!(server.local_addr().is_none() && server.running.is_none());
        server.stop().await;
    }

    #[tokio::test(flavor = "multi_thread")]
    async fn the_listener_answers_get_metrics_and_nothing_else() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("m");
        let args = MetricsArgs {
            metrics: Some(MetricsAddress::Unix(path.clone())),
        };
        let server = args
            .serve(Arc::new(|| "the page\n".to_owned()))
            .await
            .unwrap();
        let mode = std::fs::metadata(&path).unwrap().permissions().mode();
        assert_eq!(mode & 0o777, 0o600);
        let long = "x".repeat(4 * HEADER_BYTES);
        for (request, status) in [
            ("GET /metrics HTTP/1.1\r\nHost: m\r\n\r\n".to_owned(), "200"),
            (
                "HEAD /metrics HTTP/1.1\r\nHost: m\r\n\r\n".to_owned(),
                "405",
            ),
            (
                "POST /metrics HTTP/1.1\r\nHost: m\r\n\r\n".to_owned(),
                "405",
            ),
            (
                "GET /metrics HTTP/1.1\r\nHost: m\r\nContent-Length: 1\r\n\r\nx".to_owned(),
                "413",
            ),
            ("GET / HTTP/1.1\r\nHost: m\r\n\r\n".to_owned(), "404"),
            (
                "GET /debug/pprof/ HTTP/1.1\r\nHost: m\r\n\r\n".to_owned(),
                "404",
            ),
            (
                format!("GET /metrics HTTP/1.1\r\nHost: m\r\nX: {long}\r\n\r\n"),
                "431",
            ),
        ] {
            let path = path.clone();
            let answer = tokio::task::spawn_blocking(move || {
                let mut stream = UnixStream::connect(path).unwrap();
                // The server may answer and close before all of a long request is written.
                let _ = stream.write_all(request.as_bytes());
                let mut answer = Vec::new();
                let _ = stream.read_to_end(&mut answer);
                String::from_utf8_lossy(&answer).into_owned()
            })
            .await
            .unwrap();
            assert_eq!(answer.split(' ').nth(1), Some(status), "{answer}");
            assert_eq!(answer.ends_with("the page\n"), status == "200", "{answer}");
        }
        server.stop().await;
        assert!(!path.exists());
    }

    #[tokio::test(flavor = "multi_thread")]
    async fn the_metrics_leave_the_socket_of_the_one_that_took_the_path() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("m");
        let args = MetricsArgs {
            metrics: Some(MetricsAddress::Unix(path.clone())),
        };
        let old = args.serve(Arc::new(String::new)).await.unwrap();
        // The file is taken away under the running listener, and another listens at the path.
        std::fs::remove_file(&path).unwrap();
        tokio::time::sleep(Duration::from_millis(20)).await;
        let next = args.serve(Arc::new(String::new)).await.unwrap();
        old.stop().await;
        assert!(path.exists(), "the file of the new listener");
        next.stop().await;
        assert!(!path.exists());
    }
}
