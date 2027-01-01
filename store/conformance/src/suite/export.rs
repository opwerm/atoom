//! The cases of `Export` (docs/store-port.md "Export"): a whole read, as `Restore` takes it, at the guarantee the driver declares.

use std::sync::atomic::{AtomicBool, AtomicU32, Ordering};
use std::time::Duration;

use anyhow::{Context, bail, ensure};
use atoom_socket::Client;
use atoom_store::atoom::store::v1alpha1::{
    CapabilitiesResponse, DriverItem, ExportGuarantee, ExportRequest, ExportResponse, Put,
    StoredItem,
};
use atoom_store_export::Check;
use connectrpc::ConnectError;
use connectrpc::error::ErrorCode;
use futures::{StreamExt, TryStreamExt};

use super::restore::kept;
use super::{Suite, absent, del, expect_refusal, index, put, refusal_of};
use crate::rules::{MAX_EXPORT_PREFIXES, MAX_RESTORE, ms_to_ts, now_ms};
use crate::{Case, boxed, run_case, skip_case};

const SNAPSHOT: ExportGuarantee = ExportGuarantee::EXPORT_GUARANTEE_SNAPSHOT;
pub(super) const INTERVAL: ExportGuarantee = ExportGuarantee::EXPORT_GUARANTEE_INTERVAL;
const UNSPECIFIED: ExportGuarantee = ExportGuarantee::EXPORT_GUARANTEE_UNSPECIFIED;

/// The driver's own refusal of a guarantee the contract does not name. The kit cannot tell it from the server's over a socket,
/// which refuses the value first as `unknown_name`; a driver's own test runs this over a client of a server with that rule
/// switched off (`atoom_socket::UnknownNames::accept`).
///
/// # Errors
///
/// The export was not refused with `guarantee` at `at_least`.
pub async fn export_refuses_an_unknown_guarantee(client: Client) -> anyhow::Result<()> {
    let s = Suite::new(client);
    let res = s
        .export(vec![s.key("export", "")], buffa::EnumValue::from(99))
        .await
        .map(|_| ());
    expect_refusal(
        res,
        ErrorCode::InvalidArgument,
        "guarantee",
        Some("at_least"),
    )
}

/// The names of the cases a driver that declares an export runs, for the skips of one that does not.
const CASES: [&str; 7] = [
    "export_holds_every_item_once",
    "export_guarantee_asked_for",
    "export_is_checked_whole_first",
    "export_is_one_point_in_time",
    "export_caller_goes_away",
    "export_two_at_once",
    "export_of_many_batches",
];

/// The size of each item that stands between the two of the torn-read case, and how many there are: more than any buffer between the
/// driver and the caller holds, so that a driver that reads as the caller does has not read the last item when the first has arrived.
const FILLER: usize = 100 << 10;
const FILLERS: usize = 100;

/// How many items the case of many batches writes.
const MANY: usize = 20_000;

/// How long the kit waits for a driver to be done with an export whose caller went away.
const FREED: Duration = Duration::from_secs(15);

/// The keys that the writer of the torn-read case changes together, under two prefixes: the first of the export, the last, and
/// the two places of a token that is always at one of them.
struct Torn {
    first: Vec<u8>,
    last: Vec<u8>,
    tokens: [Vec<u8>; 2],
}

impl Torn {
    /// Whether the items are as one transaction of the writer left them.
    fn held(&self, got: &[StoredItem]) -> anyhow::Result<()> {
        ensure!(
            got.first().is_some_and(|i| key_of(i) == self.first),
            "the first key is not first"
        );
        let amount = |key: &[u8]| -> anyhow::Result<u32> {
            let item = got.iter().find(|i| key_of(i) == key).context("no item")?;
            let item = item_of(item);
            ensure!(
                item.indexes.len() == 1 && item.indexes[0].value == item.value,
                "an index entry is not as its item: they were read apart"
            );
            Ok(String::from_utf8(item.value)?.parse()?)
        };
        let (x, y) = (amount(&self.first)?, amount(&self.last)?);
        ensure!(x + y == 100, "{x} and {y} were never held at once");
        let tokens = self
            .tokens
            .iter()
            .filter(|t| got.iter().any(|i| key_of(i) == **t))
            .count();
        ensure!(tokens == 1, "{tokens} tokens: there is always one");
        ensure!(got.len() == FILLERS + 3, "{} items", got.len());
        Ok(())
    }
}

