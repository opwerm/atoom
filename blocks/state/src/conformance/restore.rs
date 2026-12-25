//! The cases of the kit for `Restore` (docs/state-block.md, "Restore"): items written back at the versions they had, each only where the
//! store holds none.
//!
//! A store driver serves `Restore` only when its host turned it on. Over a driver that does not, the cases that need it are left out, and
//! those of the refusals run: a kit run over the block's usual binding, which has it off, stays green.

use std::time::{Duration, SystemTime};

use anyhow::{Context, ensure};
use atoom_socket::{Client, Transport};
use atoom_store::atoom::store::v1alpha1::{
    CapabilitiesRequest, ItemGetRequest, ItemServiceClient, QueryRequest,
};
use buffa::Message;
use connectrpc::ConnectError;
use connectrpc::error::ErrorCode;

use super::cases::{
    ALICE, Host, LEASE_HOLD, READER, REFUSED_VALUE, Setup, TUNER, WATCHER, addr, get, op, refused,
    write,
};
use super::list_watch::{id_of, kind_of, list, listing, rig, watch_in};
use super::{Case, run_case};
use crate::atoom::common::v1alpha1::IndexEntry;
use crate::atoom::state::v1alpha1::{
    ChangeType, CountRequest, Item, ListRequest, Operation, RestoreOutcome, RestoreRequest,
    StateServiceClient, Verb as WireVerb,
};
use crate::hooks::{self, Verb};
use crate::service::{BATCH_MAX, from_timestamp, to_timestamp};

/// The tenant of these cases, and the authorization that the kit's rules want for a write to it.
const ACME: &str = "acme";
const AUTH: &str = "tenant:acme";

const HOUR: Duration = Duration::from_secs(3600);

use RestoreOutcome::{
    RESTORE_OUTCOME_EXPIRED as EXPIRED, RESTORE_OUTCOME_RESTORED as RESTORED,
    RESTORE_OUTCOME_SAME as SAME, RESTORE_OUTCOME_TAKEN as TAKEN,
};

/// Whether the store driver serves `Restore`. One that does not serve `Capabilities` does not.
pub(super) async fn served(store: &Client) -> bool {
    ItemServiceClient::new(store.transport(), store.config())
        .capabilities(CapabilitiesRequest::default())
        .await
        .is_ok_and(|c| c.into_owned().restore)
}

/// Runs the cases of `Restore` against a store driver reached through `store`.
pub(super) async fn suite(store: &Client) -> Vec<Case> {
    let mut cases = vec![
        run_case("restore_is_checked_whole", Box::pin(checked_whole(store))).await,
        run_case("restore_deny_by_default", Box::pin(denied(store))).await,
        run_case(
            "restore_needs_a_store_that_serves_it",
            Box::pin(unsupported(store)),
        )
        .await,
    ];
    if served(store).await {
        cases.extend([
            run_case(
                "restore_keeps_the_version",
                Box::pin(keeps_the_version(store)),
            )
            .await,
            run_case(
                "restore_touches_nothing_held",
                Box::pin(touches_nothing_held(store)),
            )
            .await,
            run_case("restore_takes_the_expiry", Box::pin(expiries(store))).await,
            run_case("restore_of_a_counter", Box::pin(counters(store))).await,
            run_case("restore_of_a_lease", Box::pin(leases(store))).await,
            run_case(
                "restore_of_a_lease_twice_at_once",
                Box::pin(lease_twice_at_once(store)),
            )
            .await,
            run_case(
                "restore_moves_a_released_lease",
                Box::pin(moves_a_released_lease(store)),
            )
            .await,
            run_case(
                "restore_too_large_for_the_store",
                Box::pin(too_large(store)),
            )
            .await,
            run_case("restore_of_own_ids", Box::pin(own_ids(store))).await,
            run_case("restore_is_watched", Box::pin(watched(store))).await,
            run_case("restore_moves_a_tenant", Box::pin(moves_a_tenant(store))).await,
        ]);
    }
    cases
}

