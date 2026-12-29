//! The cases of `Restore` (docs/store-port.md "Restore"): items at the versions they had, written only where the driver holds nothing.

use anyhow::{Context, bail, ensure};
use atoom_store::atoom::store::v1alpha1::{
    CapabilitiesResponse, DriverItem, Put, RestoreOutcome, RestoreRequest, StoredItem,
};
use connectrpc::ConnectError;
use connectrpc::error::ErrorCode;

use super::{
    ARRIVES, SILENT, SWEPT_RUNS, Suite, Tick, absent, at_version, del, expect_refusal, index,
    is_absent, put, soon, wait_past,
};
use crate::rules::{MAX_RESTORE, MAX_RESTORE_VERSION, ms_to_ts, now_ms, ts_to_ms};
use crate::{Case, boxed, run_case, skip_case};

pub(super) const RESTORED: RestoreOutcome = RestoreOutcome::RESTORE_OUTCOME_RESTORED;
pub(super) const SAME: RestoreOutcome = RestoreOutcome::RESTORE_OUTCOME_SAME;
const TAKEN: RestoreOutcome = RestoreOutcome::RESTORE_OUTCOME_TAKEN;
const EXPIRED: RestoreOutcome = RestoreOutcome::RESTORE_OUTCOME_EXPIRED;

/// The names of the cases a driver that declares `restore` runs, for the skips of one that does not.
const CASES: [&str; 10] = [
    "restore_keeps_the_item",
    "restore_counter_goes_on",
    "restore_touches_nothing_held",
    "restore_twice_is_same",
    "restore_compares_the_whole_item",
    "restore_of_an_expired_item",
    "restore_is_checked_whole_first",
    "restore_logs_a_logged_item",
    "restore_concurrent",
    "restore_races_a_write",
];

/// The cases of `Restore`, by what the driver declares. A driver that does not serve `Capabilities` is older than the call and does not
/// offer it.
pub(super) async fn cases(
    s: &Suite,
    caps: Option<&CapabilitiesResponse>,
    expect: bool,
) -> Vec<Case> {
    let offered = caps.is_some_and(|c| c.restore);
    let mut cases = vec![if expect {
        run_case("restore_declared", async move {
            ensure!(offered, "the driver must declare restore");
            Ok(())
        })
        .await
    } else {
        skip_case(
            "restore_declared",
            "the run does not hold the driver to Restore (no expectation given)",
        )
    }];
    if !offered {
        for name in CASES {
            cases.push(skip_case(
                name,
                "the driver does not declare Restore (capabilities.restore is false)",
            ));
        }
        // What a driver whose host did not turn the call on owes instead: it says no, and writes nothing.
        cases.push(run_case("no_restore_is_refused", boxed(|| s.no_restore_is_refused())).await);
        return cases;
    }
    let tail = caps.is_none_or(|c| c.tail_log);
    cases.push(
        run_case(
            "restore_keeps_the_item",
            boxed(|| s.restore_keeps_the_item()),
        )
        .await,
    );
    cases.push(if caps.is_none_or(|c| c.counter) {
        let keyed = caps.is_some_and(|c| c.counter_idempotent);
        run_case(
            "restore_counter_goes_on",
            boxed(|| s.restore_counter_goes_on(keyed)),
        )
        .await
    } else {
        skip_case(
            "restore_counter_goes_on",
            "the driver does not declare the counter (capabilities.counter is false)",
        )
    });
    cases.push(
        run_case(
            "restore_touches_nothing_held",
            boxed(|| s.restore_touches_nothing_held()),
        )
        .await,
    );
    cases.push(run_case("restore_twice_is_same", boxed(|| s.restore_twice_is_same())).await);
    cases.push(
        run_case(
            "restore_compares_the_whole_item",
            boxed(|| s.restore_compares_the_whole_item(tail)),
        )
        .await,
    );
    cases.push(
        run_case(
            "restore_of_an_expired_item",
            boxed(|| s.restore_of_an_expired_item(tail)),
        )
        .await,
    );
    cases.push(
        run_case(
            "restore_is_checked_whole_first",
            boxed(|| s.restore_is_checked_whole_first()),
        )
        .await,
    );
    if tail {
        cases.push(
            run_case(
                "restore_logs_a_logged_item",
                boxed(|| s.restore_logs_a_logged_item()),
            )
            .await,
        );
    } else {
        cases.push(skip_case(
            "restore_logs_a_logged_item",
            "the driver does not declare the change log (capabilities.tail_log is false)",
        ));
        // What a driver without the change log owes instead: it says no, and never drops the mark.
        cases.push(
            run_case(
                "restore_logged_is_refused",
                boxed(|| s.restore_logged_is_refused()),
            )
            .await,
        );
    }
    cases.push(run_case("restore_concurrent", boxed(|| s.restore_concurrent())).await);
    let counter = caps.is_none_or(|c| c.counter);
    cases.push(
        run_case(
            "restore_races_a_write",
            boxed(|| s.restore_races_a_write(counter)),
        )
        .await,
    );
    cases
}

