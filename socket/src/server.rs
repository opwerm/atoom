//! The server half: a UNIX socket listener that serves a Connect router.

use std::future::Future;
use std::os::unix::fs::{FileTypeExt, PermissionsExt};
use std::path::{Path, PathBuf};
use std::pin::Pin;
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering};
use std::task::{self, Poll};
use std::time::Duration;

use anyhow::{Context, bail};
use connectrpc::interceptor::Interceptor;
use connectrpc::{ConnectRpcService, DeadlinePolicy, Limits, Router};
use hyper_util::rt::{TokioExecutor, TokioIo};
use hyper_util::server::conn::auto::Builder as AutoBuilder;
use hyper_util::server::graceful::GracefulShutdown;
use tokio::io::{AsyncRead, AsyncWrite, ReadBuf};
use tokio::net::{UnixListener, UnixStream};
use tower::Service;

use crate::accept::{self, Retry};
use crate::call::Inherit;
use crate::guard::{Allow, Guard, OnRefused, Peer, Refuse, Refuser, refused_request};
use crate::limits::{
    DEFAULT_ANSWER_TIMEOUT, DEFAULT_MAX_CONCURRENT_STREAMS, DEFAULT_MAX_FRAME_SIZE,
    Limits as Connections, Mark, REFUSAL_TIMEOUT, Stalled, Watch, answered,
};
use crate::net::HANDSHAKE_TIMEOUT;
use crate::noecho::NoEcho;
use crate::socket_file::SocketFile;
use crate::unknown::UnknownNames;

/// How long a graceful shutdown waits for calls in flight.
pub(crate) const GRACE: Duration = Duration::from_secs(5);

/// The deadline of a call that carries none: a server's default, and the default of a router called in process.
pub(crate) const DEFAULT_DEADLINE: Duration = Duration::from_secs(30);

/// The configuration of one server on one socket.
#[derive(Clone)]
pub struct ServerConfig {
    /// The absolute path of the socket.
    pub socket: PathBuf,
    /// The mode of the socket file: 0o600 lets the owner connect and nobody else.
    pub mode: u32,
    /// The group of the socket file, or `None` to leave the one the kernel gave. A socket for a caller of another uid is given a group
    /// and the mode 0o660, so that the members of the group, and only they, can open it; the process must be a member of the group.
    /// It changes who may open the socket and nothing else: the guard still decides, from the peer's uid, who may call. A gid of 0 is
    /// refused.
    pub socket_gid: Option<u32>,
    /// Who may call: the second wall behind the mode. The default is the uid this process runs as.
    pub allow: Allow,
    /// The deadline of a call that carries none. A call that carries one keeps it (`Connect-Timeout-Ms`, honoured by the server), and the
    /// handler hands what is left to the calls it makes (`docs/call-context.md`).
    pub default_deadline: Duration,
    /// The host's observer of the calls the guard refuses, or `None`: the guard logs every refusal either way. A host that audits its
    /// refusals sets it ([`OnRefused`]).
    pub on_refused: Option<OnRefused>,
    /// The most bytes the server reads of one request message, before and after decompression, and of the body of a unary or
    /// server-streaming call: a call over it is `resource_exhausted`. [`DEFAULT_READ_MAX_BYTES`] (4 MiB) by default and for 0, as
    /// the Go `socket.Serve`; a block whose messages are larger raises it ([`ServerConfig::with_read_max_bytes`]).
    pub read_max_bytes: usize,
    /// How many streams one HTTP/2 connection has open at once: [`DEFAULT_MAX_CONCURRENT_STREAMS`] (250) by default and for 0, as
    /// one connection often carries the calls of many people; at most 10000. The Go `Config.MaxConcurrentStreams`.
    pub max_concurrent_streams: u32,
    /// The largest HTTP/2 frame the server reads: [`DEFAULT_MAX_FRAME_SIZE`] (16 KiB, the smallest there is) by default and for 0;
    /// at most 16 MiB - 1. The Go `Config.MaxReadFrameSize`.
    pub max_frame_size: u32,
    /// How long an answer may make no progress before it is ended: [`DEFAULT_ANSWER_TIMEOUT`] (2 minutes) by default and for zero;
    /// [`Duration::MAX`] is no limit.
    /// It is not a limit of the whole answer: a long one that is being taken goes on, and so does one whose handler has nothing to
    /// say yet. HTTP/2 here ends it by closing its connection. The answer to a refused call has 10 seconds in all.
    pub answer_timeout: Duration,
    /// The whole time of an answer to a refused call; shorter in a test.
    pub(crate) refusal_timeout: Duration,
    /// How long a new connection may take to send the head of its first request, or its HTTP/2 preface:
    /// [`HANDSHAKE_TIMEOUT`]; shorter in a test.
    pub(crate) head_timeout: Duration,
    /// The host's interceptors, run after the guard admitted a call ([`ServerConfig::with_interceptor`]).
    interceptors: Vec<Arc<dyn Interceptor>>,
    /// The rule on a request with a name the contract does not have ([`ServerConfig::with_unknown_names`]).
    unknown_names: UnknownNames,
}

