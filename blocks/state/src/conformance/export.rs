//! The cases of the kit for `Export` (docs/state-block.md, "Export"): a whole read of kinds, as `Restore` takes it.
//!
//! Over a store driver that serves no `Export`, the cases that need it are left out, and those of the refusals run.

use std::time::SystemTime;

use anyhow::{Context, ensure};
use atoom_socket::{Client, Transport};
use atoom_store::atoom::store::v1alpha1::{
    CapabilitiesRequest, ExportGuarantee as StoreGuarantee, ItemServiceClient,
};
use atoom_store_export::Digest;
use connectrpc::ConnectError;
use connectrpc::error::ErrorCode;

use super::cases::{
    ALICE, BOB, Host, READER, Setup, TUNER, WATCHER, addr, get, kind_decl, op, refused, write,
};
use super::list_watch::rig;
use super::{Case, restore, run_case};
use crate::atoom::common::v1alpha1::IndexEntry;
use crate::atoom::state::v1alpha1::__buffa::oneof::export_response::Part;
use crate::atoom::state::v1alpha1::{
    Class, CountRequest, Declaration, ExportGuarantee, ExportRequest, Item, Operation,
    RestoreOutcome, Scope, StateServiceClient, Verb as WireVerb,
};
use crate::hooks::{self, Verb};
use crate::service::{BATCH_MAX, from_timestamp};

/// The tenant of these cases, and the authorization that the kit's rules want for a write to it.
const ACME: &str = "acme";
const AUTH: &str = "tenant:acme";

/// The guarantee the store driver gives for an export; None when it serves none.
pub(super) async fn gives(store: &Client) -> Option<StoreGuarantee> {
    ItemServiceClient::new(store.transport(), store.config())
        .capabilities(CapabilitiesRequest::default())
        .await
        .ok()?
        .into_owned()
        .export
        .as_known()
        .filter(|g| *g != StoreGuarantee::EXPORT_GUARANTEE_UNSPECIFIED)
}

/// Runs the cases of `Export` against a store driver reached through `store`.
pub(super) async fn suite(store: &Client) -> Vec<Case> {
    let mut cases = vec![
        run_case("export_is_checked_whole", Box::pin(checked_whole(store))).await,
        run_case("export_deny_by_default", Box::pin(denied(store))).await,
        run_case(
            "export_needs_a_store_that_serves_it",
            Box::pin(unsupported(store)),
        )
        .await,
    ];
    if let Some(guarantee) = gives(store).await {
        cases.extend([
            run_case(
                "export_holds_the_kinds_asked_for",
                Box::pin(holds_the_kinds(store)),
            )
            .await,
            run_case(
                "export_guarantee_asked_for",
                Box::pin(guarantees(store, guarantee)),
            )
            .await,
            run_case(
                "export_of_a_self_scoped_kind_is_whole",
                Box::pin(self_scoped(store)),
            )
            .await,
            run_case("export_of_many_batches", Box::pin(batches(store))).await,
            run_case(
                "export_drops_an_index_no_longer_declared",
                Box::pin(dropped_index(store)),
            )
            .await,
        ]);
        if restore::served(store).await {
            cases.push(run_case("export_then_restore_moves", Box::pin(moves(store))).await);
        }
    }
    cases
}

/// An export that was read to its end.
#[derive(Debug)]
pub(super) struct Exported {
    pub(super) items: Vec<Item>,
    batches: usize,
}

fn broken(what: &str) -> ConnectError {
    ConnectError::new(ErrorCode::Internal, format!("not an export: {what}"))
}

