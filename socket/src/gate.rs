//! The connections of the network listener that are not accepted yet: no first call on them has passed the authenticator and the
//! host's rule. The Go listener has the same.

use std::collections::{BTreeMap, HashMap, VecDeque};
use std::future::Future;
use std::io;
use std::net::{IpAddr, Ipv6Addr, SocketAddr};
use std::pin::Pin;
use std::sync::atomic::{AtomicBool, AtomicU32, Ordering};
use std::sync::{Arc, Mutex, MutexGuard, PoisonError};
use std::task::{Context, Poll, Waker};
use std::time::{Duration, Instant};

use tokio::io::{AsyncRead, AsyncWrite, ReadBuf};
use tokio::net::TcpStream;
use tokio::sync::{Notify, Semaphore, SemaphorePermit, oneshot};
use tokio::time::Instant as Clock;

use crate::accept::{self, Listen, Retry};

/// How many connections may be not accepted at once, unless `max_unaccepted` says otherwise.
pub const DEFAULT_MAX_UNACCEPTED: i32 = 64;
/// How long a connection may stay not accepted, unless `accept_timeout` says otherwise.
pub const DEFAULT_ACCEPT_TIMEOUT: Duration = Duration::from_secs(10);

pub(crate) const LOG_EVERY: Duration = Duration::from_secs(10);
/// How many calls of a connection that is not accepted are examined at once, the refused ones included; a call that is dropped
/// before its verdict makes room again. The refused call that is the last of them ends the connection.
pub(crate) const CALLS_OF_ONE: u32 = 16;
/// What is read of a connection that is not accepted, its TLS handshake included.
pub(crate) const BYTES_OF_ONE: usize = 256 << 10;

/// How long a connection keeps its place before it may be closed to make room for another.
pub(crate) const PLACE_HOLD: Duration = Duration::from_secs(2);
/// The most that the checking of its calls adds to the time a connection has to be accepted.
pub(crate) const CHECK_ALLOWANCE: Duration = Duration::from_secs(30);

/// How many connections may wait in the line for each place.
pub(crate) const LINE_PER_PLACE: usize = 8;
/// The line takes no more than this share of the files the process may have open (its soft limit).
pub(crate) const LINE_SHARE_OF_FILES: u64 = 4;
/// The line is never shorter than this.
pub(crate) const LINE_AT_LEAST: usize = 16;

/// What resolves once a connection with a place is to be closed.
pub(crate) type Ends = Pin<Box<dyn Future<Output = ()> + Send>>;
/// A connection that has its place.
pub(crate) type Admitted = (TcpStream, SocketAddr, (Arc<Place>, Ends));

/// The limits of one listener and the connections that are not accepted.
pub(crate) struct Gate {
    /// 0: no limit.
    pub(crate) max: usize,
    /// How many connections may wait in the line ([`line_size`]).
    pub(crate) line: usize,
    /// `None`: no limit.
    pub(crate) timeout: Option<Duration>,
    hold: Duration,
    allowance: Duration,
    state: Mutex<State>,
    /// Told when something that [`Line::next`] looks at changes; one listener waits, so a permit is kept for it.
    changed: Notify,
}

#[derive(Default)]
struct State {
    next: u64,
    /// By the order they came in, so the oldest first.
    waiting: BTreeMap<u64, Waiting>,
    /// How many connections of each address are in the line.
    lined: HashMap<IpAddr, usize>,
    /// Closed since the last line of the log.
    closed: u64,
    logged: Option<Instant>,
}

struct Waiting {
    from: IpAddr,
    close: oneshot::Sender<()>,
    /// When it got its place.
    placed: Clock,
    /// The calls that the authenticator or the rule has now.
    checking: u32,
    /// Since when `checking` is not 0.
    check_from: Clock,
    /// How long it was not 0, before that.
    checked: Duration,
}

/// One call that is being checked, until it is dropped.
pub(crate) struct Check<'a>(Option<&'a Place>);

impl Drop for Check<'_> {
    fn drop(&mut self) {
        let Some(place) = self.0 else { return };
        let mut s = place.gate.state();
        if let Some(w) = s.waiting.get_mut(&place.id) {
            w.checking -= 1;
            if w.checking == 0 {
                w.checked += w.check_from.elapsed();
                place.gate.changed.notify_one();
            }
        }
    }
}