/// An item to restore, with no expiry, no counter and no index entry.
pub(super) fn item(tenant: &str, kind: &str, id: &str, version: u64, value: &[u8]) -> Item {
    Item {
        address: addr(tenant, kind, id).into(),
        version,
        value: value.to_vec(),
        ..Item::default()
    }
}

fn until(mut i: Item, expires: SystemTime) -> Item {
    i.expires_at = to_timestamp(expires).into();
    i
}

fn indexed(mut i: Item, name: &str, value: &[u8]) -> Item {
    i.indexes.push(IndexEntry {
        name: name.into(),
        value: value.to_vec(),
        ..IndexEntry::default()
    });
    i
}

fn counting(mut i: Item, counter: i64) -> Item {
    i.counter = counter;
    i
}

pub(super) async fn restore(
    c: &StateServiceClient<Transport>,
    items: Vec<Item>,
    authorization: &str,
) -> Result<Vec<RestoreOutcome>, ConnectError> {
    let r = c
        .restore(RestoreRequest {
            items,
            authorization: authorization.as_bytes().to_vec(),
            ..RestoreRequest::default()
        })
        .await?
        .into_owned();
    Ok(r.outcomes
        .iter()
        .map(|o| {
            o.as_known()
                .unwrap_or(RestoreOutcome::RESTORE_OUTCOME_UNSPECIFIED)
        })
        .collect())
}

/// The restore of these items has these outcomes.
async fn gives(
    c: &StateServiceClient<Transport>,
    items: Vec<Item>,
    want: &[RestoreOutcome],
) -> anyhow::Result<()> {
    let got = restore(c, items, AUTH).await?;
    ensure!(got == want, "{got:?}, want {want:?}");
    Ok(())
}

/// The item at the address, which must be there.
async fn read(
    c: &StateServiceClient<Transport>,
    tenant: &str,
    kind: &str,
    id: &str,
) -> anyhow::Result<Item> {
    get(c, addr(tenant, kind, id))
        .await
        .with_context(|| format!("the read of {kind} {id}"))?
        .item
        .into_option()
        .context("no item")
}

async fn absent(
    c: &StateServiceClient<Transport>,
    tenant: &str,
    kind: &str,
    id: &str,
) -> anyhow::Result<()> {
    refused(
        get(c, addr(tenant, kind, id)).await,
        ErrorCode::NotFound,
        "absent",
        "address",
    )
    .with_context(|| format!("{kind} {id}"))
}

/// The form of a seal envelope; the block never opens it.
fn envelope() -> Vec<u8> {
    let mut e = vec![0u8; 34];
    e[0] = 1;
    e[1] = 1;
    e
}

/// Items of three kinds come back at their versions, with their values and index entries, and the next change of one adds one to its
/// version. The same request again says SAME for what is still there, and TAKEN for what has changed.
async fn keeps_the_version(store: &Client) -> anyhow::Result<()> {
    let h = Host::start(store).await?;
    let w = h.writer();
    let items = || {
        vec![
            indexed(item(ACME, "note", "a", 7, b"seven"), "by-owner", b"ann"),
            item(ACME, "vault", "v", 2, &envelope()),
            item("", "setting", "s", 1, b"one"),
            item(ACME, "wrap", "w", 1 << 40, b""),
        ]
    };
    gives(&w, items(), &[RESTORED; 4]).await?;
    gives(&w, items(), &[SAME; 4]).await.context("again")?;
    let a = read(&w, ACME, "note", "a").await?;
    ensure!(
        a.version == 7 && a.value == b"seven" && a.expires_at.as_option().is_none(),
        "the item: version {}",
        a.version
    );
    ensure!(
        read(&w, ACME, "vault", "v").await?.value == envelope(),
        "the sealed value"
    );
    ensure!(
        read(&w, ACME, "wrap", "w").await?.version == 1 << 40,
        "a high version"
    );
    let found = list(
        &w,
        ListRequest {
            index: "by-owner".into(),
            index_value: b"ann".to_vec(),
            ..listing("note", ACME)
        },
    )
    .await?;
    ensure!(found.items == [a], "the listing by the index");
    let r = write(
        &w,
        vec![op(WireVerb::UPDATE, addr(ACME, "note", "a"), b"eight", 7)],
        AUTH,
    )
    .await?;
    ensure!(
        r.items.first().is_some_and(|i| i.version == 8),
        "the next version"
    );
    gives(&w, items(), &[TAKEN, SAME, SAME, SAME])
        .await
        .context("after a change")?;
    ensure!(
        read(&w, ACME, "note", "a").await?.value == b"eight",
        "the changed item was touched"
    );
    Ok(())
}

