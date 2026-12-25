//! The round trip of `Export` and `Restore` between two drivers (docs/store-port.md "Export"): the items of one, written into the other
//! and back.

use std::collections::{BTreeMap, BTreeSet};

use anyhow::{Context, bail, ensure};
use atoom_socket::Client;
use atoom_store::atoom::store::v1alpha1::{
    CapabilitiesResponse, DriverItem, Put, QueryRequest, RestoreOutcome, StoredItem,
};

use super::export::INTERVAL;
use super::restore::{Kept, RESTORED, SAME, kept, stored};
use super::{ARRIVES, Suite, absent, at_version, del, index, put};
use crate::rules::{ms_to_ts, now_ms};
use crate::{Case, run_case, skip_case};

/// The size of the largest value of the set: under the 380 KiB that the DynamoDB driver takes.
const LARGE: usize = 300 << 10;

/// Moves a set of items from the driver behind `from` to the one behind `to`, and back, and compares item by item: the version, the value,
/// the expiry, the index entries and the counter, and the change-log rows of the items that were logged where both keep a log. Both drivers
/// must serve `Restore`. It reads with `Query`, writes under a prefix of its own and removes what it wrote.
pub async fn move_suite(from: Client, to: Client) -> Vec<Case> {
    let a = Suite::new(from);
    let b = Suite {
        client: to,
        base: a.base.clone(),
    };
    let mut cases = Vec::new();
    let mut held = None;
    cases.push(
        run_case("move_fill", async {
            held = Some(fill(&a, &b).await?);
            Ok(())
        })
        .await,
    );
    if let Some(set) = &held {
        cases.push(run_case("move_there", carry(&a, &b, set)).await);
        cases.push(run_case("move_again_is_same", again(&a, &b, set)).await);
        cases.push(
            run_case("move_back", async {
                a.cleanup().await.context("emptying the first driver")?;
                carry(&b, &a, set).await
            })
            .await,
        );
    } else {
        for name in ["move_there", "move_again_is_same", "move_back"] {
            cases.push(skip_case(name, "there is nothing to move (move_fill)"));
        }
    }
    cases.push(
        run_case("move_cleanup", async {
            a.cleanup().await.context("the first driver")?;
            b.cleanup().await.context("the second driver")
        })
        .await,
    );
    cases
}

/// What the first driver was filled with.
struct Set {
    /// Each item as the first driver answered it.
    items: BTreeMap<Vec<u8>, Kept>,
    /// The keys that were written with a log row. No read shows the mark yet, so the kit remembers it.
    logged: BTreeSet<Vec<u8>>,
}

async fn declares(s: &Suite, which: &str) -> anyhow::Result<CapabilitiesResponse> {
    let caps = s
        .capabilities()
        .await?
        .with_context(|| format!("{which} does not serve Capabilities"))?;
    ensure!(
        caps.restore,
        "{which} ({}) does not declare restore: start it with --allow-restore",
        caps.store
    );
    ensure!(
        caps.export.to_i32() != 0,
        "{which} ({}) does not declare export",
        caps.store
    );
    Ok(caps)
}

/// Fills the first driver with items a move must carry: versions above 1, expiries with and without a part of a second, values that are
/// empty, of every byte and large, several index entries of one name, counters, and logged items where both drivers keep a log. One item is
/// past its expiry, which no read shows and no move carries.
async fn fill(a: &Suite, b: &Suite) -> anyhow::Result<Set> {
    let (from, to) = (
        declares(a, "the first driver").await?,
        declares(b, "the second driver").await?,
    );
    let log = from.tail_log && to.tail_log;
    let hour = (now_ms() / 1000 + 3600) * 1000;
    let bytes: Vec<u8> = (0..=255u8).collect();
    let mut puts = Vec::new();
    for i in 0..120i64 {
        let k = a.key("move", &format!("many-{i:03}"));
        puts.push(Put {
            expires_at: match i % 3 {
                0 => None.into(),
                1 => ms_to_ts(hour + i * 1000).into(),
                _ => ms_to_ts(hour + i).into(),
            },
            indexes: vec![index("third", &[u8::try_from(i % 3).unwrap_or(0)])],
            log: log && i % 2 == 0,
            ..put(&k, format!("value {i}").as_bytes())
        });
    }
    puts.push(put(&a.key("move", "empty"), b""));
    puts.push(put(&a.key("move", "every-byte"), &bytes));
    puts.push(put(&a.key("move", "large"), &bytes.repeat(LARGE / 256)));
    puts.push(Put {
        indexes: vec![
            index("owner", b"b"),
            index("owner", b"\x00\xff"),
            index("kind", b""),
        ],
        ..put(&a.key("move", "entries"), b"v")
    });
    puts.push(Put {
        expires_at: ms_to_ts(now_ms() - 10_000).into(),
        ..put(&a.key("move", "expired"), b"gone")
    });
    let mut logged = BTreeSet::new();
    for (n, p) in puts.into_iter().enumerate() {
        if p.log {
            logged.insert(p.key.clone());
        }
        a.transact(vec![absent(&p.key)], vec![p.clone()], vec![])
            .await
            .context("a first write")?;
        // Every fifth item has a history: version 3.
        if n % 5 == 0 && !p.key.ends_with(b"expired") {
            for v in 1..=2 {
                a.transact(vec![at_version(&p.key, v)], vec![p.clone()], vec![])
                    .await
                    .context("a second write")?;
            }
        }
    }
    if from.counter && to.counter {
        for (name, adds) in [("counter-a", 1), ("counter-b", 4)] {
            for _ in 0..adds {
                a.add(&a.key("move", name), 7, i64::MAX, Some(hour))
                    .await
                    .context("an add")?;
            }
        }
    }
    let items = read(a).await?;
    ensure!(
        items.len() >= 124 && !items.contains_key(&a.key("move", "expired")),
        "the first driver shows {} items of the set",
        items.len()
    );
    let versions: BTreeSet<u64> = items.values().map(|i| i.0).collect();
    ensure!(
        versions.contains(&1) && versions.contains(&3),
        "the set has the versions {versions:?}, want 1 and 3 among them"
    );
    Ok(Set { items, logged })
}

