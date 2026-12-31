//! The cases of the kit for `ListTenants` (record 0064): the tenants that hold items of a kind. They run over every store driver the kit is
//! given, because the walk rests on what a driver promises of its page tokens: a token is a key under the prefix, which need not be
//! there, and the page starts after it.

use std::collections::BTreeSet;
use std::time::{Duration, SystemTime};

use anyhow::{Context, ensure};
use atoom_socket::{Client, Transport};
use atoom_store::atoom::store::v1alpha1::{ItemServiceClient, Put, TransactRequest};
use base64::Engine as _;
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use connectrpc::ConnectError;
use connectrpc::error::ErrorCode;

use super::cases::{
    Host, READER, Setup, TUNER, WATCHER, WRITER, addr, kind_decl, op, pb, refused, write,
};
use super::list_watch::{list, listing, rig};
use super::{Case, run_case};
use crate::atoom::common::v1alpha1::IndexEntry;
use crate::atoom::state::v1alpha1::{
    Class, CountRequest, Declaration, ListRequest, ListTenantsRequest, ListTenantsResponse, Scope,
    StateServiceClient, Verb as WireVerb,
};
use crate::client::{self, State};
use crate::hooks;
use crate::service::to_timestamp;
use crate::tenants::STEPS_MAX;

/// The TTL of the lease kind of these cases.
const SLOT_TTL: Duration = Duration::from_secs(30);

/// Runs the cases of `ListTenants` against a store driver reached through `store`.
pub(super) async fn suite(store: &Client) -> Vec<Case> {
    vec![
        run_case("tenants_named_once", Box::pin(named_once(store))).await,
        run_case("tenants_of_an_either_kind", Box::pin(either(store))).await,
        run_case("tenants_of_a_counter_kind", Box::pin(counters(store))).await,
        run_case("tenants_with_expired_items", Box::pin(expired(store))).await,
        run_case("tenants_of_a_lease_kind", Box::pin(leases(store))).await,
        run_case("tenants_while_items_change", Box::pin(changes(store))).await,
        run_case("tenants_deny_by_default", Box::pin(denied(store))).await,
        run_case("tenants_of_own_ids", Box::pin(own_ids(store))).await,
        run_case("tenants_of_no_such_kind", Box::pin(kinds_without(store))).await,
        run_case("tenants_tokens_are_bound", Box::pin(tokens(store))).await,
        run_case("tenants_call_is_bounded", Box::pin(bounded(store))).await,
        run_case("typed_list_tenants", Box::pin(typed(store))).await,
    ]
}

/// The kinds of these cases, beside the kit's own: two durable kinds of a tenant, the name of one beginning with the other's (`job`,
/// `job-old`), a lease kind of a tenant (`slot`) and a self-scoped kind of a tenant (`seat`).
fn kinds() -> Declaration {
    let tenant = Scope::SCOPE_TENANT;
    let mut slot = kind_decl("Slot", "slot", Class::CLASS_TEMP, tenant);
    slot.ttl_default = pb(SLOT_TTL).into();
    slot.lease_hold = pb(Duration::from_secs(3600)).into();
    let mut seat = kind_decl("Seat", "seat", Class::CLASS_DURABLE, tenant);
    seat.self_scoped = true;
    Declaration {
        name: "tenant-kit".into(),
        kinds: vec![
            kind_decl("Job", "job", Class::CLASS_DURABLE, tenant),
            kind_decl("JobOld", "job-old", Class::CLASS_DURABLE, tenant),
            slot,
            seat,
        ],
        ..Declaration::default()
    }
}

async fn host(store: &Client, binding: Option<Client>) -> anyhow::Result<Host> {
    Host::start_with(
        store,
        Setup {
            binding,
            declare: Some(kinds()),
            ..Setup::default()
        },
    )
    .await
}

fn ask(kind: &str, page_size: i32, page_token: &str) -> ListTenantsRequest {
    ListTenantsRequest {
        kind: kind.into(),
        page_size,
        page_token: page_token.into(),
        ..ListTenantsRequest::default()
    }
}