/// An item that is there is left as it is, whatever version the request names, and the other items of the request are written.
async fn touches_nothing_held(store: &Client) -> anyhow::Result<()> {
    let h = Host::start(store).await?;
    let w = h.writer();
    write(
        &w,
        vec![op(WireVerb::CREATE, addr(ACME, "note", "live"), b"now", 0)],
        AUTH,
    )
    .await?;
    for version in [1, 9] {
        let free = format!("free-{version}");
        gives(
            &w,
            vec![
                item(ACME, "note", "live", version, b"then"),
                item(ACME, "note", &free, version, b"then"),
            ],
            &[TAKEN, RESTORED],
        )
        .await?;
        let live = read(&w, ACME, "note", "live").await?;
        ensure!(
            live.version == 1 && live.value == b"now",
            "the live item was touched: version {}",
            live.version
        );
    }
    // The same version and value with another expiry is another item.
    gives(
        &w,
        vec![until(
            item(ACME, "note", "live", 1, b"now"),
            SystemTime::now() + HOUR,
        )],
        &[TAKEN],
    )
    .await
}

/// The expiry is taken as it is, also past the kind's longest TTL. An item whose expiry has passed is not written, and an item of a temp
/// store without one is refused.
async fn expiries(store: &Client) -> anyhow::Result<()> {
    let h = Host::start(store).await?;
    let w = h.writer();
    let late = SystemTime::now() + 24 * HOUR;
    let items = || {
        vec![
            until(item(ACME, "ticket", "late", 3, b"t"), late),
            until(
                item(ACME, "ticket", "over", 3, b"t"),
                SystemTime::now() - HOUR,
            ),
        ]
    };
    gives(&w, items(), &[RESTORED, EXPIRED]).await?;
    gives(&w, items(), &[SAME, EXPIRED])
        .await
        .context("again")?;
    let t = read(&w, ACME, "ticket", "late").await?;
    // An engine may keep a coarser time than the wire gives.
    let kept = t
        .expires_at
        .as_option()
        .and_then(from_timestamp)
        .context("no expiry")?;
    let off = match kept.duration_since(late) {
        Ok(d) => d,
        Err(e) => e.duration(),
    };
    ensure!(
        t.version == 3 && off <= Duration::from_secs(1),
        "version {}, the expiry is {off:?} off",
        t.version
    );
    absent(&w, ACME, "ticket", "over").await?;
    refused(
        restore(&w, vec![item(ACME, "ticket", "never", 3, b"t")], AUTH).await,
        ErrorCode::InvalidArgument,
        "ttl",
        "items[0].expires_at",
    )
    .context("a temp item with no expiry")
}