/// Reads an export to its end, and takes it only when the end agrees with what came, counted and hashed as the proto says.
pub(super) async fn export(
    c: &StateServiceClient<Transport>,
    kinds: &[&str],
    at_least: ExportGuarantee,
) -> Result<Exported, ConnectError> {
    let mut stream = c
        .export(ExportRequest {
            kinds: kinds.iter().map(|k| (*k).to_owned()).collect(),
            at_least: at_least.into(),
            ..ExportRequest::default()
        })
        .await?;
    let mut items: Vec<Item> = Vec::new();
    let mut batches = 0;
    let mut started = false;
    let mut end = None;
    while let Some(m) = stream.message().await? {
        if end.is_some() {
            return Err(broken("a message after the end"));
        }
        match m.to_owned_message().part {
            Some(Part::Start(s)) if !started => {
                if at_least != ExportGuarantee::EXPORT_GUARANTEE_INTERVAL
                    && s.guarantee.as_known() != Some(ExportGuarantee::EXPORT_GUARANTEE_SNAPSHOT)
                {
                    return Err(broken("less than the guarantee asked"));
                }
                started = true;
            }
            Some(Part::Batch(b)) if started => {
                if b.items.is_empty() || b.items.len() > BATCH_MAX {
                    return Err(broken("the size of a batch"));
                }
                batches += 1;
                items.extend(b.items);
            }
            Some(Part::End(e)) if started => end = Some(*e),
            _ => return Err(broken("a message out of its place")),
        }
    }
    let end = end.ok_or_else(|| broken("no end"))?;
    let (count, sha256) = hashed(&items);
    if end.items != count || end.sha256 != sha256 {
        return Err(broken("the count or the hash"));
    }
    Ok(Exported { items, batches })
}

fn hashed(items: &[Item]) -> (u64, Vec<u8>) {
    let mut d = Digest::new();
    for item in items {
        let a = item.address.as_option().cloned().unwrap_or_default();
        d.bytes(a.tenant.as_bytes());
        d.bytes(a.kind.as_bytes());
        d.bytes(a.id.as_bytes());
        d.raw(&item.version.to_be_bytes());
        d.bytes(&item.value);
        d.expiry(item.expires_at.as_option());
        d.entries(item.indexes.len());
        for e in &item.indexes {
            d.bytes(e.name.as_bytes());
            d.bytes(&e.value);
        }
        d.raw(&item.counter.to_be_bytes());
        d.counted();
    }
    d.finish()
}

/// `<tenant or ->/<kind>/<id>`: the order of the keys in the store.
fn name(item: &Item) -> String {
    let a = item.address.as_option().cloned().unwrap_or_default();
    let tenant = if a.tenant.is_empty() { "-" } else { &a.tenant };
    format!("{tenant}/{}/{}", a.kind, a.id)
}

fn names(items: &[Item]) -> Vec<String> {
    items.iter().map(name).collect()
}

async fn create(
    c: &StateServiceClient<Transport>,
    tenant: &str,
    kind: &str,
    id: &str,
    value: &[u8],
) -> anyhow::Result<u64> {
    let made = write(
        c,
        vec![op(WireVerb::CREATE, addr(tenant, kind, id), value, 0)],
        if tenant.is_empty() { "" } else { AUTH },
    )
    .await
    .with_context(|| format!("the create of {kind} {id}"))?;
    made.items.first().map(|i| i.version).context("no item")
}

async fn delete(
    c: &StateServiceClient<Transport>,
    kind: &str,
    id: &str,
    version: u64,
) -> anyhow::Result<()> {
    write(
        c,
        vec![op(WireVerb::DELETE, addr("", kind, id), b"", version)],
        "",
    )
    .await
    .context("the delete")?;
    Ok(())
}

/// The durable items of a tenant and of the scope: a `note` with an index entry, a sealed `vault` and a `setting`.
async fn durable_items(c: &StateServiceClient<Transport>) -> anyhow::Result<()> {
    let note = Operation {
        indexes: vec![IndexEntry {
            name: "by-owner".into(),
            value: b"ann".to_vec(),
            ..IndexEntry::default()
        }],
        ..op(WireVerb::CREATE, addr(ACME, "note", "a"), b"one", 0)
    };
    let mut envelope = vec![0u8; 34];
    envelope[0] = 1;
    envelope[1] = 1;
    let vault = op(WireVerb::CREATE, addr(ACME, "vault", "v"), &envelope, 0);
    write(c, vec![note, vault], AUTH)
        .await
        .context("the writes")?;
    create(c, "", "setting", "s", b"set").await?;
    Ok(())
}

const DURABLE: [&str; 3] = ["note", "vault", "setting"];