async fn page(
    c: &StateServiceClient<Transport>,
    r: ListTenantsRequest,
) -> Result<ListTenantsResponse, ConnectError> {
    c.list_tenants(r)
        .await
        .map(connectrpc::client::UnaryResponse::into_owned)
}

/// The whole walk in pages of `size`, sorted. A tenant named twice, a page above its size and a walk without an end fail.
async fn walk(
    c: &StateServiceClient<Transport>,
    kind: &str,
    size: i32,
) -> anyhow::Result<Vec<String>> {
    let (mut found, mut token) = (Vec::new(), String::new());
    for _ in 0..1000 {
        let r = page(c, ask(kind, size, &token)).await?;
        ensure!(
            size == 0 || r.tenants.len() <= usize::try_from(size)?,
            "{} tenants on a page of {size}",
            r.tenants.len()
        );
        found.extend(r.tenants);
        token = r.next_page_token;
        if token.is_empty() {
            let n = found.len();
            found.sort();
            found.dedup();
            ensure!(n == found.len(), "a tenant is named twice");
            return Ok(found);
        }
    }
    anyhow::bail!("the walk does not end")
}

/// Creates an item of the kind in the tenant, through the block.
async fn make(h: &Host, tenant: &str, kind: &str, id: &str) -> anyhow::Result<()> {
    write(
        &h.writer(),
        vec![op(WireVerb::CREATE, addr(tenant, kind, id), b"v", 0)],
        &format!("tenant:{tenant}"),
    )
    .await
    .map(|_| ())
    .with_context(|| format!("create {tenant}/{kind}/{id}"))
}

/// Removes the item, through the block.
async fn remove(h: &Host, tenant: &str, kind: &str, id: &str) -> anyhow::Result<()> {
    write(
        &h.writer(),
        vec![op(WireVerb::DELETE, addr(tenant, kind, id), b"", 0)],
        &format!("tenant:{tenant}"),
    )
    .await
    .map(|_| ())
    .with_context(|| format!("delete {tenant}/{kind}/{id}"))
}

/// Puts items at the driver, `<tenant>/<kind>/<id>` of the host's scope, with an expiry or none: many at once, or ones the kit's
/// callers may not write.
async fn put_raw(h: &Host, keys: &[String], expires: Option<SystemTime>) -> anyhow::Result<()> {
    let items = ItemServiceClient::new(h.store.transport(), h.store.config());
    // The most puts that every driver takes in one transaction.
    for keys in keys.chunks(50) {
        items
            .transact(TransactRequest {
                puts: keys
                    .iter()
                    .map(|k| Put {
                        key: format!("{}/{k}", h.scope).into_bytes(),
                        value: b"v".to_vec(),
                        expires_at: expires.map(to_timestamp).into(),
                        ..Put::default()
                    })
                    .collect(),
                ..TransactRequest::default()
            })
            .await
            .context("the raw write")?;
    }
    Ok(())
}

/// Tenants whose names begin with one another, with characters that sort before and after the `/` of a key, and kinds that do: each
/// tenant that holds the kind is named once, for every page size, and no other tenant and no other scope's.
async fn named_once(store: &Client) -> anyhow::Result<()> {
    let h = host(store, None).await?;
    let other = host(store, None).await?;
    make(&other, "elsewhere", "job", "x").await?;
    let tenants = ["-a", "0", "a", "a-b", "a.b", "a0", "a_b", "ab", "b"];
    let mut want: [Vec<String>; 2] = Default::default();
    for (n, t) in tenants.iter().enumerate() {
        // The tenants hold, in turn, both kinds, one, the other and none, and all have neighbours on both sides.
        for (i, kind) in ["job", "job-old"].iter().enumerate() {
            if n % 4 != i + 1 && n % 4 != 3 {
                make(&h, t, kind, "1").await?;
                make(&h, t, kind, "2/x:y").await?;
                want[i].push((*t).to_owned());
            }
        }
        make(&h, t, "note", "1").await?;
        make(&h, t, "ticket", "1").await?;
    }
    let w = h.writer();
    for size in [1, 2, 0] {
        for (i, kind) in ["job", "job-old"].iter().enumerate() {
            let mut want = want[i].clone();
            want.sort();
            let got = walk(&w, kind, size).await?;
            ensure!(
                got == want,
                "{kind}, pages of {size}: {got:?}, not {want:?}"
            );
        }
        ensure!(
            walk(&w, "note", size).await?.len() == tenants.len(),
            "note, pages of {size}"
        );
        ensure!(
            walk(&w, "slot", size).await?.is_empty(),
            "a kind that no tenant holds"
        );
    }
    // Each name is a tenant as `List` takes it.
    for t in walk(&w, "job", 0).await? {
        ensure!(
            list(&w, listing("job", &t)).await?.items.len() == 2,
            "the listing of {t}"
        );
    }
    Ok(())
}

