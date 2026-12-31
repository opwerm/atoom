//! Taking a connection from a listener. An `accept` that fails for a passing reason (`EMFILE`, `ENFILE`, `ENOBUFS`, `ENOMEM`,
//! `ECONNABORTED`, `ECONNRESET`, `EPROTO`, and the errors of the network that accept(2) says to try again after: `ENETDOWN`,
//! `ENOPROTOOPT`, `EHOSTDOWN`, `ENONET`, `EHOSTUNREACH`, `EOPNOTSUPP`, `ENETUNREACH`) does not end the server: it is logged, at
//! most every 10 s, and tried again after a short pause that doubles from 5 ms to 1 s. Any other error ends the listener.

use std::future::Future;
use std::io;
use std::net::SocketAddr;
use std::time::{Duration, Instant};

use rustix::io::Errno;
use tokio::net::{TcpListener, TcpStream, UnixListener, UnixStream};
use tokio::time::Instant as Clock;

pub(crate) const FIRST_PAUSE: Duration = Duration::from_millis(5);
pub(crate) const LONGEST_PAUSE: Duration = Duration::from_secs(1);
pub(crate) const LOG_EVERY: Duration = Duration::from_secs(10);

/// A listener, as the loops that serve one see it.
pub(crate) trait Listen {
    type Stream;
    type Addr;

    fn accept(&self) -> impl Future<Output = io::Result<(Self::Stream, Self::Addr)>> + Send;
}

impl Listen for TcpListener {
    type Stream = TcpStream;
    type Addr = SocketAddr;

    fn accept(&self) -> impl Future<Output = io::Result<(TcpStream, SocketAddr)>> + Send {
        TcpListener::accept(self)
    }
}

impl Listen for UnixListener {
    type Stream = UnixStream;
    type Addr = tokio::net::unix::SocketAddr;

    fn accept(&self) -> impl Future<Output = io::Result<(UnixStream, Self::Addr)>> + Send {
        UnixListener::accept(self)
    }
}

/// The failures of one listener so far.
#[derive(Default)]
pub(crate) struct Retry {
    /// The last pause; zero after a connection was taken.
    pause: Duration,
    /// No connection is taken before this.
    until: Option<Clock>,
    logged: Option<Instant>,
}

impl Retry {
    fn failed(&mut self, error: &io::Error) {
        self.pause = (self.pause * 2).clamp(FIRST_PAUSE, LONGEST_PAUSE);
        self.until = Some(Clock::now() + self.pause);
        if self.logged.is_none_or(|t| t.elapsed() >= LOG_EVERY) {
            tracing::warn!(%error, "a connection was not accepted; the listener goes on");
            self.logged = Some(Instant::now());
        }
    }
}

/// The next connection of `listener`. It may be dropped at any wait: the pause is kept in `retry`.
pub(crate) async fn next<L: Listen>(
    listener: &L,
    retry: &mut Retry,
) -> io::Result<(L::Stream, L::Addr)> {
    loop {
        if let Some(until) = retry.until {
            tokio::time::sleep_until(until).await;
            retry.until = None;
        }
        match listener.accept().await {
            Ok(taken) => {
                retry.pause = Duration::ZERO;
                return Ok(taken);
            }
            Err(e) if passing(&e) => retry.failed(&e),
            Err(e) => return Err(e),
        }
    }
}

/// The errors of `accept` that pass: no file, buffer or memory left for now, or a fault of the one connection or of its
/// network.
pub(crate) const PASSING: &[Errno] = &[
    Errno::MFILE,
    Errno::NFILE,
    Errno::NOBUFS,
    Errno::NOMEM,
    Errno::CONNABORTED,
    Errno::CONNRESET,
    Errno::PROTO,
    Errno::NETDOWN,
    Errno::NOPROTOOPT,
    Errno::HOSTDOWN,
    // Only Linux has this one.
    #[cfg(any(target_os = "linux", target_os = "android"))]
    Errno::NONET,
    Errno::HOSTUNREACH,
    Errno::OPNOTSUPP,
    Errno::NETUNREACH,
];

fn passing(error: &io::Error) -> bool {
    PASSING
        .iter()
        .any(|e| error.raw_os_error() == Some(e.raw_os_error()))
}

#[cfg(test)]
#[path = "accept_tests.rs"]
pub(crate) mod tests;