/// An item of a `Restore`, not logged.
pub(super) fn stored(item: DriverItem) -> StoredItem {
    StoredItem {
        item: item.into(),
        ..StoredItem::default()
    }
}

/// What two items must agree in, as the engines keep them: the expiry in milliseconds, the index entries as a set.
pub(super) type Kept = (u64, Vec<u8>, Option<i64>, Vec<(String, Vec<u8>)>, i64);

pub(super) fn kept(i: &DriverItem) -> Kept {
    let mut entries: Vec<_> = i
        .indexes
        .iter()
        .map(|e| (e.name.clone(), e.value.clone()))
        .collect();
    entries.sort();
    entries.dedup();
    (
        i.version,
        i.value.clone(),
        i.expires_at.as_option().map(ts_to_ms),
        entries,
        i.counter,
    )
}

impl Suite {
    /// `Restore`: the outcomes, in order. One the contract does not name comes back as unspecified, which no case takes.
    pub(super) async fn restore(
        &self,
        items: Vec<StoredItem>,
    ) -> Result<Vec<RestoreOutcome>, ConnectError> {
        let r = self
            .rpc()
            .restore(RestoreRequest {
                items,
                ..RestoreRequest::default()
            })
            .await?
            .into_owned();
        Ok(r.outcomes
            .iter()
            .map(|o| o.as_known().unwrap_or_default())
            .collect())
    }

    async fn restores(
        &self,
        what: &str,
        items: Vec<StoredItem>,
        want: &[RestoreOutcome],
    ) -> anyhow::Result<()> {
        let got = self.restore(items).await.with_context(|| what.to_owned())?;
        ensure!(
            got == want,
            "{what}: the outcomes are {got:?}, want {want:?}"
        );
        Ok(())
    }

    /// An item of this run with every field a `Restore` carries, the counter apart.
    fn full(&self, name: &str, version: u64) -> DriverItem {
        DriverItem {
            key: self.key("restore", name),
            version,
            value: (0..=255u8).collect(),
            expires_at: ms_to_ts((now_ms() / 1000 + 3600) * 1000 + 123).into(),
            indexes: vec![index("owner", b"\x00\xff"), index("owner", b"b")],
            ..DriverItem::default()
        }
    }

    /// The driver holds exactly `want` at its key.
    async fn holds(&self, what: &str, want: &DriverItem) -> anyhow::Result<()> {
        let got = self
            .get(&want.key, true)
            .await
            .with_context(|| what.to_owned())?;
        ensure!(
            kept(&got) == kept(want),
            "{what}: the item is at version {} with a value of {} bytes, {} index entries and the counter {}, want {}, {}, {} and {}",
            got.version,
            got.value.len(),
            got.indexes.len(),
            got.counter,
            want.version,
            want.value.len(),
            want.indexes.len(),
            want.counter
        );
        Ok(())
    }

    /// The call is `unimplemented` while the host has not turned it on, and writes nothing. The reason is not held: a driver from
    /// before the call answers with none.
    async fn no_restore_is_refused(&self) -> anyhow::Result<()> {
        let item = self.full("off", 7);
        match self.restore(vec![stored(item.clone())]).await {
            Err(e) => ensure!(
                e.code == ErrorCode::Unimplemented,
                "Restore answered {:?}, want unimplemented",
                e.code
            ),
            Ok(_) => bail!("a driver that does not declare Restore served it"),
        }
        ensure!(
            is_absent(self.get(&item.key, true).await),
            "a refused Restore wrote its item"
        );
        Ok(())
    }