/// A call that is examined, with its permit of the connection while that is not accepted.
pub(crate) struct Examined<'a>(Option<SemaphorePermit<'a>>);

/// The place of one connection, given up when it is accepted or dropped.
pub(crate) struct Place {
    gate: Arc<Gate>,
    id: u64,
    accepted: AtomicBool,
    /// [`CALLS_OF_ONE`] permits: a call that is examined while the connection is not accepted holds one. A refused call keeps
    /// it for good, a call that is dropped before it has a verdict gives it back. Closed once the connection is accepted, or had
    /// its last refused call: a call that waits to be examined waits no longer.
    examining: Semaphore,
    refusals: AtomicU32,
    last: Notify,
    /// The read that is paused.
    paused: Mutex<Option<Waker>>,
}

impl Gate {
    /// `places`: 0 is the default, a negative number no limit. `timeout`: zero is the default, [`Duration::MAX`] no limit.
    pub(crate) fn new(
        places: i32,
        timeout: Duration,
        hold: Duration,
        allowance: Duration,
    ) -> Arc<Self> {
        let places = if places == 0 {
            DEFAULT_MAX_UNACCEPTED
        } else {
            places
        };
        let timeout = if timeout.is_zero() {
            DEFAULT_ACCEPT_TIMEOUT
        } else {
            timeout
        };
        let max = usize::try_from(places).unwrap_or(0);
        // Read once, here, and never changed. No value is no limit.
        let files = rustix::process::getrlimit(rustix::process::Resource::Nofile).current;
        Arc::new(Self {
            max,
            line: line_size(max, files),
            timeout: (timeout != Duration::MAX).then_some(timeout),
            hold,
            allowance,
            state: Mutex::default(),
            changed: Notify::new(),
        })
    }

    /// Takes the place of `id` away; `None` when it waits no more.
    fn leave(&self, s: &mut State, id: u64) -> Option<Waiting> {
        let w = s.waiting.remove(&id)?;
        self.changed.notify_one();
        Some(w)
    }

    /// When the time that the connection of `id` has to be accepted ends: the timeout, and the time its calls were being checked,
    /// at most the allowance of that. `None`: it waits no more, or has no end.
    fn end_of(&self, id: u64) -> Option<Clock> {
        let s = self.state();
        let w = s.waiting.get(&id)?;
        let mut checked = w.checked;
        if w.checking > 0 {
            checked += w.check_from.elapsed();
        }
        w.placed
            .checked_add(self.timeout?)?
            .checked_add(checked.min(self.allowance))
    }

    fn state(&self) -> MutexGuard<'_, State> {
        self.state.lock().unwrap_or_else(PoisonError::into_inner)
    }

    /// Gives a place to the connection of the line that is next, if one is free or one may be closed to make room. Otherwise the
    /// line stays as it is, and the answer is when a place may be made free; `None`: only a change can do it, or the line is
    /// empty.
    fn admit(self: &Arc<Self>, line: &mut Line) -> Result<Admitted, Option<Clock>> {
        if line.sockets.is_empty() {
            return Err(None);
        }
        let (id, taken, closed) = {
            let mut s = self.state();
            let now = Clock::now();
            if self.max != 0 && s.waiting.len() >= self.max {
                let (out, next) = s.choose(now, self.hold);
                let Some(w) = out.and_then(|id| self.leave(&mut s, id)) else {
                    return Err(next);
                };
                s.count(w.from);
                let _ = w.close.send(());
            }
            let held = s.held();
            let first = line
                .sockets
                .iter()
                .enumerate()
                .min_by_key(|(_, q)| held.get(&q.from).copied().unwrap_or(0))
                .map(|(i, _)| i);
            let Some(taken) = first.and_then(|i| line.sockets.remove(i)) else {
                return Err(None);
            };
            s.unline(taken.from);
            let (close, closed) = oneshot::channel();
            s.next += 1;
            let id = s.next;
            let w = Waiting {
                from: taken.from,
                close,
                placed: now,
                checking: 0,
                check_from: now,
                checked: Duration::ZERO,
            };
            s.waiting.insert(id, w);
            (id, taken, closed)
        };
        let (place, ends) = self.place(id, closed);
        Ok((taken.stream, taken.remote, (place, ends)))
    }

    /// The place of `id`, and the future that resolves once its connection is to be closed, and never once it is accepted.
    fn place(self: &Arc<Self>, id: u64, closed: oneshot::Receiver<()>) -> (Arc<Place>, Ends) {
        let place = Arc::new(Place {
            gate: self.clone(),
            id,
            accepted: AtomicBool::new(false),
            examining: Semaphore::new(CALLS_OF_ONE as usize),
            refusals: AtomicU32::new(0),
            last: Notify::new(),
            paused: Mutex::default(),
        });
        let (mine, gate) = (Arc::downgrade(&place), self.clone());
        let ends: Ends = Box::pin(async move {
            let told = async {
                // An error is the sender dropped without a word: the connection was accepted.
                if closed.await.is_err() {
                    std::future::pending::<()>().await;
                }
            };
            let late = async {
                loop {
                    let Some(end) = gate.end_of(id) else {
                        std::future::pending().await
                    };
                    if Clock::now() >= end {
                        break;
                    }
                    tokio::time::sleep_until(end).await;
                }
                // A connection that waits no more was accepted, or is out already.
                if !mine.upgrade().is_none_or(|place| place.expire()) {
                    std::future::pending::<()>().await;
                }
            };
            tokio::select! {
                () = told => {}
                () = late => {}
            }
        });
        (place, ends)
    }
}

