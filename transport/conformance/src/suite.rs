//! The transport-port suite: the cases every driver behind `atoom.transport.v1alpha1.TransportService` must pass. The suite speaks the
//! contract and nothing else, over two clients the caller dials. It looks only at the messages it emitted itself.

use std::time::{Duration, Instant};

use anyhow::{Context, bail, ensure};
use atoom_common::refusal;
use atoom_socket::{Client, Transport};
use atoom_transport::atoom::transport::v1alpha1::{
    AckRequest, CapabilitiesRequest, Delivery, EmitRequest, Message, ReceiveRequest,
    ReceiveResponse, ReceiveResponseView, TransportServiceClient,
};
use buffa::Message as _;
use connectrpc::client::{ClientTransport, ServerStream};
use connectrpc::error::ErrorCode;
use connectrpc::{ConnectError, StreamMessage};

use crate::{Case, NOT_OFFERED, run_case, run_optional};

type Rpc = TransportServiceClient<Transport>;

/// How long a call that must answer, or a delivery that must arrive, is given.
const ANSWERS: Duration = Duration::from_secs(15);
/// How long a stream is watched for a message that must not come.
const SILENT: Duration = Duration::from_millis(1_500);
/// How long a driver is given to let go of a consumer that went away before the next `Receive` is refused for it.
const RELEASE: Duration = Duration::from_secs(10);

/// Runs every case against the driver whose emit side is behind `emit` and whose consume side is behind `receive` (the same socket for a
/// driver that serves both on one), and returns their results. The caller decides what a failure means ([`crate::report`] fails on any
/// failed case and on none run).
pub async fn transport_suite(emit: Client, receive: Client) -> Vec<Case> {
    let no_echo = atoom_socket::check_no_echo(
        emit.clone(),
        "/atoom.transport.v1alpha1.TransportService/Emit",
    );
    // Two sockets that differ are two servers: the consumer's does not answer what is the emitters'.
    let split = emit.socket() != receive.socket();
    let unknown = atoom_socket::check_unknown_name(
        emit.clone(),
        "/atoom.transport.v1alpha1.TransportService/Emit",
        Some("message"),
    );
    let s = Suite::new(emit, receive);
    let mut cases = vec![
        run_case("a_malformed_request_is_not_echoed", no_echo).await,
        run_case("an_unknown_name_is_refused", unknown).await,
        run_case("emit_then_receive_in_order", s.in_order()).await,
        run_case("a_second_consumer_is_refused", s.one_consumer()).await,
        run_case("unacknowledged_messages_come_again", s.at_least_once()).await,
        run_case("acknowledged_messages_do_not_come_again", s.acknowledged()).await,
        run_case(
            "a_redelivered_or_repeated_message_is_one_message",
            s.one_message(),
        )
        .await,
        run_case("malformed_emits", s.malformed()).await,
        run_optional(
            "capabilities_names_the_emitter_of_a_delivery",
            s.names_the_emitter(),
        )
        .await,
        run_optional("capabilities_stores_nothing", s.stores_nothing()).await,
        run_optional("the_size_told_is_accepted", s.size_told()).await,
    ];
    if split {
        cases.push(run_case("the_consumer_side_refuses", s.consumer_refuses()).await);
    }
    cases
}

/// The case of a driver whose host names a caller by an empty string: `Emit` and `Capabilities` (when the driver has it) are refused as
/// `caller`, and nothing is delivered. The suite cannot start such a host, so a driver's own tests do, and call this with clients of it.
pub async fn empty_name_case(emit: Client, receive: Client) -> Case {
    let s = Suite::new(emit, receive);
    run_case("an_empty_name_is_an_unknown_caller", s.empty_name()).await
}

struct Suite {
    emit: Client,
    receive: Client,
    /// The prefix of the ids of this run: `conformance-<nanos><pid>-`.
    run: String,
}

type Inner =
    ServerStream<<Transport as ClientTransport>::ResponseBody, ReceiveResponseView<'static>>;

/// An open stream of deliveries.
struct Stream {
    inner: Inner,
    /// When the stream was opened (again).
    opened: Instant,
    /// Until when a refusal with `already_exists` that comes before any message is the driver still letting go of an earlier
    /// consumer, so that the stream is opened again (see [`Suite::open`]); `None` once a message came.
    release: Option<Instant>,
}