    /// The item is there with the version, the value, the expiry, and the index entries it had; the next change adds one to the version,
    /// at the highest version the port takes too.
    async fn restore_keeps_the_item(&self) -> anyhow::Result<()> {
        let mut item = self.full("a", 7);
        let empty = DriverItem {
            key: self.key("restore", "empty"),
            version: 1,
            ..DriverItem::default()
        };
        let top = DriverItem {
            key: self.key("restore", "top"),
            version: MAX_RESTORE_VERSION,
            ..DriverItem::default()
        };
        self.restores(
            "a restore of three new items",
            [&item, &empty, &top].map(|i| stored(i.clone())).to_vec(),
            &[RESTORED; 3],
        )
        .await?;
        for i in [&item, &empty, &top] {
            self.holds("after the restore", i).await?;
        }
        for value in [&b"\x00\xff"[..], b"b"] {
            let (found, _) = self
                .query(
                    &self.key("restore", ""),
                    Some(("owner", value)),
                    0,
                    Vec::new(),
                )
                .await?;
            ensure!(
                found.iter().map(|i| &i.key).eq([&item.key]),
                "a query by an index entry of the restored item gives {} items, want it alone",
                found.len()
            );
        }
        for (key, was) in [(&item.key, 7), (&top.key, MAX_RESTORE_VERSION)] {
            let wrote = self
                .transact(vec![at_version(key, was)], vec![put(key, b"next")], vec![])
                .await
                .context("a put at the restored version")?;
            ensure!(
                wrote.first().map(|i| i.version) == Some(was + 1),
                "the change after a restore at version {was} gave {:?}, want one more",
                wrote.first().map(|i| i.version)
            );
        }
        // The archive's item no longer is what the driver holds, and the restore does not bring it back.
        item.value = b"other".to_vec();
        self.restores(
            "a restore under a newer item",
            vec![stored(item.clone())],
            &[TAKEN],
        )
        .await?;
        ensure!(
            self.get(&item.key, true).await?.version == 8,
            "a restore lowered a version"
        );
        Ok(())
    }

    /// The counter comes with the item and goes on from there, and the idempotency keys do not come: a repeat adds again.
    async fn restore_counter_goes_on(&self, keyed: bool) -> anyhow::Result<()> {
        let k = self.key("restore", "counter");
        self.restores(
            "a restore of a counter",
            vec![stored(DriverItem {
                key: k.clone(),
                version: 5,
                counter: 41,
                ..DriverItem::default()
            })],
            &[RESTORED],
        )
        .await?;
        let r = self.add(&k, 2, 42, None).await;
        expect_refusal(r, ErrorCode::ResourceExhausted, "ceiling", None)
            .context("an add past the ceiling after the restore")?;
        let got = self.add(&k, 1, 42, None).await?;
        ensure!(
            got == (42, 6),
            "an add after the restore answered counter {} at version {}, want 42 at 6",
            got.0,
            got.1
        );
        if !keyed {
            return Ok(());
        }
        // An item that an add with a key made, taken away and restored.
        let k = self.key("restore", "keyed");
        let first = self.add_keyed(&k, 3, i64::MAX, "one").await?;
        let item = self.get(&k, true).await?;
        self.transact(vec![], vec![], vec![del(&k)]).await?;
        self.restores(
            "a restore of a keyed counter",
            vec![stored(item)],
            &[RESTORED],
        )
        .await?;
        let again = self.add_keyed(&k, 3, i64::MAX, "one").await?;
        ensure!(
            !again.replayed && again.counter == 6 && again.version == first.version + 1,
            "a repeated add after the restore answered counter {} (replayed: {}), want 6: a restore brings no idempotency keys",
            again.counter,
            again.replayed
        );
        Ok(())
    }