/// The connections that the listener took from the system and that have no place yet, the oldest first. Nothing is read of them
/// and none has a task. There are at most [`line_size`] of them, and one stays no longer than the accept timeout.
/// Dropping the line closes them all.
#[derive(Default)]
pub(crate) struct Line {
    sockets: VecDeque<Queued>,
    retry: Retry,
}

struct Queued {
    stream: TcpStream,
    remote: SocketAddr,
    from: IpAddr,
    came: Clock,
}

impl Line {
    /// The next connection with a place: the task that calls it owns the listener and the line, takes every connection from the
    /// system at once and hands out the places as they are free. It may be dropped at any wait, the line is kept.
    pub(crate) async fn next(
        &mut self,
        listener: &impl Listen<Stream = TcpStream, Addr = SocketAddr>,
        gate: &Arc<Gate>,
    ) -> io::Result<Admitted> {
        loop {
            let now = Clock::now();
            self.expire(gate, now);
            let place_at = match gate.admit(self) {
                Ok(admitted) => return Ok(admitted),
                Err(at) => at,
            };
            self.trim(gate);
            let late_at = self
                .sockets
                .front()
                .and_then(|q| q.came.checked_add(gate.timeout?));
            let wake = [place_at, late_at].into_iter().flatten().min();
            tokio::select! {
                biased;
                () = gate.changed.notified() => {}
                () = tokio::time::sleep_until(wake.unwrap_or(now)), if wake.is_some() => {}
                taken = accept::next(listener, &mut self.retry) => {
                    let (stream, remote) = taken?;
                    self.push(gate, stream, remote);
                }
            }
        }
    }

    fn push(&mut self, gate: &Gate, stream: TcpStream, remote: SocketAddr) {
        let from = origin(remote.ip());
        *gate.state().lined.entry(from).or_insert(0) += 1;
        self.sockets.push_back(Queued {
            stream,
            remote,
            from,
            came: Clock::now(),
        });
    }

    /// Closes the connections that have been in the line for the accept timeout at `now`.
    fn expire(&mut self, gate: &Gate, now: Clock) {
        let Some(limit) = gate.timeout else { return };
        while let Some(q) = self
            .sockets
            .pop_front_if(|q| now.saturating_duration_since(q.came) >= limit)
        {
            let mut s = gate.state();
            s.unline(q.from);
            s.count(q.from);
        }
    }

    /// While the line is over its size, closes the newest connection of the address that has the most in it.
    fn trim(&mut self, gate: &Gate) {
        while self.sockets.len() > gate.line {
            let mut s = gate.state();
            let most = s.lined.values().copied().max();
            let newest = self
                .sockets
                .iter()
                .rposition(|q| s.lined.get(&q.from).copied() == most);
            let Some(q) = newest.and_then(|i| self.sockets.remove(i)) else {
                return;
            };
            s.unline(q.from);
            s.count(q.from);
        }
    }
}