/// A counter comes back with its counter, and counting goes on from there; a counter kind takes no value and no negative counter.
async fn counters(store: &Client) -> anyhow::Result<()> {
    let h = Host::start(store).await?;
    let w = h.writer();
    let soon = SystemTime::now() + HOUR;
    let hits = || until(counting(item(ACME, "hits", "h", 12, b""), 41), soon);
    gives(&w, vec![hits()], &[RESTORED]).await?;
    gives(&w, vec![hits()], &[SAME]).await.context("again")?;
    // A counter that is kept in the durable store, with no expiry.
    gives(
        &w,
        vec![counting(item("", "total", "t", 3, b""), 3)],
        &[RESTORED],
    )
    .await?;
    let r = w
        .count(CountRequest {
            address: addr(ACME, "hits", "h").into(),
            delta: 1,
            ceiling: 42,
            authorization: AUTH.as_bytes().to_vec(),
            ..CountRequest::default()
        })
        .await?
        .into_owned();
    ensure!(
        r.counter == 42 && r.version == 13,
        "the count went on to {} at version {}",
        r.counter,
        r.version
    );
    for (bad, reason, path) in [
        (counting(hits(), -1), "counter", "items[0].counter"),
        (
            Item {
                value: b"v".to_vec(),
                ..hits()
            },
            "schema",
            "items[0].value",
        ),
        (
            counting(item(ACME, "note", "n", 1, b"v"), 1),
            "counter",
            "items[0].counter",
        ),
    ] {
        refused(
            restore(&w, vec![bad], AUTH).await,
            ErrorCode::InvalidArgument,
            reason,
            path,
        )?;
    }
    Ok(())
}

/// A lease comes back ended, whatever its value and its expiry were: nobody holds it, its version is kept for a whole `lease_hold` from
/// the restore, and the next holder gets a higher token.
async fn leases(store: &Client) -> anyhow::Result<()> {
    let h = Host::start(store).await?;
    let w = h.writer();
    let now = SystemTime::now();
    let items = || {
        vec![
            until(item("", "lease", "held", 41, b"holder"), now + HOUR),
            until(item("", "lease", "over", 5, b""), now - HOUR),
            item("", "lease", "bare", 1, b""),
        ]
    };
    gives(&w, items(), &[RESTORED; 3]).await?;
    for id in ["held", "over", "bare"] {
        absent(&w, "", "lease", id).await?;
    }
    ensure!(
        list(&w, listing("lease", "")).await?.items.is_empty(),
        "a lease is listed after its restore"
    );
    // Later the restore writes another end, and it is still the same lease.
    h.advance(Duration::from_secs(10));
    gives(&w, items(), &[SAME; 3]).await.context("again")?;
    let raw = ItemServiceClient::new(h.store.transport(), h.store.config())
        .get(ItemGetRequest {
            key: format!("{}/-/lease/over", h.scope).into_bytes(),
            linearizable: true,
            ..ItemGetRequest::default()
        })
        .await
        .context("the driver has no lease item")?
        .into_owned();
    let kept = raw
        .item
        .as_option()
        .and_then(|i| i.expires_at.as_option())
        .and_then(from_timestamp)
        .context("the kept lease has no expiry")?;
    ensure!(
        // An engine may keep whole seconds.
        kept + Duration::from_secs(1) >= now + LEASE_HOLD,
        "the version is kept for less than lease_hold"
    );
    for (id, token) in [("held", 42), ("over", 6), ("bare", 2)] {
        let r = write(
            &w,
            vec![op(WireVerb::CREATE, addr("", "lease", id), b"next", 0)],
            "",
        )
        .await
        .with_context(|| format!("the next holder of {id}"))?;
        ensure!(
            r.items.first().is_some_and(|i| i.version == token),
            "the token of {id}: {:?}, want {token}",
            r.items.first().map(|i| i.version)
        );
    }
    gives(&w, items(), &[TAKEN; 3])
        .await
        .context("over a lease that is held")?;
    ensure!(
        read(&w, "", "lease", "held").await?.value == b"next",
        "the lease of the next holder was touched"
    );
    Ok(())
}