/// The guarantee the driver declares; unspecified when it serves no `Export`.
fn declared(caps: Option<&CapabilitiesResponse>) -> ExportGuarantee {
    caps.and_then(|c| c.export.as_known())
        .unwrap_or(UNSPECIFIED)
}

/// The cases of `Export`, by what the driver declares.
pub(super) async fn cases(
    s: &Suite,
    caps: Option<&CapabilitiesResponse>,
    expect: Option<ExportGuarantee>,
) -> Vec<Case> {
    let guarantee = declared(caps);
    let mut cases = vec![match expect {
        Some(want) => {
            run_case("export_declared", async move {
                ensure!(
                    guarantee == want,
                    "the driver declares the export {guarantee:?}, want {want:?}"
                );
                Ok(())
            })
            .await
        }
        None => skip_case(
            "export_declared",
            "the run does not hold the driver to Export (no expectation given)",
        ),
    }];
    if guarantee == UNSPECIFIED {
        for name in CASES {
            cases.push(skip_case(
                name,
                "the driver does not declare Export (capabilities.export is unset)",
            ));
        }
        cases.push(run_case("no_export_is_refused", boxed(|| s.no_export_is_refused())).await);
        return cases;
    }
    let tail = caps.is_none_or(|c| c.tail_log);
    let counter = caps.is_none_or(|c| c.counter);
    let keyed = caps.is_some_and(|c| c.counter_idempotent);
    cases.push(
        run_case(
            "export_holds_every_item_once",
            boxed(|| s.export_holds_every_item_once(tail, counter, keyed)),
        )
        .await,
    );
    cases.push(
        run_case(
            "export_guarantee_asked_for",
            boxed(|| s.export_guarantee_asked_for(guarantee)),
        )
        .await,
    );
    cases.push(
        run_case(
            "export_is_checked_whole_first",
            boxed(|| s.export_is_checked_whole_first()),
        )
        .await,
    );
    cases.push(if guarantee == SNAPSHOT {
        run_case("export_is_one_point_in_time", boxed(|| s.export_is_one_point_in_time())).await
    } else {
        skip_case(
            "export_is_one_point_in_time",
            "the driver declares INTERVAL: an export of a store that is written to is not one point in time",
        )
    });
    cases.push(
        run_case(
            "export_caller_goes_away",
            boxed(|| s.export_caller_goes_away()),
        )
        .await,
    );
    cases.push(run_case("export_two_at_once", boxed(|| s.export_two_at_once())).await);
    cases.push(
        run_case(
            "export_of_many_batches",
            boxed(|| s.export_of_many_batches()),
        )
        .await,
    );
    cases
}

type Stream = connectrpc::client::ServerStream<
    <atoom_socket::Transport as connectrpc::client::ClientTransport>::ResponseBody,
    atoom_store::atoom::store::v1alpha1::__buffa::view::ExportResponseView<'static>,
>;

/// An export that is being read. Its messages are held to the proto: their order, the count and the hash.
pub(super) struct Reading {
    stream: Stream,
    check: Check,
}

impl Reading {
    /// The next message as the check takes it; None when the stream has ended.
    async fn message(&mut self) -> anyhow::Result<Option<ExportResponse>> {
        Ok(self.stream.message().await?.map(|m| m.to_owned_message()))
    }