impl State {
    /// The connection to close to make room: one that was not accepted for a while. While there is none yet, when there may be
    /// one; both `None` when only a change can free a place.
    fn choose(&self, now: Clock, hold: Duration) -> (Option<u64>, Option<Clock>) {
        let held = self.held();
        let (mut out, mut most) = (None, 0);
        for (id, w) in &self.waiting {
            let holds = held.get(&w.from).copied().unwrap_or(0);
            if w.checking == 0 && holds > most {
                (out, most) = (Some((*id, w.placed + hold)), holds);
            }
        }
        match out {
            Some((_, at)) if now < at => (None, Some(at)),
            out => (out.map(|(id, _)| id), None),
        }
    }

    fn held(&self) -> HashMap<IpAddr, usize> {
        let mut held = HashMap::new();
        for w in self.waiting.values() {
            *held.entry(w.from).or_insert(0) += 1;
        }
        held
    }

    /// Takes one connection of the address `from` off the count of the line.
    fn unline(&mut self, from: IpAddr) {
        if let Some(n) = self.lined.get_mut(&from) {
            *n -= 1;
            if *n == 0 {
                self.lined.remove(&from);
            }
        }
    }

    /// The address that has the most connections, with a place or in the line; `from` when none has more than it.
    fn most_from(&self, from: IpAddr) -> IpAddr {
        let mut all = self.held();
        for (a, n) in &self.lined {
            *all.entry(*a).or_insert(0) += n;
        }
        all.iter()
            .max_by_key(|(_, n)| **n)
            .filter(|(_, n)| **n > all.get(&from).copied().unwrap_or(0))
            .map_or(from, |(a, _)| *a)
    }

    /// Counts a connection that is closed for its place or its time, and writes the line of the log when one is due.
    fn count(&mut self, from: IpAddr) {
        self.closed += 1;
        if self.logged.is_some_and(|t| t.elapsed() < LOG_EVERY) {
            return;
        }
        let most = self.most_from(from);
        tracing::info!(
            closed = self.closed,
            most_from = %most,
            "connections with no accepted call were closed"
        );
        self.closed = 0;
        self.logged = Some(Instant::now());
    }
}

impl Place {
    fn accepted(&self) -> bool {
        self.accepted.load(Ordering::SeqCst)
    }

    /// Whether a call of the connection goes to the authenticator: `None` when it does not. At most [`CALLS_OF_ONE`] calls,
    /// those that were refused included, go at once. A further one waits until one of them is dropped or the connection is
    /// accepted, and is not examined if it had its last refused call first; one whose connection closes meanwhile is dropped
    /// with it.
    pub(crate) async fn examine(&self) -> Option<Examined<'_>> {
        if !self.accepted() {
            if let Ok(permit) = self.examining.try_acquire() {
                return Some(Examined(Some(permit)));
            }
            // An error: closed, so accepted or past its last refused call.
            if let Ok(permit) = self.examining.acquire().await {
                // The permit may come from a call that was dropped because its connection closed. A call of HTTP/2 sees
                // that when it yields, and is dropped here, before the authenticator is asked.
                tokio::task::yield_now().await;
                return Some(Examined(Some(permit)));
            }
        }
        self.accepted().then_some(Examined(None))
    }

    /// Counts a refused call of a connection that is not accepted.
    pub(crate) fn refused(&self, call: Examined<'_>) {
        if let Some(permit) = call.0 {
            permit.forget();
        }
        if !self.accepted() && self.refusals.fetch_add(1, Ordering::SeqCst) + 1 == CALLS_OF_ONE {
            self.examining.close();
            self.last.notify_one();
        }
    }

    /// Resolves once the connection had the last refused call it may have.
    pub(crate) async fn last_refusal(&self) {
        self.last.notified().await;
    }

    /// Takes the place back because the connection is to be closed; false when it waits no more.
    pub(crate) fn expire(&self) -> bool {
        let mut s = self.gate.state();
        let Some(w) = self.gate.leave(&mut s, self.id) else {
            return false;
        };
        s.count(w.from);
        true
    }

    /// Counts a call that the authenticator or the rule has, until what it returns is dropped.
    pub(crate) fn checking(&self) -> Check<'_> {
        if self.accepted() {
            return Check(None);
        }
        let mut s = self.gate.state();
        let Some(w) = s.waiting.get_mut(&self.id) else {
            return Check(None);
        };
        if w.checking == 0 {
            w.check_from = Clock::now();
        }
        w.checking += 1;
        Check(Some(self))
    }

    /// A call of the connection passed the guard: it waits no more, for as long as it lives.
    pub(crate) fn accept(&self) {
        if !self.accepted.swap(true, Ordering::SeqCst) {
            self.gate.leave(&mut self.gate.state(), self.id);
            self.examining.close();
            if let Some(read) = self.paused().take() {
                read.wake();
            }
        }
    }

    fn paused(&self) -> MutexGuard<'_, Option<Waker>> {
        self.paused.lock().unwrap_or_else(PoisonError::into_inner)
    }
}

