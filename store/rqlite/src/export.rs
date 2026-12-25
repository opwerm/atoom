//! `Export` over rqlite (store/rqlite/docs/design.md "Export"). rqlite keeps no transaction open between requests, so one write copies
//! the items and their index entries into two tables of their own, and the pages are read from the copy, which is then dropped.
//!
//! One task does all of it, apart from the call: it drops the copy also when the caller goes away, the call with it. The copy is held by
//! a row in the meta table that the task renews. A driver that died leaves the row and the tables; the row's time passes, and the next
//! export, the sweeper or the next start drops them.

use std::collections::VecDeque;
use std::time::Duration;

use anyhow::{Context as _, anyhow, bail};
use atoom_store::atoom::store::v1alpha1::{ExportGuarantee, ExportResponse, StoredItem};
use atoom_store_conformance::rules::{self, now_ms};
use connectrpc::{ConnectError, ServiceStream};
use serde_json::Value;
use tokio::sync::{mpsc, oneshot};
use tokio::time::Instant;

use crate::client::{Level, NOT_NULL_FAILED, Outcome, first_failure, rows};
use crate::service::{Driver, engine_down, items};
use crate::sql::export_id;

/// How long one export may take unless the driver is told otherwise.
pub const DEFAULT_MAX_DURATION: Duration = Duration::from_secs(3600);

/// How long a row in the meta table holds an export without a renewal, and how often a running export renews it.
pub(crate) const HELD: Duration = Duration::from_secs(60);
pub(crate) const RENEW: Duration = Duration::from_secs(20);

/// The most items and value bytes of one read of the copy.
const PAGE_ITEMS: usize = 100;
const PAGE_BYTES: usize = rules::EXPORT_BATCH_BYTES;

enum Sent {
    Page(Vec<StoredItem>),
    /// The whole copy was sent: the stream may end with `end`.
    Done,
    Failed(ConnectError),
}

/// Starts an export of the items under `prefixes` (checked and in order; none: every item). It answers once the copy is made, or
/// with the refusal.
pub(crate) async fn start(
    driver: Driver,
    prefixes: Vec<Vec<u8>>,
    most: Duration,
) -> Result<ServiceStream<ExportResponse>, ConnectError> {
    let (ready_tx, ready) = oneshot::channel();
    // One page waits in the channel and one in the task: a slow caller holds no more.
    let (tx, rx) = mpsc::channel(1);
    tokio::spawn(run(driver, prefixes, most, ready_tx, tx));
    let started = ready
        .await
        .map_err(|_| engine_down(anyhow!("the export ended before it began")))??;
    let items = futures::stream::unfold(
        (rx, VecDeque::<StoredItem>::new(), false),
        |(mut rx, mut queued, over)| async move {
            if over {
                return None;
            }
            loop {
                if let Some(item) = queued.pop_front() {
                    return Some((Ok(item), (rx, queued, false)));
                }
                match rx.recv().await {
                    Some(Sent::Page(page)) => queued.extend(page),
                    Some(Sent::Done) => return None,
                    Some(Sent::Failed(e)) => return Some((Err(e), (rx, queued, true))),
                    // The task is gone without a word: what was sent is no export.
                    None => {
                        let e = engine_down(anyhow!("the export stopped"));
                        return Some((Err(e), (rx, queued, true)));
                    }
                }
            }
        },
    );
    Ok(rules::export_stream(
        ExportGuarantee::EXPORT_GUARANTEE_SNAPSHOT,
        started,
        items,
    ))
}

async fn run(
    driver: Driver,
    prefixes: Vec<Vec<u8>>,
    most: Duration,
    ready: oneshot::Sender<Result<i64, ConnectError>>,
    tx: mpsc::Sender<Sent>,
) {
    let deadline = Instant::now() + most;
    let (id, started, asked, count) = match begin(&driver, &prefixes).await {
        Ok(begun) => begun,
        Err(e) => {
            let _ = ready.send(Err(e));
            return;
        }
    };
    let ended = if ready.send(Ok(started)).is_ok() {
        send(&driver, &id, count, asked, deadline, &tx).await
    } else {
        None
    };
    // The copy goes before the caller hears of the end, so that the next export is not refused.
    drop_copy(&driver, &id).await;
    match ended {
        Some(Ok(())) => {
            let _ = tx.send(Sent::Done).await;
        }
        Some(Err(e)) => {
            let _ = tx.send(Sent::Failed(e)).await;
        }
        None => {}
    }
}

/// Makes the copy, and returns its id, the moment it shows, the moment its hold counts from (before the write was sent) and the
/// number of items in it.
async fn begin(
    driver: &Driver,
    prefixes: &[Vec<u8>],
) -> Result<(String, i64, Instant, u64), ConnectError> {
    if let Err(e) = drop_abandoned(driver).await {
        tracing::warn!(error = %format!("{e:#}"), "abandoned exports were not dropped");
    }
    let id = rules::new_log_epoch()
        .map(|n| format!("{n:016x}"))
        .map_err(|e| engine_down(e.into()))?;
    let asked = Instant::now();
    let now = now_ms();
    let stmts = driver
        .ns()
        .export_begin(&id, prefixes, now, held_until(driver, now));
    let out = match driver.rq().request(&stmts, true).await {
        Ok(out) => out,
        // The write may have been made: what it left is dropped, or waits for its time to pass.
        Err(e) => {
            drop_copy(driver, &id).await;
            return Err(engine_down(e));
        }
    };
    if let Some((i, code, message)) = first_failure(&out) {
        if i == 0 && code == Some(NOT_NULL_FAILED) {
            return Err(rules::export_busy());
        }
        return Err(engine_down(anyhow!(
            "export statement {i} failed: {message}"
        )));
    }
    let count = rows(&out, stmts.len() - 1)
        .map_err(engine_down)?
        .first()
        .and_then(|r| r.first())
        .and_then(Value::as_u64);
    let Some(count) = count else {
        drop_copy(driver, &id).await;
        return Err(engine_down(anyhow!("the copy was not counted")));
    };
    Ok((id, now, asked, count))
}