/// The items of an either kind (record 0030) with no tenant are named by the empty tenant, which `List` takes; the items that kinds of the
/// scope keep in the same place are no tenant.
async fn either(store: &Client) -> anyhow::Result<()> {
    let h = host(store, None).await?;
    let w = h.writer();
    make(&h, "", "setting", "x").await?;
    make(&h, "acme", "wrap", "x").await?;
    ensure!(walk(&w, "wrap", 1).await? == ["acme"], "with a tenant only");
    make(&h, "", "wrap", "x").await?;
    ensure!(walk(&w, "wrap", 1).await? == ["", "acme"], "with both");
    ensure!(
        list(&w, listing("wrap", "")).await?.items.len() == 1,
        "the listing of the empty tenant"
    );
    remove(&h, "acme", "wrap", "x").await?;
    ensure!(walk(&w, "wrap", 1).await? == [""], "with no tenant only");
    // A kind of a tenant never names the empty tenant, whatever the store holds there.
    put_raw(&h, &["-/job/x".into(), "acme/job/x".into()], None).await?;
    ensure!(walk(&w, "job", 1).await? == ["acme"], "a kind of a tenant");
    Ok(())
}

/// A counter kind (record 0041) has tenants as any other kind of a store.
async fn counters(store: &Client) -> anyhow::Result<()> {
    let h = host(store, None).await?;
    let w = h.writer();
    for t in ["a", "b"] {
        w.count(CountRequest {
            address: addr(t, "hits", "x").into(),
            delta: 1,
            ceiling: 10,
            authorization: format!("tenant:{t}").into_bytes(),
            ..CountRequest::default()
        })
        .await?;
    }
    ensure!(walk(&w, "hits", 1).await? == ["a", "b"], "both count");
    remove(&h, "a", "hits", "x").await?;
    ensure!(walk(&w, "hits", 1).await? == ["b"], "one was deleted");
    Ok(())
}

/// Items past their expiry, which the store may not have freed: a tenant that holds nothing else is not named, one that holds a live item
/// behind them is, and a run of such tenants does not end the walk.
async fn expired(store: &Client) -> anyhow::Result<()> {
    let h = host(store, None).await?;
    let soon = SystemTime::now() + Duration::from_millis(1500);
    let mut keys: Vec<String> = (0..60).map(|i| format!("gone-{i:02}/ticket/x")).collect();
    keys.extend((0..60).map(|i| format!("kept/ticket/{i:02}")));
    put_raw(&h, &keys, Some(soon)).await?;
    make(&h, "kept", "ticket", "last").await?;
    make(&h, "z", "ticket", "x").await?;
    tokio::time::sleep(Duration::from_millis(2000)).await;
    for size in [1, 0] {
        let got = walk(&h.writer(), "ticket", size).await?;
        ensure!(got == ["kept", "z"], "pages of {size}: {got:?}");
    }
    Ok(())
}