/// What [`Suite::next`] read.
enum Next {
    /// A batch of deliveries.
    Batch(StreamMessage<ReceiveResponse>),
    /// The stream ended without an error.
    End,
    /// Nothing came in the time given.
    Quiet,
}

impl Suite {
    fn new(emit: Client, receive: Client) -> Self {
        let nanos = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .map_or(0, |d| d.as_nanos());
        Self {
            emit,
            receive,
            run: format!("conformance-{:x}{:x}-", nanos, std::process::id()),
        }
    }

    fn id(&self, n: u32) -> String {
        format!("{}{n}", self.run)
    }

    fn emitter(&self) -> Rpc {
        TransportServiceClient::new(self.emit.transport(), self.emit.config())
    }

    fn consumer(&self) -> Rpc {
        TransportServiceClient::new(self.receive.transport(), self.receive.config())
    }

    fn message(&self, n: u32) -> Message {
        Message {
            id: self.id(n),
            payload: format!("{{\"n\":{n}}}\u{0}u{n}a\u{0}u{n}b").into_bytes(),
            ..Message::default()
        }
    }

    async fn emit(&self, m: Message, blocking: bool) -> Result<(), ConnectError> {
        let rpc = self.emitter();
        let call = rpc.emit(EmitRequest {
            message: m.into(),
            blocking,
            ..EmitRequest::default()
        });
        tokio::time::timeout(ANSWERS, call).await.map_err(|_| {
            ConnectError::new(ErrorCode::DeadlineExceeded, "no answer to an emit")
        })??;
        Ok(())
    }

    async fn ack(&self, ids: Vec<u64>) -> anyhow::Result<()> {
        let rpc = self.consumer();
        let call = rpc.ack(AckRequest {
            delivery_ids: ids,
            ..AckRequest::default()
        });
        tokio::time::timeout(ANSWERS, call)
            .await
            .context("no answer to an ack")?
            .context("Ack")?;
        Ok(())
    }

    /// Opens a `Receive` stream. A driver lets go of a consumer that went away only once it has seen that stream end, which it learns
    /// after the consumer dropped it; until then it refuses the next `Receive` with `already_exists`. The refusal is the answer to the
    /// call or, as a Connect stream answers before the handler's first message, the first message of the stream. Both are tried again
    /// for [`RELEASE`] (the second by [`Self::next`]), so that a case may drop its stream and open another at once.
    async fn open(&self) -> anyhow::Result<Stream> {
        let until = Instant::now() + RELEASE;
        Ok(Stream {
            inner: self.receive_until(until).await?,
            opened: Instant::now(),
            release: Some(until),
        })
    }

    /// A `Receive` call, made again while it is refused with `already_exists` and `until` has not passed.
    async fn receive_until(&self, until: Instant) -> anyhow::Result<Inner> {
        loop {
            let err = match self.consumer().receive(ReceiveRequest::default()).await {
                Ok(inner) => return Ok(inner),
                Err(e) => e,
            };
            if err.code != ErrorCode::AlreadyExists || Instant::now() > until {
                bail!("Receive: {err}");
            }
            tokio::time::sleep(Duration::from_millis(100)).await;
        }
    }

    /// The next message of `st`, waited for until `deadline(st)`. A refusal with `already_exists` before any message came is the
    /// driver still letting go of an earlier consumer: the stream delivered nothing, so it is opened again (while its [`RELEASE`] has
    /// not passed) and the deadline is asked again of the new stream.
    async fn next(
        &self,
        st: &mut Stream,
        deadline: impl Fn(&Stream) -> Instant,
    ) -> anyhow::Result<Next> {
        loop {
            let Some(left) = deadline(st).checked_duration_since(Instant::now()) else {
                return Ok(Next::Quiet);
            };
            let err = match tokio::time::timeout(left, st.inner.message()).await {
                Err(_) => return Ok(Next::Quiet),
                Ok(Ok(m)) => {
                    st.release = None;
                    return Ok(m.map_or(Next::End, Next::Batch));
                }
                Ok(Err(e)) => e,
            };
            match st.release {
                Some(until) if err.code == ErrorCode::AlreadyExists && Instant::now() <= until => {
                    tokio::time::sleep(Duration::from_millis(100)).await;
                    st.inner = self.receive_until(until).await?;
                    st.opened = Instant::now();
                }
                _ => return Err(anyhow::Error::new(err).context("the stream failed")),
            }
        }
    }