    /// A key the driver holds is never written: not a live item, and not one past its expiry that no sweep has freed.
    async fn restore_touches_nothing_held(&self) -> anyhow::Result<()> {
        let k = self.key("restore", "live");
        for _ in 0..2 {
            self.transact(vec![], vec![put(&k, b"held")], vec![])
                .await?;
        }
        let held = self.get(&k, true).await?;
        for version in [1, 2, 9] {
            let item = DriverItem {
                key: k.clone(),
                ..self.full("live", version)
            };
            self.restores("a restore over a live item", vec![stored(item)], &[TAKEN])
                .await?;
            self.holds("a restore over a live item", &held).await?;
            // Nor do the refused item's index entries: an engine may keep them apart from the item.
            for value in [&b"\x00\xff"[..], b"b"] {
                let (found, _) = self
                    .query(&k, Some(("owner", value)), 0, Vec::new())
                    .await?;
                ensure!(
                    found.is_empty(),
                    "a refused restore left an index entry: a query by it finds the held item"
                );
            }
        }
        // Every run must answer TAKEN. An engine may free an expired item at any moment (a sweeper, a native time to live), and the key
        // is free then, so each run has a witness that expires with its item: a put over the witness after the restore goes on from its
        // version 2 while the engine still holds it, and starts at 1 once it is freed. A sweeper frees both or neither. An engine that
        // frees item by item could free the one and not yet the other in the moment between the two writes; that fails this case, and
        // it is rare enough to run again.
        let mut taken = 0;
        for run in 0..SWEPT_RUNS {
            let k = self.key("restore", &format!("expired-{run}"));
            let witness = self.key("restore", &format!("witness-{run}"));
            let end = soon();
            let expiring = |key: &[u8]| Put {
                expires_at: ms_to_ts(end).into(),
                ..put(key, b"held")
            };
            self.transact(
                vec![],
                vec![put(&k, b"held"), put(&witness, b"held")],
                vec![],
            )
            .await?;
            self.transact(vec![], vec![expiring(&k), expiring(&witness)], vec![])
                .await?;
            wait_past(end).await;
            let item = DriverItem {
                key: k.clone(),
                version: 1,
                value: b"old".to_vec(),
                ..DriverItem::default()
            };
            let got = self.restore(vec![stored(item)]).await?;
            if got == [TAKEN] {
                taken += 1;
                ensure!(
                    is_absent(self.get(&k, true).await),
                    "a restore over an expired item was TAKEN and made the key readable"
                );
                // The clean-up at the end finds what a query shows, which an expired item is not.
                self.transact(vec![], vec![], vec![del(&k), del(&witness)])
                    .await?;
                continue;
            }
            ensure!(
                got == [RESTORED],
                "a restore over an expired item answered {got:?}, want TAKEN"
            );
            let wrote = self
                .transact(vec![], vec![put(&witness, b"next")], vec![])
                .await?;
            ensure!(
                wrote.first().map(|i| i.version) == Some(1),
                "run {run}: a restore wrote over an expired item that the driver still held, and so lowers a version"
            );
        }
        ensure!(
            taken > 0,
            "the engine freed the expired item before the restore on each of {SWEPT_RUNS} runs"
        );
        Ok(())
    }

