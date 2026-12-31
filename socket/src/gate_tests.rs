//! The line with a time of the test's choice.

use std::sync::atomic::AtomicUsize;

use tokio::net::TcpListener;

use super::*;
use crate::accept::tests::{Flaky, too_many_files};

/// The listener's task goes on over failures of `accept`, and gives the connection its place.
#[tokio::test]
async fn the_line_goes_on_when_accept_fails_for_a_while() {
    let inner = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let _client = TcpStream::connect(inner.local_addr().unwrap())
        .await
        .unwrap();
    let listener = Flaky {
        inner,
        fails: AtomicUsize::new(5),
        error: too_many_files,
    };
    let gate = Gate::new(1, Duration::MAX, PLACE_HOLD, CHECK_ALLOWANCE);
    let mut line = Line::default();
    let next = line.next(&listener, &gate);
    let admitted = tokio::time::timeout(Duration::from_secs(10), next)
        .await
        .expect("a connection");
    assert!(admitted.is_ok());
}

/// The same without a limit of the places.
#[tokio::test]
async fn a_listener_without_a_limit_of_places_goes_on_when_accept_fails_for_a_while() {
    let inner = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let _client = TcpStream::connect(inner.local_addr().unwrap())
        .await
        .unwrap();
    let listener = Flaky {
        inner,
        fails: AtomicUsize::new(5),
        error: too_many_files,
    };
    let gate = Gate::new(-1, Duration::MAX, PLACE_HOLD, CHECK_ALLOWANCE);
    let mut line = Line::default();
    let next = line.next(&listener, &gate);
    let admitted = tokio::time::timeout(Duration::from_secs(10), next)
        .await
        .expect("a connection");
    assert!(admitted.is_ok());
}

#[test]
fn the_line_is_no_longer_than_a_quarter_of_the_open_files() {
    for (places, files, want) in [
        (64, Some(1 << 20), 512),
        (64, Some(1024), 256),
        (64, None, 512),
        (64, Some(40), 16),
        (1, Some(1024), 16),
        (4, None, 32),
    ] {
        assert_eq!(line_size(places, files), want, "{places} {files:?}");
    }
}

/// The time in the line is measured from when a connection came: a clock that is early or stands still closes nothing, and a
/// late one closes later.
#[tokio::test]
async fn a_late_clock_only_lengthens_the_time_in_the_line() {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let limit = Duration::from_secs(10);
    let gate = Gate::new(1, limit, PLACE_HOLD, CHECK_ALLOWANCE);
    let before = Clock::now();
    let mut line = Line::default();
    let _client = TcpStream::connect(addr).await.unwrap();
    let (stream, remote) = listener.accept().await.unwrap();
    line.push(&gate, stream, remote);
    for now in [before - limit, before, before + limit / 2] {
        line.expire(&gate, now);
        assert_eq!(line.sockets.len(), 1);
    }
    line.expire(&gate, Clock::now() + limit);
    assert!(line.sockets.is_empty());
}

/// The address that the line of the log names is the one with the most connections, those in the line counted too.
#[tokio::test]
async fn the_log_names_the_address_with_the_most_places_and_line() {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let gate = Gate::new(1, Duration::from_secs(10), PLACE_HOLD, CHECK_ALLOWANCE);
    let mut line = Line::default();
    let one: IpAddr = "192.0.2.1".parse().unwrap();
    let many: IpAddr = "192.0.2.2".parse().unwrap();
    let mut clients = Vec::new();
    for from in [one, many, many, many] {
        clients.push(TcpStream::connect(addr).await.unwrap());
        let (stream, _) = listener.accept().await.unwrap();
        line.push(&gate, stream, SocketAddr::new(from, 4000));
    }
    assert_eq!(gate.state().most_from(one), many);

    // The first one of the line gets the only place, and counts there.
    let admitted = gate.admit(&mut line).ok();
    assert_eq!(gate.state().lined.get(&one), None);
    assert_eq!(gate.state().lined.get(&many), Some(&3));
    assert_eq!(gate.state().most_from(one), many);

    line.expire(&gate, Clock::now() + Duration::from_secs(20));
    assert!(gate.state().lined.is_empty());
    assert_eq!(gate.state().most_from(many), one);
    drop(admitted);
}