/// The stream of a connection: until it is accepted, [`BYTES_OF_ONE`] are read of it, then reading pauses. A connection that is
/// closed drops its stream, so a paused read ends with it.
pub(crate) struct Budgeted<S> {
    inner: S,
    place: Arc<Place>,
    read: usize,
}

impl<S> Budgeted<S> {
    pub(crate) fn new(inner: S, place: Arc<Place>) -> Self {
        Self {
            inner,
            place,
            read: 0,
        }
    }
}

impl<S: AsyncRead + Unpin> AsyncRead for Budgeted<S> {
    fn poll_read(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &mut ReadBuf<'_>,
    ) -> Poll<io::Result<()>> {
        let me = &mut *self;
        if !me.place.accepted() {
            let left = BYTES_OF_ONE - me.read;
            if left == 0 {
                *me.place.paused() = Some(cx.waker().clone());
                // It may have been accepted before the waker was there.
                if !me.place.accepted() {
                    return Poll::Pending;
                }
            } else {
                let room = left.min(buf.remaining());
                let mut part = ReadBuf::new(buf.initialize_unfilled_to(room));
                let polled = Pin::new(&mut me.inner).poll_read(cx, &mut part);
                let n = part.filled().len();
                buf.advance(n);
                me.read += n;
                return polled;
            }
        }
        Pin::new(&mut me.inner).poll_read(cx, buf)
    }
}

impl<S: AsyncWrite + Unpin> AsyncWrite for Budgeted<S> {
    fn poll_write(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &[u8],
    ) -> Poll<io::Result<usize>> {
        Pin::new(&mut self.inner).poll_write(cx, buf)
    }

    fn poll_write_vectored(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        bufs: &[io::IoSlice<'_>],
    ) -> Poll<io::Result<usize>> {
        Pin::new(&mut self.inner).poll_write_vectored(cx, bufs)
    }

    fn is_write_vectored(&self) -> bool {
        self.inner.is_write_vectored()
    }

    fn poll_flush(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        Pin::new(&mut self.inner).poll_flush(cx)
    }

    fn poll_shutdown(mut self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        Pin::new(&mut self.inner).poll_shutdown(cx)
    }
}

impl Drop for Place {
    fn drop(&mut self) {
        // Nothing waits on a place that is gone: it only leaves the gate.
        if !self.accepted() {
            self.gate.leave(&mut self.gate.state(), self.id);
        }
    }
}

/// The size of the line for `places` in a process that may have `files` open (`None`: no limit): the smaller of
/// [`LINE_PER_PLACE`] for each place and the line's share of the files, and at least [`LINE_AT_LEAST`].
fn line_size(places: usize, files: Option<u64>) -> usize {
    let share = files.map_or(usize::MAX, |n| {
        usize::try_from(n / LINE_SHARE_OF_FILES).unwrap_or(usize::MAX)
    });
    places
        .saturating_mul(LINE_PER_PLACE)
        .min(share)
        .max(LINE_AT_LEAST)
}

#[cfg(test)]
#[path = "gate_tests.rs"]
mod tests;

/// What places are counted by: an IPv4 address, or the /64 of an IPv6 one.
fn origin(ip: IpAddr) -> IpAddr {
    match ip.to_canonical() {
        IpAddr::V6(a) => IpAddr::V6(Ipv6Addr::from_bits(a.to_bits() & (u128::MAX << 64))),
        v4 => v4,
    }
}