/// The export holds every item of the kinds asked for, each as a `Get` shows it, in the order of the store's keys, and nothing of
/// another kind or of another scope.
async fn holds_the_kinds(store: &Client) -> anyhow::Result<()> {
    let h = Host::start(store).await?;
    let other = Host::start(store).await?;
    let w = h.writer();
    durable_items(&w).await?;
    create(&other.writer(), "", "setting", "other", b"x").await?;
    create(&w, ACME, "wrap", "not-asked", b"x").await?;
    let got = export(&w, &DURABLE, ExportGuarantee::EXPORT_GUARANTEE_INTERVAL).await?;
    ensure!(
        names(&got.items) == ["-/setting/s", "acme/note/a", "acme/vault/v"],
        "the items: {:?}",
        names(&got.items)
    );
    for item in &got.items {
        let a = item.address.as_option().context("no address")?.clone();
        let read = get(&w, a).await.context("the get")?;
        ensure!(
            read.item.as_option() == Some(item),
            "{} is not as a get shows it",
            name(item)
        );
    }
    let one = export(&w, &["note"], ExportGuarantee::EXPORT_GUARANTEE_INTERVAL).await?;
    ensure!(names(&one.items) == ["acme/note/a"], "one kind");
    let none = export(&w, &["total"], ExportGuarantee::EXPORT_GUARANTEE_INTERVAL).await?;
    ensure!(none.items.is_empty() && none.batches == 0, "an empty kind");

    // The temp class, with a counter.
    create(&w, ACME, "ticket", "t", b"ticket").await?;
    w.count(CountRequest {
        address: addr(ACME, "hits", "h").into(),
        delta: 5,
        ceiling: 100,
        authorization: AUTH.as_bytes().to_vec(),
        ..CountRequest::default()
    })
    .await
    .context("the count")?;
    let temp = export(
        &w,
        &["ticket", "hits"],
        ExportGuarantee::EXPORT_GUARANTEE_INTERVAL,
    )
    .await?;
    ensure!(
        names(&temp.items) == ["acme/hits/h", "acme/ticket/t"],
        "the temp items: {:?}",
        names(&temp.items)
    );
    ensure!(
        temp.items
            .iter()
            .all(|i| i.expires_at.as_option().is_some())
            && temp.items.first().is_some_and(|i| i.counter == 5),
        "the expiries and the counter"
    );
    Ok(())
}

/// A caller that asks for a snapshot, or says nothing, is refused by a driver that gives an interval only.
async fn guarantees(store: &Client, guarantee: StoreGuarantee) -> anyhow::Result<()> {
    let h = Host::start(store).await?;
    let w = h.writer();
    durable_items(&w).await?;
    for at_least in [
        ExportGuarantee::EXPORT_GUARANTEE_UNSPECIFIED,
        ExportGuarantee::EXPORT_GUARANTEE_SNAPSHOT,
    ] {
        let got = export(&w, &DURABLE, at_least).await;
        if guarantee == StoreGuarantee::EXPORT_GUARANTEE_SNAPSHOT {
            ensure!(got.context("a snapshot")?.items.len() == 3, "the items");
        } else {
            refused(got, ErrorCode::FailedPrecondition, "guarantee", "at_least")?;
        }
    }
    Ok(())
}

/// The export of a self-scoped kind holds the items of every owner, when the rules allow it: a backup is whole or refused.
async fn self_scoped(store: &Client) -> anyhow::Result<()> {
    let h = Host::start(store).await?;
    for who in [ALICE, BOB] {
        create(&h.rpc(Some(who)), "", "claim", &format!("{who}/x"), b"v").await?;
    }
    let got = export(
        &h.writer(),
        &["claim"],
        ExportGuarantee::EXPORT_GUARANTEE_INTERVAL,
    )
    .await?;
    ensure!(
        names(&got.items) == ["-/claim/alice/x", "-/claim/bob/x"],
        "the items: {:?}",
        names(&got.items)
    );
    Ok(())
}

/// More items than one batch holds all come, in order, each batch one that `Restore` takes.
async fn batches(store: &Client) -> anyhow::Result<()> {
    const ITEMS: usize = 200;
    let h = Host::start(store).await?;
    let w = h.writer();
    let ids: Vec<usize> = (0..ITEMS).collect();
    for some in ids.chunks(BATCH_MAX) {
        let ops = some
            .iter()
            .map(|i| {
                op(
                    WireVerb::CREATE,
                    addr(ACME, "note", &format!("n{i:04}")),
                    b"v",
                    0,
                )
            })
            .collect();
        write(&w, ops, AUTH).await.context("the writes")?;
    }
    let got = export(&w, &["note"], ExportGuarantee::EXPORT_GUARANTEE_INTERVAL).await?;
    let want: Vec<String> = ids.iter().map(|i| format!("acme/note/n{i:04}")).collect();
    ensure!(names(&got.items) == want, "{} items", got.items.len());
    ensure!(
        got.batches >= ITEMS.div_ceil(BATCH_MAX),
        "{} batches",
        got.batches
    );
    Ok(())
}