    /// The items of the next batch, in the order they came; None when the export is complete and agrees with its end.
    pub(super) async fn batch(&mut self) -> anyhow::Result<Option<Vec<StoredItem>>> {
        loop {
            let Some(m) = self.message().await? else {
                std::mem::replace(&mut self.check, Check::new())
                    .finish()
                    .map_err(|e| anyhow::anyhow!("not an export: {e}"))?;
                return Ok(None);
            };
            let items = self
                .check
                .take(m)
                .map_err(|e| anyhow::anyhow!("not an export: {e}"))?;
            ensure!(
                items.len() <= MAX_RESTORE,
                "a batch of {} items, more than a Restore takes",
                items.len()
            );
            if !items.is_empty() {
                return Ok(Some(items));
            }
        }
    }

    /// The items not read yet.
    pub(super) async fn rest(mut self) -> anyhow::Result<Vec<StoredItem>> {
        let mut all = Vec::new();
        while let Some(items) = self.batch().await? {
            all.extend(items);
        }
        Ok(all)
    }
}

/// Bytes that do not compress: a connection that compresses would else hold a whole export of fillers in its buffers, and the
/// cases that need an export to be still running would not have one.
fn noise(seed: usize, len: usize) -> Vec<u8> {
    let mut x = 0x9e37_79b9_7f4a_7c15_u64 ^ (seed as u64 + 1);
    let mut out = Vec::with_capacity(len + 8);
    while out.len() < len {
        x ^= x << 13;
        x ^= x >> 7;
        x ^= x << 17;
        out.extend_from_slice(&x.to_le_bytes());
    }
    out.truncate(len);
    out
}

fn item_of(s: &StoredItem) -> DriverItem {
    s.item.as_option().cloned().unwrap_or_default()
}

fn key_of(s: &StoredItem) -> Vec<u8> {
    s.item
        .as_option()
        .map(|i| i.key.clone())
        .unwrap_or_default()
}

fn ordered(items: &[StoredItem]) -> anyhow::Result<()> {
    ensure!(
        items.windows(2).all(|w| key_of(&w[0]) < key_of(&w[1])),
        "the items are not in the order of their keys, each once"
    );
    Ok(())
}

fn is_busy(e: &ConnectError) -> bool {
    e.code == ErrorCode::ResourceExhausted
}

impl Suite {
    /// Opens an export and reads its `start`, so that a refusal of the driver is the error of this call.
    pub(super) async fn export(
        &self,
        prefixes: Vec<Vec<u8>>,
        at_least: buffa::EnumValue<ExportGuarantee>,
    ) -> Result<Reading, ConnectError> {
        let stream = self
            .rpc()
            .export(ExportRequest {
                prefixes,
                at_least,
                ..ExportRequest::default()
            })
            .await?;
        let mut reading = Reading {
            stream,
            check: Check::new(),
        };
        let broken = |e: String| ConnectError::new(ErrorCode::Internal, e);
        let start = match reading.stream.message().await? {
            Some(m) => m.to_owned_message(),
            None => return Err(broken("an export with no message".into())),
        };
        reading
            .check
            .take(start)
            .map_err(|e| broken(format!("not an export: {e}")))?;
        Ok(reading)
    }

    /// An export of the keys under `prefix`, read to its end; asked again while the driver is busy with another.
    async fn exported(&self, prefix: &[u8]) -> anyhow::Result<Vec<StoredItem>> {
        let until = tokio::time::Instant::now() + FREED;
        loop {
            match self.export(vec![prefix.to_vec()], INTERVAL.into()).await {
                Ok(reading) => return reading.rest().await,
                Err(e) if is_busy(&e) && tokio::time::Instant::now() < until => {
                    tokio::time::sleep(Duration::from_millis(100)).await;
                }
                Err(e) => return Err(e).context("Export"),
            }
        }
    }