    /// The deliveries of this run's messages, until `want` of them have come. Messages of other emitters are skipped.
    async fn take(&self, st: &mut Stream, want: usize) -> anyhow::Result<Vec<Delivery>> {
        let until = Instant::now() + ANSWERS;
        let mut got: Vec<Delivery> = Vec::new();
        while got.len() < want {
            let batch = match self.next(st, |_| until).await? {
                Next::Batch(b) => b,
                Next::End => bail!("the stream ended after {} of {want} deliveries", got.len()),
                Next::Quiet => bail!("only {} of {want} deliveries came in time", got.len()),
            };
            for d in batch.to_owned_message().deliveries {
                if d.message.id.starts_with(&self.run) {
                    got.push(d);
                }
            }
        }
        Ok(got)
    }

    /// Like [`Self::take`], but each batch is acknowledged as it comes, as a consumer does that seals what it has: a driver may hold back
    /// later messages until earlier ones are acknowledged (an SQS FIFO queue hands out no message of a group while one of it is in flight).
    async fn take_acking(&self, st: &mut Stream, want: usize) -> anyhow::Result<Vec<Delivery>> {
        let until = Instant::now() + ANSWERS;
        let mut got: Vec<Delivery> = Vec::new();
        while got.len() < want {
            let batch = match self.next(st, |_| until).await? {
                Next::Batch(b) => b,
                Next::End => bail!("the stream ended after {} of {want} deliveries", got.len()),
                Next::Quiet => bail!("only {} of {want} deliveries came in time", got.len()),
            };
            let mine: Vec<Delivery> = batch
                .to_owned_message()
                .deliveries
                .into_iter()
                .filter(|d| d.message.id.starts_with(&self.run))
                .collect();
            if !mine.is_empty() {
                self.ack(mine.iter().map(|d| d.delivery_id).collect())
                    .await?;
            }
            got.extend(mine);
        }
        Ok(got)
    }

    /// The deliveries of the message `id` on `st` until nothing more comes for [`SILENT`] after the last one (or after the stream was
    /// opened).
    async fn drain(&self, st: &mut Stream, id: &str) -> anyhow::Result<Vec<Delivery>> {
        let mut got: Vec<Delivery> = Vec::new();
        let mut last = Instant::now();
        loop {
            match self.next(st, |s| s.opened.max(last) + SILENT).await? {
                Next::Quiet | Next::End => return Ok(got),
                Next::Batch(batch) => {
                    for d in batch.to_owned_message().deliveries {
                        if d.message.id == id {
                            got.push(d);
                            last = Instant::now();
                        }
                    }
                }
            }
        }
    }

    /// Ensures that no delivery of this run's messages comes on `st` for [`SILENT`] from when the stream was opened (again).
    async fn silent(&self, st: &mut Stream) -> anyhow::Result<()> {
        loop {
            match self.next(st, |s| s.opened + SILENT).await? {
                Next::Quiet | Next::End => return Ok(()),
                Next::Batch(batch) => {
                    for d in batch.to_owned_message().deliveries {
                        ensure!(
                            !d.message.id.starts_with(&self.run),
                            "the message {} came though none was due",
                            d.message.id
                        );
                    }
                }
            }
        }
    }

    async fn in_order(&self) -> anyhow::Result<()> {
        let mut st = self.open().await?;
        for (n, blocking) in [(1, false), (2, true), (3, true)] {
            self.emit(self.message(n), blocking)
                .await
                .with_context(|| format!("Emit {n}"))?;
        }
        // Acknowledged as they come: a driver may deliver no further ahead of the acknowledgements than one batch.
        let got = self.take_acking(&mut st, 3).await?;
        for (i, d) in got.iter().enumerate() {
            let n = u32::try_from(i + 1)?;
            let want = self.message(n);
            ensure!(
                d.message.id == want.id,
                "delivery {i}: the message {} came where {} was due",
                d.message.id,
                want.id
            );
            ensure!(
                d.message.payload == want.payload,
                "delivery {i}: the message is not the message emitted"
            );
            ensure!(!d.emitter.is_empty(), "delivery {i}: no emitter");
            ensure!(d.delivery_id != 0, "delivery {i}: delivery id 0");
        }
        ensure!(
            got.windows(2).all(|w| w[0].delivery_id < w[1].delivery_id),
            "the delivery ids do not increase with the order of the emits"
        );
        Ok(())
    }