/// A client that repeats a restore while its first call still runs: the call that the store answers last is the one that began first,
/// and it says SAME, though the lease it finds ended after it began.
async fn lease_twice_at_once(store: &Client) -> anyhow::Result<()> {
    let (binding, rig) = rig(store);
    let h = Host::start_with(
        store,
        Setup {
            binding: Some(binding),
            ..Setup::default()
        },
    )
    .await?;
    let w = h.writer();
    let items = || vec![item("", "lease", "twice", 9, b"")];
    let (arrived, go) = rig.park_restore();
    let first = restore(&w, items(), AUTH);
    let second = async {
        arrived.notified().await;
        h.advance(Duration::from_secs(1));
        let r = restore(&w, items(), AUTH).await;
        go.notify_one();
        r
    };
    let (first, second) = futures::future::join(first, second).await;
    let (first, second) = (first?, second?);
    ensure!(
        first == [SAME] && second == [RESTORED],
        "the first call {first:?}, the second {second:?}, want SAME and RESTORED"
    );
    Ok(())
}

/// A move keeps fencing tokens growing when it reads lease items at the store port: a released lease is not in `List`, the port still
/// has it, and a restore of what the port shows, with an empty value, gives the next holder a higher token.
async fn moves_a_released_lease(store: &Client) -> anyhow::Result<()> {
    let from = Host::start(store).await?;
    let to = Host::start(store).await?;
    let (f, t) = (from.writer(), to.writer());
    let lease = || addr("", "lease", "moved");
    let mut token = 0;
    for _ in 0..2 {
        let made = write(&f, vec![op(WireVerb::CREATE, lease(), b"holder", 0)], "").await?;
        let held = made.items.first().context("no item")?.version;
        let released = write(&f, vec![op(WireVerb::DELETE, lease(), b"", held)], "").await;
        released.context("the release")?;
        token = held;
    }
    ensure!(
        list(&f, listing("lease", "")).await?.items.is_empty(),
        "a released lease is listed"
    );
    let kept = ItemServiceClient::new(from.store.transport(), from.store.config())
        .query(QueryRequest {
            prefix: format!("{}/-/lease/", from.scope).into_bytes(),
            linearizable: true,
            ..QueryRequest::default()
        })
        .await
        .context("the query at the port")?
        .into_owned();
    let [kept] = kept.items.as_slice() else {
        anyhow::bail!("the port has {} lease items, want 1", kept.items.len());
    };
    ensure!(
        kept.version > token,
        "the released lease is at version {}, its token was {token}",
        kept.version
    );
    gives(
        &t,
        vec![item("", "lease", "moved", kept.version, b"")],
        &[RESTORED],
    )
    .await?;
    let next = write(&t, vec![op(WireVerb::CREATE, lease(), b"next", 0)], "").await?;
    let next = next.items.first().context("no item")?.version;
    ensure!(
        next > token,
        "the next token is {next}, the old one {token}"
    );
    Ok(())
}

/// A request that the block can take and the store driver cannot read, since it is over the size of a message, is a refusal of the
/// batch: the same request again would never pass, so it is not `unavailable`.
async fn too_large(store: &Client) -> anyhow::Result<()> {
    let h = Host::start(store).await?;
    let w = h.writer();
    // As many items as a call takes, each a little short of its share of a message: the store's keys, which hold the scope, are
    // longer than the addresses, and put the block's request to the driver over the limit.
    let items = |len: usize| -> Vec<Item> {
        (0..BATCH_MAX)
            .map(|i| item(ACME, "wrap", &format!("big-{i}"), 1, &vec![0; len]))
            .collect()
    };
    let size = |len: usize| {
        let request = RestoreRequest {
            items: items(len),
            authorization: AUTH.as_bytes().to_vec(),
            ..RestoreRequest::default()
        };
        request.encode_to_vec().len()
    };
    let limit = atoom_socket::DEFAULT_READ_MAX_BYTES;
    let len = (limit - size(0)) / BATCH_MAX - 16;
    ensure!(
        size(len) < limit,
        "the block's own request is over the limit"
    );
    refused(
        restore(&w, items(len), AUTH).await,
        ErrorCode::InvalidArgument,
        "batch",
        "items",
    )?;
    absent(&w, ACME, "wrap", "big-0").await
}