    /// A driver that declares no export says so, and sends nothing.
    async fn no_export_is_refused(&self) -> anyhow::Result<()> {
        match self
            .export(vec![self.key("export", "")], INTERVAL.into())
            .await
        {
            Err(e) => ensure!(
                e.code == ErrorCode::Unimplemented,
                "Export answered {:?}, want unimplemented",
                e.code
            ),
            Ok(_) => bail!("a driver that does not declare Export served it"),
        }
        Ok(())
    }

    /// Every item under the prefixes is in the export once, with every part of it and its mark, as a `Query` shows it and in its order.
    /// An item past its expiry is not there.
    async fn export_holds_every_item_once(
        &self,
        tail: bool,
        counter: bool,
        keyed: bool,
    ) -> anyhow::Result<()> {
        let k = |n: &str| self.key("export-all", n);
        let hour = (now_ms() / 1000 + 3600) * 1000;
        let bytes: Vec<u8> = (0..=255u8).collect();
        let mut puts = vec![
            put(&k("empty"), b""),
            put(&k("every-byte"), &bytes),
            put(&k("large"), &bytes.repeat(1200)),
            Put {
                expires_at: ms_to_ts(hour + 123).into(),
                indexes: vec![index("owner", b"\x00\xff"), index("owner", b"b")],
                ..put(&k("full"), b"v")
            },
            Put {
                expires_at: ms_to_ts(now_ms() - 10_000).into(),
                ..put(&k("expired"), b"gone")
            },
            put(&k("other/x"), b"x"),
        ];
        if tail {
            puts.push(Put {
                log: true,
                ..put(&k("logged"), b"v")
            });
        }
        for p in puts {
            self.transact(vec![absent(&p.key)], vec![p], vec![])
                .await
                .context("a write")?;
        }
        if counter {
            self.add(&k("counter"), 7, i64::MAX, Some(hour))
                .await
                .context("an add")?;
        }
        if keyed {
            self.add_keyed(&k("counter-keyed"), 1, i64::MAX, "once")
                .await
                .context("an add with a key")?;
        }
        let prefix = self.key("export-all", "");
        let got = self.exported(&prefix).await?;
        ordered(&got)?;
        let want = self.query_all(&prefix, 3).await?;
        ensure!(
            got.len() == want.len(),
            "{} items exported, a query gives {}",
            got.len(),
            want.len()
        );
        for (g, w) in got.iter().zip(&want) {
            let item = item_of(g);
            let name = String::from_utf8_lossy(&w.key).into_owned();
            ensure!(
                item.key == w.key && kept(&item) == kept(w),
                "{name} is not as a query shows it"
            );
            ensure!(
                g.logged == (tail && w.key == k("logged")),
                "{name} has the mark logged = {}",
                g.logged
            );
        }
        ensure!(
            !got.iter().any(|g| key_of(g) == k("expired")),
            "an item past its expiry was exported"
        );

        // Several prefixes, out of order and one inside another: their union, each item once, in the order of the keys.
        let both = self
            .export(
                vec![k("other/"), k("e"), k("empty"), k("other/")],
                INTERVAL.into(),
            )
            .await
            .context("several prefixes")?
            .rest()
            .await?;
        let names: Vec<Vec<u8>> = both.iter().map(key_of).collect();
        ensure!(
            names == [k("empty"), k("every-byte"), k("other/x")],
            "several prefixes gave {} items",
            names.len()
        );
        // No prefix is the whole store.
        let all = self
            .export(Vec::new(), INTERVAL.into())
            .await
            .context("no prefix")?
            .rest()
            .await?;
        ordered(&all)?;
        ensure!(
            got.iter().all(|g| all.iter().any(|a| a == g)),
            "an export of the whole store lacks an item"
        );
        // A prefix with nothing under it.
        ensure!(
            self.exported(&k("nothing/")).await?.is_empty(),
            "an empty prefix gave items"
        );
        // The clean-up at the end finds what a query shows, which an expired item is not.
        self.transact(vec![], vec![], vec![del(&k("expired"))])
            .await?;
        Ok(())
    }

