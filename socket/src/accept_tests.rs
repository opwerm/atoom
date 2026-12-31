//! A listener that fails some times.

use std::sync::atomic::{AtomicUsize, Ordering};

use super::*;

/// The listener of `inner`, whose first `fails` calls of `accept` fail with `error`.
pub(crate) struct Flaky<L> {
    pub(crate) inner: L,
    pub(crate) fails: AtomicUsize,
    pub(crate) error: fn() -> io::Error,
}

impl Listen for Flaky<TcpListener> {
    type Stream = TcpStream;
    type Addr = SocketAddr;

    async fn accept(&self) -> io::Result<(TcpStream, SocketAddr)> {
        let failing = self
            .fails
            .try_update(Ordering::SeqCst, Ordering::SeqCst, |n| n.checked_sub(1));
        match failing {
            Ok(_) => Err((self.error)()),
            Err(_) => self.inner.accept().await,
        }
    }
}

impl Listen for Flaky<UnixListener> {
    type Stream = UnixStream;
    type Addr = tokio::net::unix::SocketAddr;

    async fn accept(&self) -> io::Result<(UnixStream, tokio::net::unix::SocketAddr)> {
        let failing = self
            .fails
            .try_update(Ordering::SeqCst, Ordering::SeqCst, |n| n.checked_sub(1));
        match failing {
            Ok(_) => Err((self.error)()),
            Err(_) => Listen::accept(&self.inner).await,
        }
    }
}

/// The UNIX socket goes on after the same failures as the network listener.
#[tokio::test]
async fn a_passing_failure_of_the_unix_socket_is_tried_again() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("s");
    let inner = UnixListener::bind(&path).unwrap();
    let _client = UnixStream::connect(&path).await.unwrap();
    let listener = Flaky {
        inner,
        fails: AtomicUsize::new(3),
        error: too_many_files,
    };
    next(&listener, &mut Retry::default()).await.unwrap();
    assert_eq!(listener.fails.load(Ordering::SeqCst), 0);
}

pub(crate) fn too_many_files() -> io::Error {
    io::Error::from_raw_os_error(Errno::MFILE.raw_os_error())
}

async fn flaky(fails: usize, error: fn() -> io::Error) -> (Flaky<TcpListener>, TcpStream) {
    let inner = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let client = TcpStream::connect(inner.local_addr().unwrap())
        .await
        .unwrap();
    let fails = AtomicUsize::new(fails);
    (
        Flaky {
            inner,
            fails,
            error,
        },
        client,
    )
}

#[tokio::test]
async fn a_passing_failure_is_tried_again_after_a_pause() {
    let (listener, _client) = flaky(6, too_many_files).await;
    let begin = Instant::now();
    next(&listener, &mut Retry::default()).await.unwrap();
    // 5 + 10 + 20 + 40 + 80 + 160 ms.
    assert!(
        begin.elapsed() >= Duration::from_millis(315),
        "{:?}",
        begin.elapsed()
    );
}

#[test]
fn each_passing_error_is_one() {
    for &e in PASSING {
        assert!(passing(&io::Error::from_raw_os_error(e.raw_os_error())));
    }
    // Those of accept(2) by name, so that none leaves the list unseen.
    for e in [
        Errno::NETDOWN,
        Errno::PROTO,
        Errno::NOPROTOOPT,
        Errno::HOSTDOWN,
        #[cfg(any(target_os = "linux", target_os = "android"))]
        Errno::NONET,
        Errno::HOSTUNREACH,
        Errno::OPNOTSUPP,
        Errno::NETUNREACH,
    ] {
        assert!(
            passing(&io::Error::from_raw_os_error(e.raw_os_error())),
            "{e}"
        );
    }
    for e in [Errno::INVAL, Errno::BADF, Errno::PERM] {
        assert!(!passing(&io::Error::from_raw_os_error(e.raw_os_error())));
    }
}

#[tokio::test]
async fn another_failure_ends_the_listener() {
    let (listener, _client) = flaky(1, || io::Error::from(io::ErrorKind::InvalidInput)).await;
    let error = next(&listener, &mut Retry::default()).await.unwrap_err();
    assert_eq!(error.kind(), io::ErrorKind::InvalidInput);
}

#[test]
fn the_pause_doubles_to_a_second() {
    let mut retry = Retry::default();
    let pauses: Vec<u128> = (0..10)
        .map(|_| {
            retry.failed(&too_many_files());
            retry.pause.as_millis()
        })
        .collect();
    assert_eq!(pauses, [5, 10, 20, 40, 80, 160, 320, 640, 1000, 1000]);
}