/// The whole request is checked first: one bad item refuses it with its field path, and the good item beside it is not written.
async fn checked_whole(store: &Client) -> anyhow::Result<()> {
    let h = Host::start(store).await?;
    let w = h.writer();
    let soon = SystemTime::now() + HOUR;
    let good = || item(ACME, "note", "good", 1, b"v");
    refused(
        restore(&w, vec![], AUTH).await,
        ErrorCode::InvalidArgument,
        "batch",
        "items",
    )
    .context("no item")?;
    let many = (0..=BATCH_MAX)
        .map(|i| item(ACME, "note", &format!("n{i}"), 1, b"v"))
        .collect();
    refused(
        restore(&w, many, AUTH).await,
        ErrorCode::InvalidArgument,
        "batch",
        "items",
    )
    .context("an item too many")?;
    for (what, bad, reason, path) in [
        ("no address", Item::default(), "address", "address.kind"),
        (
            "a kind that nobody declared",
            item(ACME, "nothing", "x", 1, b"v"),
            "address",
            "address.kind",
        ),
        (
            "a config kind",
            item("", "plan", "x", 1, b"{}"),
            "address",
            "address.kind",
        ),
        (
            "a secret kind",
            item("", "token", "x", 1, b"v"),
            "address",
            "address.kind",
        ),
        (
            "a kind of a tenant without one",
            item("", "note", "x", 1, b"v"),
            "address",
            "address.tenant",
        ),
        (
            "a bad id",
            item(ACME, "note", "a//b", 1, b"v"),
            "address",
            "address.id[1]",
        ),
        ("an address twice", good(), "batch", "address"),
        (
            "a kind of the other store",
            until(item(ACME, "ticket", "x", 1, b"v"), soon),
            "batch",
            "address",
        ),
        (
            "no version",
            item(ACME, "note", "x", 0, b"v"),
            "version",
            "version",
        ),
        (
            "an index that is not declared",
            indexed(item(ACME, "note", "x", 1, b"v"), "by-colour", b"red"),
            "index",
            "indexes[0]",
        ),
        (
            "a sealed kind with a plain value",
            item(ACME, "vault", "x", 1, b"plain text"),
            "schema",
            "value",
        ),
        (
            "a value that the host refuses",
            item(ACME, "note", "x", 1, REFUSED_VALUE),
            "schema",
            "value",
        ),
    ] {
        refused(
            restore(&w, vec![good(), bad], AUTH).await,
            ErrorCode::InvalidArgument,
            reason,
            &format!("items[1].{path}"),
        )
        .context(what)?;
        absent(&w, ACME, "note", "good").await.context(what)?;
    }
    if served(store).await {
        // What the store refuses is named as the caller named it.
        refused(
            restore(
                &w,
                vec![good(), item(ACME, "note", "x", u64::MAX, b"v")],
                AUTH,
            )
            .await,
            ErrorCode::InvalidArgument,
            "version",
            "items[1].version",
        )
        .context("a version that the store refuses")?;
        absent(&w, ACME, "note", "good").await?;
    }
    Ok(())
}

/// The verb is its own: a caller that reads or lists may not restore, the rules see the authorization, and the refusal is heard with the
/// verb.
async fn denied(store: &Client) -> anyhow::Result<()> {
    let (binding, rig) = rig(store);
    let h = Host::start_with(
        store,
        Setup {
            binding: Some(binding),
            ..Setup::default()
        },
    )
    .await?;
    let one = || vec![item(ACME, "note", "n", 1, b"v")];
    h.heard.take();
    for (caller, rule) in [
        (Some(READER), "kit-rule"),
        (Some(WATCHER), "kit-rule"),
        (Some(ALICE), "kit-rule"),
        (None, "rule"),
    ] {
        refused(
            restore(&h.rpc(caller), one(), AUTH).await,
            ErrorCode::PermissionDenied,
            rule,
            "",
        )
        .with_context(|| format!("{caller:?}"))?;
    }
    let heard = h.heard.take();
    let named = heard
        .iter()
        .filter(|e| {
            matches!(e, hooks::Event::Refused { verb: Some(Verb::Restore), kind: Some(k), .. } if k == "Note")
        })
        .count();
    ensure!(named == 3, "the refusals heard: {heard:?}");
    // Each item is asked: one authorization does not carry an item of another tenant.
    refused(
        restore(
            &h.writer(),
            vec![
                item(ACME, "note", "n", 1, b"v"),
                item("other", "note", "n", 1, b"v"),
            ],
            AUTH,
        )
        .await,
        ErrorCode::PermissionDenied,
        "kit-authorization",
        "",
    )
    .context("an item of another tenant")?;
    ensure!(rig.restores() == 0, "the store was asked");
    absent(&h.writer(), ACME, "note", "n").await
}