    /// A driver that gives an interval only refuses a caller who asks for a snapshot, or says nothing.
    async fn export_guarantee_asked_for(&self, gives: ExportGuarantee) -> anyhow::Result<()> {
        for at_least in [UNSPECIFIED, SNAPSHOT, INTERVAL] {
            let prefix = self.key("export", "none/");
            let got = self.export(vec![prefix], at_least.into()).await;
            if at_least == INTERVAL || gives == SNAPSHOT {
                let reading = got.with_context(|| format!("at least {at_least:?}"))?;
                ensure!(reading.rest().await?.is_empty(), "items of nothing");
            } else {
                expect_refusal(
                    got.map(|_| ()),
                    ErrorCode::FailedPrecondition,
                    "guarantee",
                    Some("at_least"),
                )?;
            }
        }
        Ok(())
    }

    async fn export_is_checked_whole_first(&self) -> anyhow::Result<()> {
        let prefix = self.key("export", "");
        let many = vec![prefix.clone(); MAX_EXPORT_PREFIXES + 1];
        expect_refusal(
            self.export(many, INTERVAL.into()).await.map(|_| ()),
            ErrorCode::InvalidArgument,
            "batch",
            Some("prefixes"),
        )?;
        expect_refusal(
            self.export(vec![prefix.clone(), b"a b".to_vec()], INTERVAL.into())
                .await
                .map(|_| ()),
            ErrorCode::InvalidArgument,
            "address",
            Some("prefixes[1]"),
        )?;
        // A server that refuses unknown names (record 0104) answers before the driver does, with its own reason.
        let res = self
            .export(vec![prefix], buffa::EnumValue::from(99))
            .await
            .map(|_| ());
        let unknown = res
            .as_ref()
            .err()
            .and_then(refusal_of)
            .is_some_and(|r| r.reason == "unknown_name");
        expect_refusal(
            res,
            ErrorCode::InvalidArgument,
            if unknown { "unknown_name" } else { "guarantee" },
            Some("at_least"),
        )?;
        Ok(())
    }

    /// The write of the torn-read case, one transaction: the amount `n % 101` moves from the first item to the last, each with an
    /// index entry that holds the same amount as its value, and the token moves: it is deleted under one prefix and made under the
    /// other. `n` 0 makes the items.
    async fn moves(&self, torn: &Torn, n: u32) -> anyhow::Result<()> {
        let held = |key: &[u8], amount: u32| {
            let amount = amount.to_string();
            Put {
                indexes: vec![index("amount", amount.as_bytes())],
                ..put(key, amount.as_bytes())
            }
        };
        let (from, to) = if n.is_multiple_of(2) {
            (&torn.tokens[1], &torn.tokens[0])
        } else {
            (&torn.tokens[0], &torn.tokens[1])
        };
        let gone = if n == 0 { vec![] } else { vec![del(from)] };
        self.transact(
            vec![],
            vec![
                held(&torn.first, 100 - n % 101),
                held(&torn.last, n % 101),
                put(to, b"token"),
            ],
            gone,
        )
        .await
        .context("a transfer")?;
        Ok(())
    }

    /// Writes the fillers of a case under `<case>/m<n>`.
    async fn fill(&self, case: &str) -> anyhow::Result<()> {
        for i in 0..FILLERS {
            let key = self.key(case, &format!("m{i:03}"));
            self.transact(vec![], vec![put(&key, &noise(i, FILLER))], vec![])
                .await
                .context("a filler")?;
        }
        Ok(())
    }

    async fn unfill(&self, case: &str) -> anyhow::Result<()> {
        for i in 0..FILLERS {
            let key = self.key(case, &format!("m{i:03}"));
            self.transact(vec![], vec![], vec![del(&key)]).await?;
        }
        Ok(())
    }