/// The default of the most bytes a server reads of one request message, compressed or not: 4 MiB, on the UNIX socket and the network
/// listener, in Rust and in Go (`socket.DefaultReadMaxBytes`).
pub const DEFAULT_READ_MAX_BYTES: usize = 4 << 20;

/// The limits of the Connect service of a server that reads at most `n` bytes of a message; 0 is [`DEFAULT_READ_MAX_BYTES`].
pub(crate) fn limits(n: usize) -> Limits {
    let n = if n == 0 { DEFAULT_READ_MAX_BYTES } else { n };
    Limits::default()
        .with_max_request_body_size(n)
        .with_max_message_size(n)
}

/// Serves one request: the check runs first, on the request head, and a refused request reaches the Connect service with none of the
/// bytes of its body ([`refused_request`]), so that it is answered in the shape of its protocol by [`Refuser`](crate::guard::Refuser).
/// An admitted request goes on as it came.
pub(crate) async fn checked<B>(
    mut service: ConnectRpcService,
    req: http::Request<B>,
    verdict: Result<(), Refuse>,
) -> Result<http::Response<connectrpc::ConnectRpcBody>, std::convert::Infallible>
where
    B: hyper::body::Body<Data = bytes::Bytes> + Send + 'static,
    B::Error: std::error::Error + Send + Sync + 'static,
{
    match verdict {
        Ok(()) => service.call(req).await,
        Err(r) => service.call(refused_request(req, r)).await,
    }
}

impl std::fmt::Debug for ServerConfig {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("ServerConfig")
            .field("socket", &self.socket)
            .field("mode", &format_args!("{:#o}", self.mode))
            .field("socket_gid", &self.socket_gid)
            .field("allow", &self.allow)
            .field("default_deadline", &self.default_deadline)
            .field("on_refused", &self.on_refused)
            .field("read_max_bytes", &self.read_max_bytes)
            .field("max_concurrent_streams", &self.max_concurrent_streams)
            .field("max_frame_size", &self.max_frame_size)
            .field("answer_timeout", &self.answer_timeout)
            .field("interceptors", &self.interceptors.len())
            .field("unknown_names", &self.unknown_names)
            .finish()
    }
}

impl ServerConfig {
    /// A configuration for `socket`: mode 0o600, no group of its own, callers of this process's uid only, and a deadline of 30 seconds
    /// for a call that carries none.
    #[must_use]
    pub fn new(socket: impl Into<PathBuf>) -> Self {
        Self {
            socket: socket.into(),
            mode: 0o600,
            socket_gid: None,
            allow: Allow::SameUid,
            default_deadline: DEFAULT_DEADLINE,
            on_refused: None,
            read_max_bytes: DEFAULT_READ_MAX_BYTES,
            max_concurrent_streams: DEFAULT_MAX_CONCURRENT_STREAMS,
            max_frame_size: DEFAULT_MAX_FRAME_SIZE,
            answer_timeout: DEFAULT_ANSWER_TIMEOUT,
            refusal_timeout: REFUSAL_TIMEOUT,
            head_timeout: HANDSHAKE_TIMEOUT,
            interceptors: Vec::new(),
            unknown_names: UnknownNames::default(),
        }
    }

    /// The same configuration with another rule on a request with a name the contract does not have: by default it is refused
    /// ([`UnknownNames`]); [`UnknownNames::accept`] turns that off.
    #[must_use]
    pub fn with_unknown_names(mut self, rule: UnknownNames) -> Self {
        self.unknown_names = rule;
        self
    }

    /// The same configuration with other limits of a connection: its streams at once, the largest frame read, and the time an answer
    /// may make no progress ([`ServerConfig::max_concurrent_streams`], [`ServerConfig::max_frame_size`],
    /// [`ServerConfig::answer_timeout`]). 0 is the default.
    #[must_use]
    pub fn with_connection_limits(mut self, streams: u32, frame: u32, answer: Duration) -> Self {
        self.max_concurrent_streams = streams;
        self.max_frame_size = frame;
        self.answer_timeout = answer;
        self
    }