/// An index that the declaration no longer has is not in the export, though the item was written with it, so `Restore` takes the item.
async fn dropped_index(store: &Client) -> anyhow::Result<()> {
    let memo = |indexes: &[&str]| {
        let mut kind = kind_decl("Memo", "memo", Class::CLASS_DURABLE, Scope::SCOPE_TENANT);
        kind.indexes = indexes.iter().map(|i| (*i).to_owned()).collect();
        Declaration {
            name: "memo-kit".into(),
            kinds: vec![kind],
            ..Declaration::default()
        }
    };
    let host = |scope: Option<String>, declare| Setup {
        scope,
        declare: Some(declare),
        allow_all: true,
        ..Setup::default()
    };
    let before = Host::start_with(store, host(None, memo(&["by-tag", "by-day"]))).await?;
    let entry = |name: &str| IndexEntry {
        name: name.into(),
        value: b"x".to_vec(),
        ..IndexEntry::default()
    };
    let written = Operation {
        indexes: vec![entry("by-tag"), entry("by-day")],
        ..op(WireVerb::CREATE, addr(ACME, "memo", "m"), b"v", 0)
    };
    write(&before.writer(), vec![written], AUTH)
        .await
        .context("the write")?;

    let after = host(Some(before.scope.clone()), memo(&["by-day"]));
    let after = Host::start_with(store, after).await?;
    let got = export(
        &after.writer(),
        &["memo"],
        ExportGuarantee::EXPORT_GUARANTEE_INTERVAL,
    )
    .await?;
    let [item] = got.items.as_slice() else {
        anyhow::bail!("the items: {:?}", names(&got.items));
    };
    ensure!(
        item.indexes == [entry("by-day")],
        "the entries: {:?}",
        item.indexes
    );
    if restore::served(store).await {
        let to = Host::start_with(store, host(None, memo(&["by-day"]))).await?;
        let done = restore::restore(&to.writer(), got.items.clone(), AUTH)
            .await
            .context("restore")?;
        ensure!(
            done == [RestoreOutcome::RESTORE_OUTCOME_RESTORED],
            "{done:?}"
        );
    }
    Ok(())
}

/// What an export gives goes into `Restore` unchanged. A lease that was released is in it, so its next holder over the new store gets a
/// higher token, as the holder of a lease that was held at the export does.
async fn moves(store: &Client) -> anyhow::Result<()> {
    let from = Host::start(store).await?;
    let to = Host::start(store).await?;
    let (f, t) = (from.writer(), to.writer());
    durable_items(&f).await?;
    let held = create(&f, "", "lease", "held", b"holder").await?;
    let mut released = 0;
    for _ in 0..2 {
        released = create(&f, "", "lease", "released", b"holder").await?;
        delete(&f, "lease", "released", released).await?;
    }
    create(&f, ACME, "ticket", "t", b"ticket").await?;

    let durable = export(&f, &DURABLE, ExportGuarantee::EXPORT_GUARANTEE_INTERVAL).await?;
    let temp = export(
        &f,
        &["lease", "ticket"],
        ExportGuarantee::EXPORT_GUARANTEE_INTERVAL,
    )
    .await?;
    ensure!(
        names(&temp.items) == ["-/lease/held", "-/lease/released", "acme/ticket/t"],
        "the temp items, with the ended lease: {:?}",
        names(&temp.items)
    );
    let [live, ended, _] = temp.items.as_slice() else {
        anyhow::bail!("three items");
    };
    ensure!(
        live.value == b"holder" && live.version == held,
        "the held lease"
    );
    let end = ended
        .expires_at
        .as_option()
        .and_then(from_timestamp)
        .context("the ended lease has no expiry")?;
    ensure!(
        // An engine may keep whole seconds.
        ended.value.is_empty()
            && ended.version > released
            && end <= SystemTime::now() + std::time::Duration::from_secs(1),
        "the ended lease: version {}",
        ended.version
    );

    for items in [durable.items.clone(), temp.items.clone()] {
        let n = items.len();
        let got = restore::restore(&t, items, AUTH).await.context("restore")?;
        ensure!(
            got == vec![RestoreOutcome::RESTORE_OUTCOME_RESTORED; n],
            "{got:?}"
        );
    }
    let again = export(&t, &DURABLE, ExportGuarantee::EXPORT_GUARANTEE_INTERVAL).await?;
    ensure!(again.items == durable.items, "the durable items differ");
    for (id, token) in [("held", held), ("released", released)] {
        let next = create(&t, "", "lease", id, b"next").await?;
        ensure!(
            next > token,
            "the next token of {id} is {next}, the old one {token}"
        );
    }
    Ok(())
}