    /// A writer runs from before the export is asked for until it has been read, moving an amount and a token between two prefixes
    /// in one transaction ([`Suite::moves`]). In every round the export of the two is as the store was at one moment: the amounts
    /// add up, each index entry holds what its item does, and there is one token. The writer is not held up.
    async fn export_is_one_point_in_time(&self) -> anyhow::Result<()> {
        let case = "export-torn";
        let torn = Torn {
            first: self.key(case, "p/a"),
            last: self.key(case, "q/z"),
            tokens: [self.key(case, "p/t"), self.key(case, "q/t")],
        };
        let prefixes = vec![self.key(case, "p/"), self.key(case, "q/")];
        self.moves(&torn, 0).await?;
        // Between the items that change, in the order of the keys.
        let filled = "export-torn/p";
        self.fill(filled).await?;
        let made = AtomicU32::new(0);
        let read = AtomicBool::new(false);
        // The writer's moves made since `from`: waits for `n` of them.
        let more = |from: u32, n: u32| {
            let made = &made;
            async move {
                let until = tokio::time::Instant::now() + FREED;
                while made.load(Ordering::SeqCst) < from + n {
                    ensure!(
                        tokio::time::Instant::now() < until,
                        "the writer is held up by the export"
                    );
                    tokio::time::sleep(Duration::from_millis(2)).await;
                }
                Ok(())
            }
        };
        let writer = async {
            let mut n = 0;
            while !read.load(Ordering::SeqCst) {
                n += 1;
                self.moves(&torn, n).await?;
                made.store(n, Ordering::SeqCst);
            }
            anyhow::Ok(())
        };
        let reader = async {
            let done = async {
                for round in 0..5 {
                    more(made.load(Ordering::SeqCst), 3).await?;
                    let mut reading = self
                        .export(prefixes.clone(), SNAPSHOT.into())
                        .await
                        .context("Export")?;
                    let mut got = reading.batch().await?.context("no batch")?;
                    // The first batch has arrived and the caller reads no more: the writer goes on.
                    more(made.load(Ordering::SeqCst), 3).await?;
                    got.extend(reading.rest().await?);
                    torn.held(&got)
                        .with_context(|| format!("round {round}: the export is torn"))?;
                }
                anyhow::Ok(())
            }
            .await;
            read.store(true, Ordering::SeqCst);
            done
        };
        let (written, checked) = futures::join!(writer, reader);
        // What the reader found first: a writer that failed leaves it waiting.
        written.context("the writer")?;
        checked?;
        self.unfill(filled).await
    }

    /// A caller that drops the stream after its first batch leaves the driver free for the next export.
    async fn export_caller_goes_away(&self) -> anyhow::Result<()> {
        let case = "export-gone";
        self.fill(case).await?;
        let prefix = self.key(case, "");
        for _ in 0..3 {
            let until = tokio::time::Instant::now() + FREED;
            let mut reading = loop {
                match self.export(vec![prefix.clone()], INTERVAL.into()).await {
                    Ok(r) => break r,
                    Err(e) if is_busy(&e) && tokio::time::Instant::now() < until => {
                        tokio::time::sleep(Duration::from_millis(100)).await;
                    }
                    Err(e) => return Err(e).context("an export after one that was dropped"),
                }
            };
            reading.batch().await?.context("no batch")?;
            drop(reading);
        }
        let got = self.exported(&prefix).await?;
        ensure!(got.len() == FILLERS, "{} items after", got.len());
        self.unfill(case).await
    }