    /// The same configuration with another limit of the bytes read of one request message ([`ServerConfig::read_max_bytes`]).
    #[must_use]
    pub fn with_read_max_bytes(mut self, n: usize) -> Self {
        self.read_max_bytes = n;
        self
    }

    /// The same configuration with an interceptor of the host's, run for every call the guard admitted, in the order added, after
    /// the guard and before the message is decoded (a Rust interceptor sees the request head, not the message). A host uses it to
    /// put what it knows of the caller (a name it maps the [`Peer`] to) in the request's extensions for its handlers, or to refuse
    /// a call by a rule that needs more than the peer and the procedure. It is the socket's counterpart of
    /// [`InProcessConfig::with_interceptor`](crate::InProcessConfig::with_interceptor).
    #[must_use]
    pub fn with_interceptor(mut self, i: impl Interceptor) -> Self {
        self.interceptors.push(Arc::new(i));
        self
    }

    /// The same configuration with the host's own rule of who may call ([`Allow::check`]).
    #[must_use]
    pub fn with_allow(mut self, allow: Allow) -> Self {
        self.allow = allow;
        self
    }

    /// The same configuration with an observer of the calls the guard refuses.
    #[must_use]
    pub fn with_on_refused(mut self, f: impl Fn(&crate::Refused) + Send + Sync + 'static) -> Self {
        self.on_refused = Some(OnRefused::new(f));
        self
    }
}

/// Serves `router` on `cfg.socket` until `shutdown` resolves, then drains for at most 5 seconds.
///
/// The socket is made fresh: a stale socket file is replaced, a symlink or any other file is refused, and a socket that still has a
/// listener is never taken over. Each connection's peer credentials are read once; every call passes the guard (`cfg.allow`) on its
/// request head, before a byte of its body is read, and a caller outside the set is `permission_denied` with the reason `caller` (or
/// the reason of the host's rule, [`Allow::check`]), and `cfg.on_refused` is told of it. An admitted call reads at most
/// `cfg.read_max_bytes` of a message, compressed or not. A handler reads the caller with [`peer`](crate::peer).
///
/// # Errors
///
/// When a limit of the connections is out of range, the socket cannot be made, or the listener fails. An `accept` that fails for
/// a passing reason (no file, buffer or memory left, or a fault of the one connection) does not end it: it is tried again after
/// a short pause.
pub async fn serve(
    cfg: ServerConfig,
    router: Router,
    shutdown: impl Future<Output = ()> + Send,
) -> anyhow::Result<()> {
    let connections = Connections::new(
        cfg.max_concurrent_streams,
        cfg.max_frame_size,
        cfg.answer_timeout,
        cfg.refusal_timeout,
        DEFAULT_MAX_CONCURRENT_STREAMS,
    )?;
    let (listener, file) = listen(&cfg.socket, cfg.mode, cfg.socket_gid)?;
    let mut service = ConnectRpcService::new(router)
        .with_limits(limits(cfg.read_max_bytes))
        .with_deadline_policy(DeadlinePolicy::new().with_default_timeout(cfg.default_deadline));
    // A server that admits every uid that can open the socket has nothing to check. The guard runs on the request head, in front of
    // the service (`checked`), and the refusal it decided is answered by the first interceptor.
    let any = matches!(cfg.allow, Allow::Any);
    let guard = (!any).then(|| Arc::new(Guard::new(cfg.allow.clone(), cfg.on_refused.clone())));
    // NoEcho is first and last: the outermost cleans what goes to the caller, the innermost what the host's own interceptors see.
    // Mark is before the host's own: a call they answer was admitted, and its answer is not that of a refusal.
    service = service
        .with_interceptor(NoEcho)
        .with_interceptor(Refuser)
        .with_interceptor(Mark)
        // The rule on unknown names: after the guard, and before the host's own, so that what they decide from a request is not
        // decided from one that is refused.
        .with_interceptor(cfg.unknown_names);
    // The host's own, after the guard: they see only the calls it admitted.
    for i in cfg.interceptors {
        service = service.with_interceptor_arc(i);
    }
    // After the guard, so that a refused call is refused before its headers are read. Every server hands the call down.
    service = service.with_interceptor(Inherit).with_interceptor(NoEcho);
    tracing::info!(socket = %cfg.socket.display(), "listening");

    let graceful = GracefulShutdown::new();
    let mut retry = Retry::default();
    tokio::pin!(shutdown);
    let result = loop {
        tokio::select! {
            () = &mut shutdown => break Ok(()),
            accepted = accept::next(&listener, &mut retry) => match accepted {
                Ok((stream, _)) => {
                    accept(stream, &service, &graceful, guard.clone(), connections, cfg.head_timeout);
                }
                Err(e) => break Err(e).context("accept"),
            },
        }
    };
    drop(listener);
    // The file is ours: remove it so that the next start finds no stale socket.
    // A file that another has put at the path since is not ours, and stays.
    file.remove();
    if tokio::time::timeout(GRACE, graceful.shutdown())
        .await
        .is_err()
    {
        tracing::warn!("calls still running after the grace period");
    }
    result
}