/// A caller that the rules allow its own ids only restores those. The flag of a self-scoped kind does not narrow a restore: the rules
/// decide, so that a backup job can bring back the items of every owner, which it could not write.
async fn own_ids(store: &Client) -> anyhow::Result<()> {
    let h = Host::start(store).await?;
    let t = h.rpc(Some(TUNER));
    gives(
        &t,
        vec![item(ACME, "note", "tuner/a", 4, b"v")],
        &[RESTORED],
    )
    .await?;
    refused(
        restore(
            &t,
            vec![
                item(ACME, "note", "tuner/b", 4, b"v"),
                item(ACME, "note", "another/b", 4, b"v"),
            ],
            AUTH,
        )
        .await,
        ErrorCode::PermissionDenied,
        "rule",
        "items[1].address.id",
    )?;
    absent(&h.writer(), ACME, "note", "tuner/b").await?;

    let h = Host::start_with(
        store,
        Setup {
            allow_all: true,
            ..Setup::default()
        },
    )
    .await?;
    let soon = SystemTime::now() + HOUR;
    let w = h.writer();
    let apply =
        |id: &str| -> Vec<Operation> { vec![op(WireVerb::APPLY, addr("", "claim", id), b"v", 0)] };
    ensure!(
        write(&w, apply("alice/x"), "").await.is_err(),
        "a write of another owner's item"
    );
    gives(
        &w,
        vec![
            until(item("", "claim", "alice/x", 6, b"v"), soon),
            until(item("", "claim", "bob/x", 7, b"v"), soon),
        ],
        &[RESTORED; 2],
    )
    .await?;
    let a = read(&h.rpc(Some(ALICE)), "", "claim", "alice/x").await?;
    ensure!(a.version == 6, "the owner reads version {}", a.version);
    Ok(())
}

/// A watcher of the kind sees a restored item as a put at its version, and nothing for an item that was left as it is.
async fn watched(store: &Client) -> anyhow::Result<()> {
    let h = Host::start(store).await?;
    let w = h.writer();
    let soon = SystemTime::now() + HOUR;
    let mut watch = watch_in(&h.rpc(Some(WATCHER)), "signal", "", 0, 0)
        .await
        .context("the watch")?;
    let a = || until(item("", "signal", "a", 5, b"five"), soon);
    gives(&w, vec![a()], &[RESTORED]).await?;
    gives(
        &w,
        vec![a(), until(item("", "signal", "b", 1, b"one"), soon)],
        &[SAME, RESTORED],
    )
    .await?;
    for (id, version, value) in [("a", 5, &b"five"[..]), ("b", 1, &b"one"[..])] {
        let m = watch.msg().await?;
        let i = m.item.as_option().context("no item")?;
        ensure!(
            kind_of(&m) == ChangeType::CHANGE_TYPE_PUT
                && id_of(&m) == id
                && i.version == version
                && i.value == value,
            "{:?} of {} at version {}, want {id} at {version}",
            kind_of(&m),
            id_of(&m),
            i.version
        );
    }
    Ok(())
}