    /// While one export is being read, a second one is either whole or refused as busy; the first stays whole.
    async fn export_two_at_once(&self) -> anyhow::Result<()> {
        let case = "export-two";
        self.fill(case).await?;
        let prefix = self.key(case, "");
        let mut first = self
            .export(vec![prefix.clone()], INTERVAL.into())
            .await
            .context("the first")?;
        let mut got = first.batch().await?.context("no batch")?;
        match self.export(vec![prefix.clone()], INTERVAL.into()).await {
            Ok(second) => {
                let n = second.rest().await.context("the second")?.len();
                ensure!(n == FILLERS, "the second holds {n} items");
            }
            Err(e) => ensure!(
                is_busy(&e),
                "the second was answered {:?}, want resource_exhausted",
                e.code
            ),
        }
        got.extend(first.rest().await.context("the first")?);
        ensure!(got.len() == FILLERS, "the first holds {} items", got.len());
        ordered(&got)?;
        self.unfill(case).await
    }

    /// Many small items come whole, in order, in batches that a `Restore` takes.
    async fn export_of_many_batches(&self) -> anyhow::Result<()> {
        let case = "export-many";
        let key = |i: usize| self.key(case, &format!("{i:05}"));
        let ids: Vec<usize> = (0..MANY).collect();
        // The case is about the export: an engine that throttles this load (DynamoDB, a new on-demand table) answers some writes
        // `unavailable`, and each such write, unconditional, is sent again.
        futures::stream::iter(ids.chunks(25))
            .map(|some| {
                let puts: Vec<_> = some.iter().map(|i| put(&key(*i), b"v")).collect();
                resent(move || self.transact(vec![], puts.clone(), vec![]))
            })
            .buffer_unordered(8)
            .try_collect::<Vec<_>>()
            .await
            .context("the writes")?;
        let got = self.exported(&self.key(case, "")).await?;
        ensure!(got.len() == MANY, "{} items of {MANY}", got.len());
        ordered(&got)?;
        futures::stream::iter(ids.chunks(25))
            .map(|some| {
                let deletes: Vec<_> = some.iter().map(|i| del(&key(*i))).collect();
                resent(move || self.transact(vec![], vec![], deletes.clone()))
            })
            .buffer_unordered(8)
            .try_collect::<Vec<_>>()
            .await
            .context("the removals")?;
        Ok(())
    }
}

/// How many times [`resent`] sends one write: with its waits, some 36 seconds of them.
const SENDS: u32 = 12;

/// Sends a write again while it is answered `unavailable`, after a wait that doubles from 200 ms up to 5 s. Only for a write that may
/// be applied twice: no condition, and nothing that reads the version it made.
async fn resent<T, F>(mut send: impl FnMut() -> F) -> Result<T, ConnectError>
where
    F: Future<Output = Result<T, ConnectError>>,
{
    let mut wait = Duration::from_millis(200);
    for _ in 1..SENDS {
        match send().await {
            Err(e) if e.code == ErrorCode::Unavailable => {
                tokio::time::sleep(wait).await;
                wait = (wait * 2).min(Duration::from_secs(5));
            }
            answer => return answer,
        }
    }
    send().await
}

#[cfg(test)]
mod tests {
    use std::cell::Cell;

    use connectrpc::ConnectError;
    use connectrpc::error::ErrorCode;

    use super::resent;

    fn answered(code: ErrorCode) -> ConnectError {
        ConnectError::new(code, "engine")
    }

    #[tokio::test]
    async fn a_write_answered_unavailable_is_sent_again() {
        let sends = Cell::new(0);
        let got = resent(|| {
            sends.set(sends.get() + 1);
            let n = sends.get();
            async move {
                if n < 3 {
                    Err(answered(ErrorCode::Unavailable))
                } else {
                    Ok(n)
                }
            }
        })
        .await;
        assert_eq!(got.ok(), Some(3));
    }

    #[tokio::test]
    async fn any_other_refusal_is_not() {
        let sends = Cell::new(0);
        let got: Result<(), _> = resent(|| {
            sends.set(sends.get() + 1);
            async { Err(answered(ErrorCode::InvalidArgument)) }
        })
        .await;
        assert!(got.is_err());
        assert_eq!(sends.get(), 1);
    }
}