/// A lease kind (record 0042): the tenant of a lease that is held is named, also when leases that have ended come before it. A tenant
/// whose leases have all ended may be named, since the block keeps their items; its listing is then empty.
async fn leases(store: &Client) -> anyhow::Result<()> {
    let h = host(store, None).await?;
    let w = h.writer();
    for (t, id) in [("ended", "x"), ("held", "a"), ("held", "b")] {
        make(&h, t, "slot", id).await?;
    }
    h.advance(SLOT_TTL + Duration::from_secs(1));
    make(&h, "held", "slot", "c").await?;
    make(&h, "released", "slot", "x").await?;
    remove(&h, "released", "slot", "x").await?;
    let got = walk(&w, "slot", 1).await?;
    ensure!(got.iter().any(|t| t == "held"), "the held lease: {got:?}");
    for t in got.iter().filter(|t| *t != "held") {
        ensure!(
            ["ended", "released"].contains(&t.as_str()),
            "{t} never had a lease"
        );
        ensure!(
            list(&w, listing("slot", t)).await?.items.is_empty(),
            "a lease of {t} is listed"
        );
    }
    Ok(())
}

/// Items made and deleted between the pages, at the place the walk has reached too: every tenant that held an item for the whole walk is
/// named once.
async fn changes(store: &Client) -> anyhow::Result<()> {
    let h = host(store, None).await?;
    let w = h.writer();
    let standing: Vec<String> = (0..6).map(|i| format!("s{i}")).collect();
    for t in &standing {
        make(&h, t, "job", "first").await?;
        make(&h, t, "job", "stays").await?;
        make(&h, &format!("{t}-gone"), "job", "x").await?;
    }
    let (mut found, mut token) = (Vec::new(), String::new());
    for i in 0..50 {
        let r = page(&w, ask("job", 1, &token)).await?;
        if let Some(t) = r.tenants.first() {
            // The item that the walk stands on goes away, and so does a tenant, and a new one comes.
            if standing.contains(t) {
                remove(&h, t, "job", "first").await?;
            }
        }
        if let Some(t) = standing.get(i) {
            remove(&h, &format!("{t}-gone"), "job", "x").await?;
            make(&h, &format!("{t}.new"), "job", "x").await?;
        }
        found.extend(r.tenants);
        token = r.next_page_token;
        if token.is_empty() {
            break;
        }
    }
    ensure!(token.is_empty(), "the walk does not end");
    let set: BTreeSet<&String> = found.iter().collect();
    ensure!(set.len() == found.len(), "a tenant named twice: {found:?}");
    ensure!(
        standing.iter().all(|t| set.contains(t)),
        "a standing tenant is missing: {found:?}"
    );
    Ok(())
}

/// The verb is its own: a caller that may list the kind may not list its tenants, the refusal is heard with the verb, and the store is not
/// asked.
async fn denied(store: &Client) -> anyhow::Result<()> {
    let (binding, rig) = rig(store);
    let h = host(store, Some(binding)).await?;
    make(&h, "acme", "note", "x").await?;
    ensure!(
        list(&h.rpc(Some(WATCHER)), listing("note", "acme"))
            .await?
            .items
            .len()
            == 1,
        "the watcher lists"
    );
    let before = rig.queries().len();
    h.heard.take();
    for (caller, rule) in [
        (Some(WATCHER), "kit-rule"),
        (Some(READER), "kit-rule"),
        (Some("stranger"), "kit-rule"),
        (None, "rule"),
    ] {
        refused(
            page(&h.rpc(caller), ask("note", 0, "")).await,
            ErrorCode::PermissionDenied,
            rule,
            "",
        )
        .with_context(|| format!("{caller:?}"))?;
    }
    ensure!(rig.queries().len() == before, "the store was asked");
    let heard = h.heard.take();
    let named = heard
        .iter()
        .filter(|e| {
            matches!(e, hooks::Event::Refused { verb: Some(v), kind: Some(k), .. }
                if v.as_str() == "list_tenants" && k == "Note")
        })
        .count();
    ensure!(named == 3, "the refusals heard: {heard:?}");
    Ok(())
}