/// Every item of the run, read linearizably, in pages smaller than the set.
async fn read_items(s: &Suite) -> anyhow::Result<Vec<DriverItem>> {
    let (mut all, mut token) = (Vec::new(), Vec::new());
    for _ in 0..1000 {
        let r = s
            .rpc()
            .query(QueryRequest {
                prefix: s.key("move", ""),
                page_size: 50,
                page_token: token,
                linearizable: true,
                ..QueryRequest::default()
            })
            .await?
            .into_owned();
        all.extend(r.items);
        if r.next_page_token.is_empty() {
            return Ok(all);
        }
        token = r.next_page_token;
    }
    bail!("a listing that never ends")
}

async fn read(s: &Suite) -> anyhow::Result<BTreeMap<Vec<u8>, Kept>> {
    let items = read_items(s).await?;
    let n = items.len();
    let map: BTreeMap<_, _> = items
        .into_iter()
        .map(|i| (i.key.clone(), kept(&i)))
        .collect();
    ensure!(map.len() == n, "a listing gave a key twice");
    Ok(map)
}

/// Exports the items of `from` and restores them into `to`, each batch as it came; the outcomes of all. What the export gives goes in
/// unchanged, and its `logged` marks must be those the items were written with.
async fn copy(from: &Suite, to: &Suite, set: &Set) -> anyhow::Result<Vec<RestoreOutcome>> {
    let mut outcomes = Vec::new();
    let mut marked = BTreeSet::new();
    let mut export = from
        .export(vec![from.key("move", "")], INTERVAL.into())
        .await
        .context("Export")?;
    while let Some(batch) = export.batch().await? {
        marked.extend(
            batch
                .iter()
                .filter(|i| i.logged)
                .filter_map(|i| i.item.as_option().map(|i| i.key.clone())),
        );
        let sent = batch.len();
        let got = to.restore(batch).await?;
        ensure!(got.len() == sent, "{} outcomes for {sent} items", got.len());
        outcomes.extend(got);
    }
    ensure!(
        marked == set.logged,
        "the export marks {} items as logged, {} were written so",
        marked.len(),
        set.logged.len()
    );
    Ok(outcomes)
}

fn all_are(outcomes: &[RestoreOutcome], want: RestoreOutcome, set: &Set) -> anyhow::Result<()> {
    let other = outcomes.iter().filter(|o| **o != want).count();
    ensure!(
        outcomes.len() == set.items.len() && other == 0,
        "of {} items (the set has {}) {other} did not answer {want:?}",
        outcomes.len(),
        set.items.len()
    );
    Ok(())
}

fn compare(got: &BTreeMap<Vec<u8>, Kept>, set: &Set) -> anyhow::Result<()> {
    for (key, want) in &set.items {
        let name = String::from_utf8_lossy(key).into_owned();
        match got.get(key) {
            None => bail!("{name} is missing"),
            Some(g) => ensure!(
                g == want,
                "{name} differs: version {} for {}, {} bytes for {}, expiry {:?} for {:?}, {} index entries for {}, counter {} for {}",
                g.0,
                want.0,
                g.1.len(),
                want.1.len(),
                g.2,
                want.2,
                g.3.len(),
                want.3.len(),
                g.4,
                want.4
            ),
        }
    }
    ensure!(
        got.len() == set.items.len(),
        "{} items came for {}",
        got.len(),
        set.items.len()
    );
    Ok(())
}

/// One way of the move into an empty driver: every item is written, reads back equal, and leaves a put row at its version when it is logged.
async fn carry(from: &Suite, to: &Suite, set: &Set) -> anyhow::Result<()> {
    let mut tail = if set.logged.is_empty() {
        None
    } else {
        Some(to.open_tail(0, 0).await?)
    };
    all_are(&copy(from, to, set).await?, RESTORED, set)?;
    compare(&read(to).await?, set)?;
    let Some(tail) = &mut tail else {
        return Ok(());
    };
    let mut rows = BTreeSet::new();
    for _ in 0..set.logged.len() {
        let row = tail.row(&to.key("move", ""), ARRIVES).await?;
        ensure!(
            !row.deleted && set.items.get(&row.key).map(|i| i.0) == Some(row.version),
            "a row of the move is not a put at the item's version"
        );
        rows.insert(row.key);
    }
    ensure!(
        rows == set.logged,
        "the rows of the move are not those of the logged items"
    );
    // The mark itself came along: a removal that does not ask for a row leaves one.
    if let Some(key) = set.logged.first() {
        let item = to.get(key, true).await?;
        to.transact(vec![], vec![], vec![del(key)]).await?;
        let row = tail.row(key, ARRIVES).await?;
        ensure!(
            row.deleted,
            "the removal of a moved logged item left no delete row"
        );
        let again = StoredItem {
            logged: true,
            ..stored(item)
        };
        ensure!(
            to.restore(vec![again]).await? == [RESTORED],
            "an item that was removed is not restored again"
        );
    }
    Ok(())
}

/// The whole move once more: nothing is written, and everything is the same.
async fn again(from: &Suite, to: &Suite, set: &Set) -> anyhow::Result<()> {
    all_are(&copy(from, to, set).await?, SAME, set)?;
    compare(&read(to).await?, set)
}