/// Sends the copy page by page. `None`: the caller has gone.
async fn send(
    driver: &Driver,
    id: &str,
    count: u64,
    held: Instant,
    deadline: Instant,
    tx: &mpsc::Sender<Sent>,
) -> Option<Result<(), ConnectError>> {
    let mut after = String::new();
    let mut sent = 0;
    // When the last write of the hold was sent, not when it was answered: the row's time counts from then, so the next renewal
    // keeps its margin however long the answer took.
    let mut renewed = held;
    loop {
        if renewed.elapsed() >= driver.export_renew {
            let asked = Instant::now();
            if let Err(e) = renew(driver, id).await {
                return Some(Err(engine_down(e)));
            }
            renewed = asked;
        }
        if Instant::now() >= deadline {
            return Some(Err(rules::export_too_long()));
        }
        let page = match page(driver, id, &after).await {
            Ok(page) => page,
            Err(e) => return Some(Err(engine_down(e))),
        };
        let Some(last) = page.last().and_then(|s| s.item.as_option()) else {
            return Some(if sent == count {
                Ok(())
            } else {
                Err(engine_down(anyhow!("{sent} items read of {count} copied")))
            });
        };
        after = String::from_utf8_lossy(&last.key).into_owned();
        sent += page.len() as u64;
        // Waits for the caller to take the page before, and keeps the copy held while it waits.
        loop {
            tokio::select! {
                room = tx.reserve() => {
                    room.ok()?.send(Sent::Page(page));
                    break;
                }
                () = tokio::time::sleep_until(renewed + driver.export_renew) => {
                    let asked = Instant::now();
                    if let Err(e) = renew(driver, id).await {
                        return Some(Err(engine_down(e)));
                    }
                    renewed = asked;
                }
                () = tokio::time::sleep_until(deadline) => return Some(Err(rules::export_too_long())),
            }
        }
    }
}

async fn page(driver: &Driver, id: &str, after: &str) -> anyhow::Result<Vec<StoredItem>> {
    let stmt = driver.ns().export_page(id, after, PAGE_ITEMS, PAGE_BYTES);
    let out = driver.rq().query(Level::Linearizable, &[stmt]).await?;
    let found = rows(&out, 0)?;
    let mut columns = Vec::with_capacity(found.len());
    // The mark of each item, in order: the rows of one item follow each other.
    let mut marks = Vec::new();
    let mut held: Option<&Value> = None;
    for r in found {
        let [rest @ .., logged] = r.as_slice() else {
            bail!("a row of no columns");
        };
        columns.push(rest.to_vec());
        if held != r.first() {
            held = r.first();
            marks.push(logged.as_i64().context("logged")? != 0);
        }
    }
    let read = items(&columns)?;
    anyhow::ensure!(read.len() == marks.len(), "a page with rows out of order");
    Ok(read
        .into_iter()
        .zip(marks)
        .map(|(item, logged)| StoredItem {
            item: item.into(),
            logged,
            ..StoredItem::default()
        })
        .collect())
}

fn held_until(driver: &Driver, now: i64) -> i64 {
    now.saturating_add(i64::try_from(driver.export_hold.as_millis()).unwrap_or(i64::MAX))
}

async fn renew(driver: &Driver, id: &str) -> anyhow::Result<()> {
    let now = now_ms();
    let stmt = driver.ns().export_renew(id, now, held_until(driver, now));
    let out = driver.rq().request(&[stmt], false).await?;
    match out.first() {
        Some(Outcome::Done { affected: 1, .. }) => Ok(()),
        _ => bail!("the export is not held any more"),
    }
}

/// Drops the tables of an export. A failure is logged: the row's time passes, and [`drop_abandoned`] drops them.
async fn drop_copy(driver: &Driver, id: &str) {
    let out = driver
        .rq()
        .request(&driver.ns().export_drop(id), true)
        .await;
    let failed = match &out {
        Ok(out) => first_failure(out).map(|(_, _, m)| m.to_owned()),
        Err(e) => Some(format!("{e:#}")),
    };
    if let Some(error) = failed {
        tracing::warn!(error, "the copy of an export was not dropped");
    }
}

/// Drops the tables of the exports that nothing holds: a driver that died, or lost rqlite, left them.
///
/// # Errors
///
/// When rqlite cannot be reached or refuses a statement.
pub(crate) async fn drop_abandoned(driver: &Driver) -> anyhow::Result<()> {
    let now = now_ms();
    let out = driver
        .rq()
        .query(Level::Weak, &[driver.ns().export_abandoned(now)])
        .await?;
    for row in rows(&out, 0)? {
        let Some(id) = row.first().and_then(Value::as_str).and_then(export_id) else {
            continue;
        };
        let out = driver
            .rq()
            .request(&driver.ns().export_drop_abandoned(id, now), true)
            .await?;
        match first_failure(&out) {
            // Renewed since it was read, or another node dropped it.
            Some((0, Some(NOT_NULL_FAILED), _)) | None => {}
            Some((i, _, message)) => bail!("dropping an export, statement {i}: {message}"),
        }
    }
    Ok(())
}