/// A caller that the rules allow its own ids only (record 0031), and every caller of a self-scoped kind whatever the rules answer, is told
/// the tenants where its own ids are: the ones whose listing shows it an item.
async fn own_ids(store: &Client) -> anyhow::Result<()> {
    let h = host(store, None).await?;
    let mut keys = Vec::new();
    for (kind, caller) in [("note", TUNER), ("seat", WRITER)] {
        keys.extend([
            format!("a/{kind}/another/x"),
            format!("b/{kind}/another/x"),
            format!("b/{kind}/{caller}/x"),
            format!("b/{kind}/zz/x"),
            // Ids that begin with the caller's name and are not under it.
            format!("c/{kind}/{caller}"),
            format!("c/{kind}/{caller}-2/x"),
            format!("d/{kind}/{caller}/x"),
        ]);
    }
    put_raw(&h, &keys, None).await?;
    for (kind, caller) in [("note", TUNER), ("seat", WRITER)] {
        let c = h.rpc(Some(caller));
        for size in [1, 0] {
            let got = walk(&c, kind, size).await?;
            ensure!(got == ["b", "d"], "{kind} for {caller}: {got:?}");
        }
        for t in ["a", "b", "c", "d"] {
            let shown = !list(&c, listing(kind, t)).await?.items.is_empty();
            ensure!(
                shown == ["b", "d"].contains(&t),
                "the listing of {kind} in {t} for {caller}"
            );
        }
    }
    ensure!(
        walk(&h.writer(), "note", 0).await? == ["a", "b", "c", "d"],
        "a caller that the rules allow every id"
    );
    Ok(())
}

/// A kind with no tenant, a config and a secret kind among them, and a kind that is not declared are refused, also when the rules allow
/// everything.
async fn kinds_without(store: &Client) -> anyhow::Result<()> {
    let h = Host::start_with(
        store,
        Setup {
            allow_all: true,
            ..Setup::default()
        },
    )
    .await?;
    for kind in [
        "setting", "signal", "claim", "lease", "total", "plan", "notice", "token", "nothing", "",
        "note/", "Note",
    ] {
        refused(
            page(&h.writer(), ask(kind, 0, "")).await,
            ErrorCode::InvalidArgument,
            "address",
            "kind",
        )
        .with_context(|| format!("{kind:?}"))?;
    }
    Ok(())
}

/// A page token is good for its kind, its caller and the instance that made it, for five minutes; it is no token of a `List`, nor one of a
/// `List` a token here. It does not show where the walk stands.
async fn tokens(store: &Client) -> anyhow::Result<()> {
    let h = host(store, None).await?;
    let w = h.writer();
    for t in ["a", "b", "c"] {
        for id in ["tuner/1", "tuner/2"] {
            make(&h, t, "note", id).await?;
        }
        make(&h, t, "job", "x").await?;
    }
    let first = page(&w, ask("note", 1, "")).await?;
    let token = first.next_page_token;
    ensure!(
        first.tenants == ["a"] && !token.is_empty(),
        "the first page"
    );
    let raw = URL_SAFE_NO_PAD.decode(&token)?;
    ensure!(
        !raw.windows(h.scope.len()).any(|b| b == h.scope.as_bytes()),
        "the token shows the position"
    );
    let mut changed = raw.clone();
    if let Some(b) = changed.last_mut() {
        *b ^= 1;
    }
    let listed = list(
        &w,
        ListRequest {
            page_size: 1,
            ..listing("note", "a")
        },
    )
    .await?
    .next_page_token;
    let another = host(store, None).await?;
    let changed = URL_SAFE_NO_PAD.encode(changed);
    for (what, r) in [
        ("another kind", page(&w, ask("job", 1, &token)).await),
        (
            "another caller",
            page(&h.rpc(Some(TUNER)), ask("note", 1, &token)).await,
        ),
        (
            "another instance",
            page(&another.writer(), ask("note", 1, &token)).await,
        ),
        ("a changed byte", page(&w, ask("note", 1, &changed)).await),
        ("garbage", page(&w, ask("note", 1, "not-a-token")).await),
        ("a token of List", page(&w, ask("note", 1, &listed)).await),
    ] {
        refused(r, ErrorCode::InvalidArgument, "schema", "page_token").context(what)?;
    }
    refused(
        list(
            &w,
            ListRequest {
                page_token: token.clone(),
                ..listing("note", "a")
            },
        )
        .await,
        ErrorCode::InvalidArgument,
        "schema",
        "page_token",
    )
    .context("a List with a token of ListTenants")?;
    // The same token gives the same page, and the page may change its size.
    for _ in 0..2 {
        let r = page(&w, ask("note", 500, &token)).await?;
        ensure!(r.tenants == ["b", "c"], "the rest: {:?}", r.tenants);
    }
    h.advance(Duration::from_secs(301));
    refused(
        page(&w, ask("note", 1, &token)).await,
        ErrorCode::InvalidArgument,
        "schema",
        "page_token",
    )
    .context("a token after its time")?;
    ensure!(
        page(&w, ask("note", 100_000, "")).await?.tenants.len() == 3,
        "a page above the maximum"
    );
    refused(
        page(&w, ask("note", -1, "")).await,
        ErrorCode::InvalidArgument,
        "argument",
        "page_size",
    )
}