    async fn one_consumer(&self) -> anyhow::Result<()> {
        // The first stream is served (a message comes on it) before the second is asked for, so that the refusal is for this one.
        let mut first = self.open().await?;
        self.emit(self.message(5), true).await.context("Emit")?;
        let held = self.take(&mut first, 1).await?;
        let second = self.consumer().receive(ReceiveRequest::default()).await;
        let refused = match second {
            Err(e) => e,
            Ok(mut st) => match tokio::time::timeout(ANSWERS, st.message()).await {
                Ok(Err(e)) => e,
                Ok(Ok(m)) => bail!(
                    "a second consumer was served while the first was open: {}",
                    m.is_some()
                ),
                Err(_) => bail!("a second consumer was neither served nor refused"),
            },
        };
        ensure!(
            refused.code == ErrorCode::AlreadyExists,
            "a second consumer: want already_exists, got {:?}",
            refused.code
        );
        drop(first);
        self.ack(held.iter().map(|d| d.delivery_id).collect()).await
    }

    async fn at_least_once(&self) -> anyhow::Result<()> {
        // Both are in the transport before the stream opens, so that a driver that delivers one batch ahead of the acknowledgements has
        // both in its first batch.
        for n in [10, 11] {
            self.emit(self.message(n), true).await.context("Emit")?;
        }
        let mut st = self.open().await?;
        let first = self.take(&mut st, 2).await?;
        // The consumer goes away without acknowledging.
        drop(st);
        let mut st = self.open().await?;
        let again = self.take(&mut st, 2).await?;
        let ids = |d: &[Delivery]| {
            d.iter()
                .map(|d| (d.delivery_id, d.message.id.clone()))
                .collect::<Vec<_>>()
        };
        ensure!(
            ids(&first) == ids(&again),
            "the messages did not come again under the same ids: {:?} then {:?}",
            ids(&first),
            ids(&again)
        );
        self.ack(again.iter().map(|d| d.delivery_id).collect())
            .await
    }

    async fn acknowledged(&self) -> anyhow::Result<()> {
        let mut st = self.open().await?;
        self.emit(self.message(20), true).await.context("Emit")?;
        let got = self.take(&mut st, 1).await?;
        // An id that no message has is ignored, so that a repeated acknowledgement is harmless.
        self.ack(vec![got[0].delivery_id, u64::MAX - 1])
            .await
            .context("an acknowledgement with an unknown id")?;
        self.ack(vec![got[0].delivery_id])
            .await
            .context("a repeated acknowledgement")?;
        drop(st);
        let mut st = self.open().await?;
        self.silent(&mut st).await
    }

    /// A message that is delivered again after its consumer went away, and a message emitted twice under one id (a producer's retry), end
    /// as exactly one message when the consumer keeps one message for each id, as a consumer that deduplicates by the message's id does:
    /// every delivery of the id carries the payload emitted, whole, so that the message kept loses nothing whichever delivery made it. The message comes at least twice (the redelivery), and once it is acknowledged under every id it came with, it does not
    /// come again.
    async fn one_message(&self) -> anyhow::Result<()> {
        let m = self.message(40);
        let id = m.id.clone();
        // The emit and its retry: both are accepted (a driver may keep both, or one).
        self.emit(m.clone(), true).await.context("Emit")?;
        self.emit(m.clone(), true)
            .await
            .context("the same message emitted again")?;
        // The first consumer takes it and goes away without acknowledging.
        let mut st = self.open().await?;
        let mut all = self.take(&mut st, 1).await?;
        drop(st);
        // The next one takes it again, and everything else of that id that comes.
        let mut st = self.open().await?;
        let again = self.take(&mut st, 1).await?;
        all.extend(again);
        all.extend(self.drain(&mut st, &id).await?);
        ensure!(
            all.len() >= 2,
            "the message did not come again after its consumer went away"
        );
        // The consumer: one message for each id; a delivery of an id it has must carry the payload it has.
        let mut kept: std::collections::BTreeMap<String, Vec<u8>> =
            std::collections::BTreeMap::new();
        for d in &all {
            ensure!(
                d.message.payload == m.payload,
                "a delivery of {id} does not carry the payload emitted: part of a deduplicated message would be lost"
            );
            kept.entry(d.message.id.clone())
                .or_insert_with(|| d.message.payload.clone());
        }
        ensure!(kept.len() == 1, "{} messages for one message", kept.len());
        let mut ids: Vec<u64> = all.iter().map(|d| d.delivery_id).collect();
        ids.sort_unstable();
        ids.dedup();
        self.ack(ids).await?;
        drop(st);
        // Acknowledged under every id it came with, it does not come again.
        let mut st = self.open().await?;
        let late = self.drain(&mut st, &id).await?;
        ensure!(
            late.is_empty(),
            "the message came again after every delivery of it was acknowledged"
        );
        Ok(())
    }