/// The whole request is checked first, with the field that is wrong: the kinds, their classes, the guarantee.
async fn checked_whole(store: &Client) -> anyhow::Result<()> {
    let h = Host::start(store).await?;
    let w = h.writer();
    let many = vec!["note"; BATCH_MAX + 1];
    for (kinds, reason, path) in [
        (&[][..], "batch", "kinds"),
        (&many[..], "batch", "kinds"),
        (&["nothing"][..], "address", "kinds[0]"),
        (&["plan"][..], "address", "kinds[0]"),
        (&["note", "token"][..], "address", "kinds[1]"),
        (&["note", "note"][..], "batch", "kinds[1]"),
        (&["note", "ticket"][..], "batch", "kinds[1]"),
    ] {
        refused(
            export(&w, kinds, ExportGuarantee::EXPORT_GUARANTEE_INTERVAL).await,
            ErrorCode::InvalidArgument,
            reason,
            path,
        )
        .with_context(|| format!("{:?}", kinds.first()))?;
    }
    Ok(())
}

/// A caller with no rule for `export` is refused, whatever else it may do, and one that the rules allow its own ids only is refused too.
async fn denied(store: &Client) -> anyhow::Result<()> {
    let h = Host::start(store).await?;
    h.heard.take();
    for (caller, rule, path) in [
        (Some(READER), "kit-rule", ""),
        (Some(WATCHER), "kit-rule", ""),
        (Some(ALICE), "kit-rule", ""),
        (Some(TUNER), "rule", "kinds[0]"),
        (None, "rule", ""),
    ] {
        refused(
            export(
                &h.rpc(caller),
                &["note"],
                ExportGuarantee::EXPORT_GUARANTEE_INTERVAL,
            )
            .await,
            ErrorCode::PermissionDenied,
            rule,
            path,
        )
        .with_context(|| format!("{caller:?}"))?;
    }
    let heard = h.heard.take();
    let named = heard
        .iter()
        .filter(|e| {
            matches!(e, hooks::Event::Refused { verb: Some(Verb::Export), kind: Some(k), .. } if k == "Note")
        })
        .count();
    ensure!(named == 4, "the refusals heard: {heard:?}");
    Ok(())
}

/// A driver that serves no export is refused before it is asked, and one that is down is unavailable.
async fn unsupported(store: &Client) -> anyhow::Result<()> {
    let (binding, knobs) = rig(store);
    knobs.set_no_export();
    let setup = |binding| Setup {
        binding: Some(binding),
        ..Setup::default()
    };
    let h = Host::start_with(store, setup(binding)).await?;
    refused(
        export(
            &h.writer(),
            &["note"],
            ExportGuarantee::EXPORT_GUARANTEE_INTERVAL,
        )
        .await,
        ErrorCode::Unimplemented,
        "export",
        "",
    )?;
    if gives(store).await.is_some() {
        let (binding, knobs) = rig(store);
        let h = Host::start_with(store, setup(binding)).await?;
        knobs.set_down(true);
        refused(
            export(
                &h.writer(),
                &["note"],
                ExportGuarantee::EXPORT_GUARANTEE_INTERVAL,
            )
            .await,
            ErrorCode::Unavailable,
            "engine",
            "",
        )
        .context("a driver that is down")?;
    }
    Ok(())
}