    /// A restore at once with a create, and with an `Add` of the counter, at the same address: one of the two makes the item, and its
    /// version is that one's.
    async fn restore_races_a_write(&self, counter: bool) -> anyhow::Result<()> {
        const ROUNDS: usize = 40;
        for round in 0..ROUNDS {
            let k = self.key("restore", &format!("against-create-{round}"));
            let restore = self.restore(vec![stored(DriverItem {
                key: k.clone(),
                version: 7,
                value: b"restored".to_vec(),
                ..DriverItem::default()
            })]);
            let create = self.transact(vec![absent(&k)], vec![put(&k, b"made")], vec![]);
            // Each begins first in every other round.
            let (restored, created) = if round % 2 == 0 {
                futures::future::join(restore, create).await
            } else {
                let (created, restored) = futures::future::join(create, restore).await;
                (restored, created)
            };
            let restored = restored.context("a restore beside a create")?;
            let created = match created {
                Ok(_) => true,
                Err(e) if e.code == ErrorCode::Aborted => false,
                Err(e) => return Err(e).context("a create beside a restore"),
            };
            let (version, value): (u64, &[u8]) = match (restored.as_slice(), created) {
                ([RESTORED], false) => (7, b"restored"),
                ([TAKEN], true) => (1, b"made"),
                _ => bail!(
                    "round {round}: a restore answered {restored:?} and the create beside it succeeded: {created}; want one winner"
                ),
            };
            let got = self.get(&k, true).await?;
            ensure!(
                got.version == version && got.value == value,
                "round {round}: the item is at version {}, the winner wrote version {version}",
                got.version
            );
        }
        if !counter {
            return Ok(());
        }
        for round in 0..ROUNDS {
            let k = self.key("restore", &format!("against-add-{round}"));
            let restore = self.restore(vec![stored(DriverItem {
                key: k.clone(),
                version: 7,
                counter: 40,
                ..DriverItem::default()
            })]);
            let add = self.add(&k, 1, i64::MAX, None);
            let (restored, added) = if round % 2 == 0 {
                futures::future::join(restore, add).await
            } else {
                let (added, restored) = futures::future::join(add, restore).await;
                (restored, added)
            };
            let restored = restored.context("a restore beside an add")?;
            let added = added.context("an add beside a restore")?;
            // The add goes on from the restored item, or it made the item and the restore left it.
            let want = match restored.as_slice() {
                [RESTORED] => (41, 8),
                [TAKEN] => (1, 1),
                _ => bail!("round {round}: a restore beside an add answered {restored:?}"),
            };
            let got = self.get(&k, true).await?;
            ensure!(
                added == want && (got.counter, got.version) == want,
                "round {round}: the restore answered {restored:?}, the add counter {} at version {}, the item holds {} at {}, want {} at {}",
                added.0,
                added.1,
                got.counter,
                got.version,
                want.0,
                want.1
            );
        }
        Ok(())
    }

    /// A restore that broke is started again from the beginning: what was written answers `SAME`, the rest is written. Items are the same
    /// as the engines keep them, whatever order and repeats their index entries came in.
    async fn restore_twice_is_same(&self) -> anyhow::Result<()> {
        let items: Vec<StoredItem> = (0..MAX_RESTORE)
            .map(|i| {
                let version = u64::try_from(i).unwrap_or(0) + 1;
                stored(self.full(&format!("twice-{i:03}"), version))
            })
            .collect();
        let half = MAX_RESTORE / 2;
        self.restores(
            "half a restore",
            items[..half].to_vec(),
            &vec![RESTORED; half],
        )
        .await?;
        let want: Vec<_> = (0..MAX_RESTORE)
            .map(|i| if i < half { SAME } else { RESTORED })
            .collect();
        self.restores("the whole restore after half of it", items.clone(), &want)
            .await?;
        self.restores(
            "the same restore again",
            items.clone(),
            &vec![SAME; MAX_RESTORE],
        )
        .await?;
        let mut other = items[3].clone();
        let item = other.item.get_or_insert_default();
        self.holds("after three restores", item).await?;
        // The same item to every engine: the entries in another order with a repeat, the expiry with a part of a millisecond.
        item.indexes.reverse();
        item.indexes.push(index("owner", b"b"));
        if let Some(t) = item.expires_at.as_option_mut() {
            t.nanos += 999_999;
        }
        self.restores("the same item in another form", vec![other], &[SAME])
            .await?;
        // An item that an ordinary put wrote is the same too, when it is.
        let k = self.key("restore", "twice-put");
        self.transact(vec![absent(&k)], vec![put(&k, b"v")], vec![])
            .await?;
        let item = self.get(&k, true).await?;
        self.restores("a restore of what a put wrote", vec![stored(item)], &[SAME])
            .await
    }