/// Every item of a kind of a tenant, as `List` gives it.
async fn all(c: &StateServiceClient<Transport>, kind: &str) -> anyhow::Result<Vec<Item>> {
    let (mut items, mut token) = (Vec::new(), String::new());
    loop {
        let r = list(
            c,
            ListRequest {
                page_token: token,
                page_size: 50,
                ..listing(kind, ACME)
            },
        )
        .await?;
        items.extend(r.items);
        token = r.next_page_token;
        if token.is_empty() {
            return Ok(items);
        }
    }
}

/// What a consumer does with a backup: the items of a tenant, as `List` gives them, restored into an empty store, are the same items: the
/// version, the value, the expiry, the index entries and the counter. A second run, as after one that broke in the middle, changes
/// nothing.
async fn moves_a_tenant(store: &Client) -> anyhow::Result<()> {
    let from = Host::start(store).await?;
    let to = Host::start(store).await?;
    let (f, t) = (from.writer(), to.writer());
    let ids: Vec<String> = (0..150).map(|i| format!("n{i:03}")).collect();
    for (round, step) in [(1, 1), (2, 2), (3, 5)] {
        for chunk in ids
            .iter()
            .step_by(step)
            .collect::<Vec<_>>()
            .chunks(BATCH_MAX / 2)
        {
            let ops = chunk
                .iter()
                .map(|id| Operation {
                    indexes: vec![IndexEntry {
                        name: "by-owner".into(),
                        value: id.as_bytes()[3..].to_vec(),
                        ..IndexEntry::default()
                    }],
                    ..op(
                        WireVerb::APPLY,
                        addr(ACME, "note", id),
                        format!("{id} in round {round}").as_bytes(),
                        0,
                    )
                })
                .collect();
            write(&f, ops, AUTH).await.context("the writes")?;
        }
    }
    for n in [1, 2, 3] {
        write(
            &f,
            vec![op(WireVerb::APPLY, addr(ACME, "ticket", "t"), &[n], 0)],
            AUTH,
        )
        .await?;
        f.count(CountRequest {
            address: addr(ACME, "hits", &format!("h{}", n % 2)).into(),
            delta: i64::from(n),
            ceiling: 100,
            authorization: AUTH.as_bytes().to_vec(),
            ..CountRequest::default()
        })
        .await?;
    }
    for (kind, n) in [("note", 150), ("ticket", 1), ("hits", 2)] {
        let have = all(&f, kind).await?;
        ensure!(have.len() == n, "{} items of {kind}", have.len());
        for want in [RESTORED, SAME] {
            for chunk in have.chunks(BATCH_MAX) {
                gives(&t, chunk.to_vec(), &vec![want; chunk.len()])
                    .await
                    .context(kind)?;
            }
            ensure!(
                all(&t, kind).await? == have,
                "the items of {kind} are not the same"
            );
        }
    }
    ensure!(
        all(&f, "note").await?.iter().any(|i| i.version == 3),
        "the versions of the test are all alike"
    );
    Ok(())
}

/// Over a store whose driver does not serve `Restore` the call is `unimplemented`/`restore`, and the driver is not asked. A driver that is
/// down is `engine`.
async fn unsupported(store: &Client) -> anyhow::Result<()> {
    let (binding, knobs) = rig(store);
    knobs.set_no_restore();
    let setup = |binding| Setup {
        binding: Some(binding),
        ..Setup::default()
    };
    let h = Host::start_with(store, setup(binding)).await?;
    refused(
        restore(&h.writer(), vec![item(ACME, "note", "n", 1, b"v")], AUTH).await,
        ErrorCode::Unimplemented,
        "restore",
        "",
    )?;
    ensure!(knobs.restores() == 0, "the driver was asked");
    if served(store).await {
        let (binding, knobs) = rig(store);
        let h = Host::start_with(store, setup(binding)).await?;
        knobs.set_down(true);
        refused(
            restore(&h.writer(), vec![item(ACME, "note", "n", 1, b"v")], AUTH).await,
            ErrorCode::Unavailable,
            "engine",
            "",
        )
        .context("a driver that is down")?;
    }
    Ok(())
}