/// The HTTP/1.1 buffer of a connection of the UNIX socket.
pub(crate) const WRITE_BUFFER_BYTES: usize = 64 << 10;

fn accept(
    stream: UnixStream,
    service: &ConnectRpcService,
    graceful: &GracefulShutdown,
    guard: Option<Arc<Guard>>,
    connections: Connections,
    head_timeout: Duration,
) {
    let peer = match Peer::read(&stream) {
        Ok(p) => Some(p),
        Err(e) if guard.is_none() => {
            tracing::debug!(error = %e, "peer credentials unreadable; the connection is served without a caller");
            None
        }
        Err(e) => {
            // Without credentials the caller cannot be named: drop the connection.
            tracing::warn!(error = %e, "peer credentials unreadable; connection dropped");
            return;
        }
    };
    let service = service.clone();
    let watch = Arc::new(Watch::default());
    let answers = watch.clone();
    // Set once the head of a first request, or the HTTP/2 preface, is whole.
    let begun = Arc::new(AtomicBool::new(false));
    let called = begun.clone();
    let svc = hyper::service::service_fn(move |mut req: http::Request<hyper::body::Incoming>| {
        called.store(true, Ordering::SeqCst);
        if let Some(p) = peer {
            req.extensions_mut().insert(p);
        }
        let verdict = guard
            .as_ref()
            .map_or(Ok(()), |g| g.check(peer, req.uri().path()));
        answered(service.clone(), req, verdict, answers.clone(), connections)
    });
    let mut builder = AutoBuilder::new(TokioExecutor::new());
    // HTTP/1.1: the next piece of an answer is asked for when all of this buffer is written, so it is small enough for a slow reader
    // to take it in the time of a piece. It bounds the head of a request too.
    builder.http1().max_buf_size(WRITE_BUFFER_BYTES);
    connections.apply(&mut builder);
    let conn = builder
        .serve_connection(
            TokioIo::new(Stalled::new(
                Preface::new(stream, begun.clone()),
                connections.answer,
                watch.clone(),
            )),
            svc,
        )
        .into_owned();
    let conn = graceful.watch(conn);
    // Only the start of a connection has a time: one that is quiet after it, between requests of HTTP/1.1 too, is kept. hyper's
    // own time for a head is not used, as it runs while a connection waits for its next request.
    let silent = async move {
        tokio::time::sleep(head_timeout).await;
        if begun.load(Ordering::SeqCst) {
            std::future::pending::<()>().await;
        }
    };
    tokio::spawn(async move {
        tokio::select! {
            done = conn => if let Err(e) = done {
                tracing::debug!(error = %e, "connection ended with an error");
            },
            () = watch.late() => tracing::debug!("connection dropped: an answer was not taken in time"),
            () = silent => tracing::debug!("connection dropped: no request head or preface in time"),
        }
    });
}

/// What an HTTP/2 client sends first.
const H2_PREFACE: &[u8] = b"PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n";

/// The stream of a connection, which says when it began with the whole HTTP/2 preface.
pub(crate) struct Preface<S> {
    inner: S,
    begun: Arc<AtomicBool>,
    /// How much of the preface came; `None` once it is whole, or the connection began with something else.
    seen: Option<usize>,
}

impl<S> Preface<S> {
    pub(crate) fn new(inner: S, begun: Arc<AtomicBool>) -> Self {
        Self {
            inner,
            begun,
            seen: Some(0),
        }
    }

    fn read(&mut self, bytes: &[u8]) {
        let Some(seen) = self.seen else { return };
        let n = bytes.len().min(H2_PREFACE.len() - seen);
        if bytes[..n] != H2_PREFACE[seen..seen + n] {
            self.seen = None;
        } else if seen + n == H2_PREFACE.len() {
            self.begun.store(true, Ordering::SeqCst);
            self.seen = None;
        } else {
            self.seen = Some(seen + n);
        }
    }
}