    /// Any one difference is `TAKEN`, and what is held stays.
    async fn restore_compares_the_whole_item(&self, tail: bool) -> anyhow::Result<()> {
        let held = DriverItem {
            counter: 3,
            ..self.full("compare", 7)
        };
        self.restores("the first restore", vec![stored(held.clone())], &[RESTORED])
            .await?;
        type Change = fn(&mut DriverItem);
        let changes: [(&str, Change); 10] = [
            ("a lower version", |i| i.version = 6),
            ("a higher version", |i| i.version = 8),
            ("another value", |i| i.value[0] = 1),
            ("an empty value", |i| i.value.clear()),
            ("another expiry", |i| {
                if let Some(t) = i.expires_at.as_option_mut() {
                    t.nanos += 1_000_000;
                }
            }),
            ("no expiry", |i| i.expires_at = None.into()),
            ("one index entry less", |i| {
                i.indexes.pop();
            }),
            ("one index entry more", |i| {
                i.indexes.push(index("owner", b"c"));
            }),
            ("another index entry", |i| {
                i.indexes[1].value = b"c".to_vec()
            }),
            ("another counter", |i| i.counter = 4),
        ];
        for (what, change) in changes {
            let mut item = held.clone();
            change(&mut item);
            self.restores(what, vec![stored(item)], &[TAKEN]).await?;
            self.holds(what, &held).await?;
        }
        if tail {
            let logged = StoredItem {
                logged: true,
                ..stored(held.clone())
            };
            self.restores("the same item, logged", vec![logged], &[TAKEN])
                .await?;
        }
        self.restores("the item itself", vec![stored(held)], &[SAME])
            .await
    }

    /// An item whose expiry has passed is not written, and leaves nothing: no row in the log, and a create starts at version 1.
    async fn restore_of_an_expired_item(&self, tail: bool) -> anyhow::Result<()> {
        let gone = DriverItem {
            expires_at: ms_to_ts(now_ms() - 10_000).into(),
            ..self.full("expired", 7)
        };
        let live = self.full("beside-expired", 7);
        let mut log = if tail {
            Some(self.open_tail(0, 0).await?)
        } else {
            None
        };
        self.restores(
            "an expired item and a live one",
            vec![
                StoredItem {
                    logged: tail,
                    ..stored(gone.clone())
                },
                stored(live.clone()),
            ],
            &[EXPIRED, RESTORED],
        )
        .await?;
        self.holds("beside an expired item", &live).await?;
        if let Some(log) = &mut log {
            ensure!(
                matches!(log.tick(&gone.key, SILENT).await, Tick::Silent),
                "a restore of an expired item left a row in the change log"
            );
        }
        let wrote = self
            .transact(vec![absent(&gone.key)], vec![put(&gone.key, b"v")], vec![])
            .await?;
        ensure!(
            wrote.first().map(|i| i.version) == Some(1),
            "a restore of an expired item wrote it: the create after it is not at version 1"
        );
        Ok(())
    }

    /// A bad item refuses the request with nothing written, not even the good item before it.
    async fn restore_is_checked_whole_first(&self) -> anyhow::Result<()> {
        let good = DriverItem {
            key: self.key("restore", "good"),
            version: 1,
            ..DriverItem::default()
        };
        let bad = |f: fn(&mut DriverItem)| {
            let mut item = DriverItem {
                key: self.key("restore", "bad"),
                version: 1,
                ..DriverItem::default()
            };
            f(&mut item);
            vec![stored(good.clone()), stored(item)]
        };
        let many = (0..=MAX_RESTORE)
            .map(|i| {
                stored(DriverItem {
                    key: self.key("restore", &format!("many-{i}")),
                    version: 1,
                    ..DriverItem::default()
                })
            })
            .collect();
        for (items, reason, path) in [
            (bad(|i| i.key.clear()), "address", "items[1].item.key"),
            (bad(|i| i.key.push(b' ')), "address", "items[1].item.key"),
            (bad(|i| i.version = 0), "version", "items[1].item.version"),
            (
                bad(|i| i.version = MAX_RESTORE_VERSION + 1),
                "version",
                "items[1].item.version",
            ),
            (bad(|i| i.counter = -1), "counter", "items[1].item.counter"),
            (
                bad(|i| i.indexes = vec![index("", b"v")]),
                "index",
                "items[1].item.indexes[0].name",
            ),
            (
                vec![stored(good.clone()), stored(good.clone())],
                "batch",
                "items[1].item.key",
            ),
            (many, "batch", "items"),
        ] {
            let r = self.restore(items).await;
            expect_refusal(r, ErrorCode::InvalidArgument, reason, Some(path))?;
        }
        let r = self
            .restore(vec![stored(good.clone()), StoredItem::default()])
            .await;
        expect_refusal(
            r,
            ErrorCode::InvalidArgument,
            "address",
            Some("items[1].item.key"),
        )?;
        ensure!(
            is_absent(self.get(&good.key, true).await)
                && is_absent(self.get(&self.key("restore", "many-0"), true).await),
            "a refused Restore wrote its good items"
        );
        ensure!(
            self.restore(vec![]).await?.is_empty(),
            "an empty Restore answers outcomes"
        );
        Ok(())
    }