    /// What `Capabilities` says of the caller, the emitter name and the bound, or `None` when the driver does not have the call.
    async fn capabilities(&self) -> anyhow::Result<Option<(String, u32)>> {
        let rpc = self.emitter();
        let call = rpc.capabilities(CapabilitiesRequest::default());
        match tokio::time::timeout(ANSWERS, call)
            .await
            .context("no answer to Capabilities")?
        {
            Ok(r) => {
                let r = r.into_owned();
                Ok(Some((r.emitter, r.max_message_bytes)))
            }
            Err(e) if e.code == ErrorCode::Unimplemented => Ok(None),
            Err(e) => Err(anyhow::Error::new(e).context("Capabilities")),
        }
    }

    async fn names_the_emitter(&self) -> anyhow::Result<Option<&'static str>> {
        let Some(first) = self.capabilities().await? else {
            return Ok(Some(NOT_OFFERED));
        };
        ensure!(!first.0.is_empty(), "Capabilities names no emitter");
        ensure!(
            self.capabilities().await? == Some(first.clone()),
            "Capabilities answered otherwise when asked twice"
        );
        let mut st = self.open().await?;
        self.emit(self.message(50), true).await.context("Emit")?;
        let got = self.take_acking(&mut st, 1).await?;
        ensure!(
            got[0].emitter == first.0,
            "Capabilities names {:?}, and the delivery carries {:?}",
            first.0,
            got[0].emitter
        );
        Ok(None)
    }

    async fn stores_nothing(&self) -> anyhow::Result<Option<&'static str>> {
        if self.capabilities().await?.is_none() {
            return Ok(Some(NOT_OFFERED));
        }
        let mut st = self.open().await?;
        // Everything queued before this marker is behind us once it came.
        self.emit(self.message(60), true).await.context("Emit")?;
        self.take_acking(&mut st, 1).await?;
        for _ in 0..3 {
            self.capabilities().await?;
        }
        let next = self.message(61);
        self.emit(next.clone(), true).await.context("Emit")?;
        let until = Instant::now() + ANSWERS;
        loop {
            let batch = match self.next(&mut st, |_| until).await? {
                Next::Batch(b) => b,
                Next::End => bail!("the stream ended before the message came"),
                Next::Quiet => bail!("the message did not come in time"),
            };
            let deliveries = batch.to_owned_message().deliveries;
            // A marker that a driver kept twice may come again; anything else was stored by a call that stores nothing.
            let Some(d) = deliveries.iter().find(|d| d.message.id != self.id(60)) else {
                continue;
            };
            ensure!(
                d.message.id == next.id,
                "the message {:?} was delivered, and only Capabilities calls came before {} (a message that another sender emitted \
                 meanwhile fails this case too)",
                d.message.id,
                next.id
            );
            self.ack(vec![d.delivery_id]).await?;
            return Ok(None);
        }
    }

    /// A message whose Protobuf encoding is `len` octets, or `None` when `len` is too small for one of this run.
    fn sized(&self, n: u32, len: usize) -> Option<Message> {
        // A length is one octet more when it passes a power of 128, so some sizes no payload makes: a longer id then does.
        for pad in ["", "-", "--"] {
            let mut m = Message {
                id: format!("{}{pad}", self.id(n)),
                ..Message::default()
            };
            let head = usize::try_from(m.encoded_len()).ok()?;
            for varint in 1..=5 {
                m.payload = vec![b'x'; len.checked_sub(head + 1 + varint)?];
                if usize::try_from(m.encoded_len()).ok()? == len {
                    return Some(m);
                }
            }
        }
        None
    }

    async fn size_told(&self) -> anyhow::Result<Option<&'static str>> {
        let Some((_, max)) = self.capabilities().await? else {
            return Ok(Some(NOT_OFFERED));
        };
        // 0 is "not told", which a driver with the call may answer: there is nothing to hold it to, and nothing was skipped.
        if max == 0 {
            return Ok(None);
        }
        let max = usize::try_from(max)?;
        let exact = self
            .sized(70, max)
            .context("the size told is too small for a message")?;
        let over = self
            .sized(71, max + 1)
            .context("the size told is too small for a message")?;
        let mut st = self.open().await?;
        self.emit(exact.clone(), true)
            .await
            .with_context(|| format!("an emit of {max} octets, the size told"))?;
        let got = self.take_acking(&mut st, 1).await?;
        ensure!(
            got[0].message.payload == exact.payload,
            "the message of the size told is not the message emitted"
        );
        expect_refusal(
            self.emit(over, true).await,
            ErrorCode::InvalidArgument,
            "bound",
            "message",
        )
        .with_context(|| format!("an emit of one octet more than {max}"))?;
        Ok(None)
    }

    async fn consumer_refuses(&self) -> anyhow::Result<()> {
        let res = self
            .consumer()
            .capabilities(CapabilitiesRequest::default())
            .await;
        match res {
            Err(e) if e.code == ErrorCode::Unimplemented => Ok(()),
            Err(e) => bail!("want unimplemented on the consumer side, got {:?}", e.code),
            Ok(_) => bail!("the consumer side answered Capabilities"),
        }
    }

    async fn empty_name(&self) -> anyhow::Result<()> {
        expect_refusal(
            self.emit(self.message(80), true).await,
            ErrorCode::PermissionDenied,
            "caller",
            "",
        )
        .context("an Emit of a caller named by an empty string")?;
        let res = self
            .emitter()
            .capabilities(CapabilitiesRequest::default())
            .await;
        match res {
            Err(e) if e.code == ErrorCode::Unimplemented => {}
            res => expect_refusal(res.map(|_| ()), ErrorCode::PermissionDenied, "caller", "")
                .context("Capabilities of a caller named by an empty string")?,
        }
        let mut st = self.open().await?;
        self.silent(&mut st).await
    }

    async fn malformed(&self) -> anyhow::Result<()> {
        let bad = [
            (None, "message"),
            (
                Some(Message {
                    payload: b"{}".to_vec(),
                    ..Message::default()
                }),
                "message.id",
            ),
            (
                Some(Message {
                    id: self.id(30),
                    ..Message::default()
                }),
                "message.payload",
            ),
        ];
        for (m, field) in bad {
            let res = self
                .emitter()
                .emit(EmitRequest {
                    message: m.map(Into::into).unwrap_or_default(),
                    ..EmitRequest::default()
                })
                .await;
            expect_refusal(res.map(|_| ()), ErrorCode::InvalidArgument, "schema", field)
                .with_context(|| format!("an emit with no {field}"))?;
        }
        Ok(())
    }
}

/// Checks that `res` is the refusal `code` with `reason` and the field path `field`.
fn expect_refusal<T: std::fmt::Debug>(
    res: Result<T, ConnectError>,
    code: ErrorCode,
    reason: &str,
    field: &str,
) -> anyhow::Result<()> {
    let err = match res {
        Ok(v) => bail!("want the refusal {code:?}/{reason}, got success: {v:?}"),
        Err(e) => e,
    };
    let r = refusal::detail(&err);
    ensure!(
        err.code == code && r.as_ref().is_some_and(|r| r.reason == reason),
        "want {code:?}/{reason}, got {:?}/{:?}",
        err.code,
        r.as_ref().map(|r| r.reason.as_str())
    );
    let path = r.map(|r| r.field_path).unwrap_or_default();
    ensure!(path == field, "want the field path {field:?}, got {path:?}");
    Ok(())
}