impl<S: AsyncRead + Unpin> AsyncRead for Preface<S> {
    fn poll_read(
        mut self: Pin<&mut Self>,
        cx: &mut task::Context<'_>,
        buf: &mut ReadBuf<'_>,
    ) -> Poll<std::io::Result<()>> {
        let before = buf.filled().len();
        let polled = Pin::new(&mut self.inner).poll_read(cx, buf);
        self.read(&buf.filled()[before..]);
        polled
    }
}

impl<S: AsyncWrite + Unpin> AsyncWrite for Preface<S> {
    fn poll_write(
        mut self: Pin<&mut Self>,
        cx: &mut task::Context<'_>,
        buf: &[u8],
    ) -> Poll<std::io::Result<usize>> {
        Pin::new(&mut self.inner).poll_write(cx, buf)
    }

    fn poll_write_vectored(
        mut self: Pin<&mut Self>,
        cx: &mut task::Context<'_>,
        bufs: &[std::io::IoSlice<'_>],
    ) -> Poll<std::io::Result<usize>> {
        Pin::new(&mut self.inner).poll_write_vectored(cx, bufs)
    }

    fn is_write_vectored(&self) -> bool {
        self.inner.is_write_vectored()
    }

    fn poll_flush(
        mut self: Pin<&mut Self>,
        cx: &mut task::Context<'_>,
    ) -> Poll<std::io::Result<()>> {
        Pin::new(&mut self.inner).poll_flush(cx)
    }

    fn poll_shutdown(
        mut self: Pin<&mut Self>,
        cx: &mut task::Context<'_>,
    ) -> Poll<std::io::Result<()>> {
        Pin::new(&mut self.inner).poll_shutdown(cx)
    }
}

/// Makes the listening socket: a stale file is replaced, a symlink or a non-socket refused, and the group and the mode are set before
/// the socket gets its final name.
pub(crate) fn listen(
    path: &Path,
    mode: u32,
    gid: Option<u32>,
) -> anyhow::Result<(UnixListener, SocketFile)> {
    if gid == Some(0) {
        bail!("the socket group 0 is refused: use None for no group");
    }
    match std::fs::symlink_metadata(path) {
        Ok(m) if m.file_type().is_symlink() => {
            bail!("{}: a symlink is in the way of the socket", path.display())
        }
        Ok(m) if m.file_type().is_socket() => {
            // A socket file that still has a listener is not stale: never take it over. Only a refused connection proves that
            // nobody listens.
            match std::os::unix::net::UnixStream::connect(path) {
                Ok(_) => bail!(
                    "{}: a live listener already serves this socket",
                    path.display()
                ),
                Err(e) if e.kind() == std::io::ErrorKind::ConnectionRefused => {
                    std::fs::remove_file(path).context("remove the stale socket")?;
                }
                Err(e) if e.kind() == std::io::ErrorKind::NotFound => {}
                Err(e) => {
                    return Err(e).context("cannot tell whether the socket is stale; left alone");
                }
            }
        }
        Ok(_) => bail!("{}: exists and is not a socket", path.display()),
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => {}
        Err(e) => return Err(e).context("stat the socket path"),
    }
    let parent = path.parent().context("the socket path has no directory")?;
    let name = path.file_name().context("the socket path has no name")?;
    // Bind under a temporary name, set the group and the mode, then rename: the socket is never reachable at its final name with a wider
    // mode than asked for.
    let mut tmp = name.to_owned();
    tmp.push(format!(".{}.tmp", std::process::id()));
    let tmp = parent.join(tmp);
    let _ = std::fs::remove_file(&tmp);
    let listener = UnixListener::bind(&tmp).context("bind the socket")?;
    // The group first, then the mode, both before the final name. A failure leaves no socket behind.
    let placed = (|| -> anyhow::Result<()> {
        if let Some(g) = gid {
            rustix::fs::chown(&tmp, None, Some(rustix::fs::Gid::from_raw(g)))
                .context("set the socket group")?;
        }
        std::fs::set_permissions(&tmp, std::fs::Permissions::from_mode(mode))
            .context("set the socket mode")
    })();
    // Looked at under the temporary name, where nobody else puts a file.
    let file =
        placed.and_then(|()| SocketFile::made(&tmp, path.to_owned()).context("look at the socket"));
    let file = match file {
        Ok(file) => file,
        Err(e) => {
            let _ = std::fs::remove_file(&tmp);
            return Err(e);
        }
    };
    std::fs::rename(&tmp, path).context("put the socket in place")?;
    Ok((listener, file))
}