    /// A logged item comes with a put row at its version, written with it, and its removal after its expiry leaves a delete row, though the
    /// removal does not ask for one. A restore that writes nothing leaves none, and neither does an item that is not logged.
    async fn restore_logs_a_logged_item(&self) -> anyhow::Result<()> {
        // Both restores must come before the expiry: `soon` alone can be milliseconds away.
        let end = soon() + 2_000;
        let expires = ms_to_ts(end);
        let (a, b) = (
            DriverItem {
                expires_at: expires.clone().into(),
                ..self.full("log-a", 7)
            },
            DriverItem {
                expires_at: expires.into(),
                ..self.full("log-b", 7)
            },
        );
        let request = vec![
            StoredItem {
                logged: true,
                ..stored(a.clone())
            },
            stored(b.clone()),
        ];
        let mine = self.key("restore", "log-");
        let mut tail = self.open_tail(0, 0).await?;
        self.restores("a logged item", request.clone(), &[RESTORED, RESTORED])
            .await?;
        self.restores("a logged item again", request, &[SAME, SAME])
            .await?;
        let row = tail.row(&mine, ARRIVES).await?;
        ensure!(
            row.key == a.key && !row.deleted && row.version == 7,
            "the row of a restored item is not a put at its version"
        );
        wait_past(end).await;
        self.transact(vec![], vec![], vec![del(&a.key), del(&b.key)])
            .await?;
        let row = tail.row(&mine, ARRIVES).await?;
        ensure!(
            row.key == a.key && row.deleted && row.version == 7,
            "the removal of a restored item after its expiry is not a delete row at its version (a second row for the restore?)"
        );
        ensure!(
            matches!(tail.tick(&mine, SILENT).await, Tick::Silent),
            "a restored item that is not logged left a row"
        );
        Ok(())
    }

    /// A driver that keeps no change log refuses a logged item, and writes nothing of the request.
    async fn restore_logged_is_refused(&self) -> anyhow::Result<()> {
        let good = self.full("nolog-a", 7);
        let logged = StoredItem {
            logged: true,
            ..stored(self.full("nolog-b", 7))
        };
        let r = self.restore(vec![stored(good.clone()), logged]).await;
        expect_refusal(r, ErrorCode::Unimplemented, "log", Some("items[1].logged"))?;
        ensure!(
            is_absent(self.get(&good.key, true).await),
            "a refused Restore wrote its good item"
        );
        Ok(())
    }

    /// The same request from several callers at once: each item is written by one of them, and is the same to the others.
    async fn restore_concurrent(&self) -> anyhow::Result<()> {
        const CALLERS: usize = 6;
        const ITEMS: usize = 5;
        let items: Vec<StoredItem> = (0..ITEMS)
            .map(|i| stored(self.full(&format!("race-{i}"), 7)))
            .collect();
        let calls = (0..CALLERS).map(|_| self.restore(items.clone()));
        let answers: Vec<_> = futures::future::try_join_all(calls).await?;
        for i in 0..ITEMS {
            let made = answers
                .iter()
                .filter(|a| a.get(i) == Some(&RESTORED))
                .count();
            let same = answers.iter().filter(|a| a.get(i) == Some(&SAME)).count();
            ensure!(
                made == 1 && same == CALLERS - 1,
                "of {CALLERS} equal restores {made} wrote item {i} and {same} found it the same, want 1 and {}",
                CALLERS - 1
            );
        }
        for i in &items {
            if let Some(item) = i.item.as_option() {
                self.holds("after the race", item).await?;
            }
        }
        Ok(())
    }
}