/// A call makes a bounded number of reads, all linearizable: over many tenants without the kind it answers an empty page whose token goes
/// on. The number of items of a tenant costs nothing. A store that is down is `engine`.
async fn bounded(store: &Client) -> anyhow::Result<()> {
    let (binding, rig) = rig(store);
    let h = host(store, Some(binding)).await?;
    let w = h.writer();
    let mut keys: Vec<String> = (0..STEPS_MAX + 50)
        .map(|i| format!("t{i:04}/note/x"))
        .collect();
    keys.extend((0..200).map(|i| format!("zz/job/{i:04}")));
    put_raw(&h, &keys, None).await?;
    let before = rig.queries().len();
    let first = page(&w, ask("job", 0, "")).await?;
    let made = rig.queries().split_off(before);
    ensure!(
        made.len() <= STEPS_MAX && made.iter().all(|linearizable| *linearizable),
        "{} reads, or a weak one",
        made.len()
    );
    ensure!(
        first.tenants.is_empty() && !first.next_page_token.is_empty(),
        "the first page: {:?}",
        first.tenants
    );
    let before = rig.queries().len();
    ensure!(walk(&w, "job", 0).await? == ["zz"], "the whole walk");
    // One read or two for each tenant and one more, not one for each item.
    let made = rig.queries().len() - before;
    ensure!(made <= 2 * (STEPS_MAX + 51) + 1, "{made} reads");
    rig.set_down(true);
    refused(
        page(&w, ask("job", 0, "")).await,
        ErrorCode::Unavailable,
        "engine",
        "",
    )
}

/// The kit's kind `note`, typed.
struct Note;

impl client::Kind for Note {
    type Value = IndexEntry;
    const SEGMENT: &'static str = "note";
}

/// The typed client walks the tenants, and a refusal keeps its reason.
async fn typed(store: &Client) -> anyhow::Result<()> {
    let h = host(store, None).await?;
    // More than one page of the default size.
    let keys: Vec<String> = (0..120).map(|i| format!("t{i:03}/note/x")).collect();
    put_raw(&h, &keys, None).await?;
    let notes: State<Note> = State::from_client(h.writer());
    let (mut found, next) = notes.list_tenants(None).await?;
    ensure!(found.len() == 100, "{} on the first page", found.len());
    let (rest, last) = notes.list_tenants(next).await?;
    found.extend(rest);
    ensure!(
        found.len() == 120 && last.is_none(),
        "{} in all",
        found.len()
    );
    let denied: State<Note> = State::from_client(h.rpc(Some(READER)));
    ensure!(
        matches!(
            denied.list_tenants(None).await,
            Err(client::Error::Rpc(_, Some(r))) if r == "kit-rule"
        ),
        "a caller that the rules refuse"
    );
    Ok(())
}
