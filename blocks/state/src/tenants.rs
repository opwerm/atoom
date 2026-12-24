//! The walk behind `ListTenants` (record 0064): the tenants that hold items of a kind, found with the store port's `Query` alone.
//!
//! A key is `<scope>/<tenant | ->/<kind>/<id>` and a store pages by key, so the keys of one tenant lie together, and in them the keys of
//! one kind. The walk asks for one key at a time. The key says which tenant comes next, and the walk goes on from the start of the kind
//! in that tenant, or from the end of the tenant, whichever is ahead. The store port says that a page token is a key under the prefix and
//! that the page starts after it; the key need not be there, because an item may be deleted between two pages.
//!
//! The kinds are compared as the keys are, with the `/` that ends them: `-` and `.` sort before `/`, so `job-old/` comes before `job/`
//! though `job` comes before `job-old`.

use aws_lc_rs::aead::{AES_256_GCM, Aad, NONCE_LEN, Nonce, RandomizedNonceKey};
use aws_lc_rs::rand;
use base64::Engine as _;
use base64::engine::general_purpose::URL_SAFE_NO_PAD;

use atoom_store::atoom::store::v1alpha1::QueryRequest;

use crate::address::{self, ADDRESS_MAX, valid_part};
use crate::store::{Engine, StoreError};

/// The most `Query` calls that one `ListTenants` makes. A tenant takes one or two, so a call ends in a bounded time also over many
/// tenants that do not hold the kind; its page is then short, or empty, and its token goes on.
pub(crate) const STEPS_MAX: usize = 250;

/// Sorts after every character of an address: `<scope>/<tenant>/~` is past every key of the tenant and before those of the next.
const END: char = '~';

/// What a walk looks for.
pub(crate) struct Walk<'a> {
    pub(crate) scope: &'a str,
    /// The segment of the kind.
    pub(crate) segment: &'a str,
    /// The prefix of ids the call is narrowed to, `<caller>/`, or empty for every id.
    pub(crate) own: &'a str,
    /// Whether the kind may have items with no tenant (an either kind), which are named by the empty tenant.
    pub(crate) untenanted: bool,
}

/// What one part of a walk found.
#[derive(Debug, PartialEq, Eq)]
pub(crate) struct Walked {
    pub(crate) tenants: Vec<String>,
    /// Where the walk goes on; None at its end.
    pub(crate) at: Option<Vec<u8>>,
}

/// What the first key after a position says.
struct Step {
    /// The tenant, when the key is an item the walk looks for.
    holds: Option<String>,
    /// The position after which the walk goes on.
    next: Vec<u8>,
}

impl Walk<'_> {
    /// Reads a key that the store answered. None for one that is not an address of this scope.
    fn step(&self, key: &[u8]) -> Option<Step> {
        let (tenant, _) = std::str::from_utf8(key)
            .ok()?
            .strip_prefix(self.scope)?
            .strip_prefix('/')?
            .split_once('/')?;
        if !valid_part(tenant) {
            return None;
        }
        let sought = address::prefix(self.scope, tenant, self.segment, self.own);
        let past = format!("{}/{tenant}/{END}", self.scope).into_bytes();
        if key.starts_with(&sought) {
            let holds = match tenant {
                "-" => self.untenanted.then(String::new),
                t => Some(t.to_owned()),
            };
            return Some(Step { holds, next: past });
        }
        // The kind is still ahead in this tenant. A prefix with no room for an id has no items, and a driver could refuse it as a key.
        let ahead = key < sought.as_slice() && sought.len() < ADDRESS_MAX;
        Some(Step {
            holds: None,
            next: if ahead { sought } else { past },
        })
    }

    /// Goes on from `at` (empty: from the start) until a page of `page` tenants is full, the scope ends or [`STEPS_MAX`] calls are made.
    /// Every read is linearizable. Each call moves the position forward, or the store is out of its contract and the walk fails.
    pub(crate) async fn run<E: Engine>(
        &self,
        engine: &E,
        mut at: Vec<u8>,
        page: usize,
    ) -> Result<Walked, StoreError> {
        let prefix = format!("{}/", self.scope).into_bytes();
        let mut tenants = Vec::new();
        for _ in 0..STEPS_MAX {
            let r = engine
                .query(QueryRequest {
                    prefix: prefix.clone(),
                    page_size: 1,
                    page_token: at.clone(),
                    linearizable: true,
                    ..QueryRequest::default()
                })
                .await?;
            let last = r.next_page_token.is_empty();
            let (seen, next) = match r.items.into_iter().next() {
                Some(item) if item.key <= at => return Err(StoreError::Unavailable),
                Some(item) => {
                    let step = self.step(&item.key).ok_or(StoreError::Unavailable)?;
                    tenants.extend(step.holds);
                    (item.key, step.next)
                }
                // An empty page that is not the last: the store read past expired items only.
                None => (at.clone(), r.next_page_token),
            };
            if last {
                return Ok(Walked { tenants, at: None });
            }
            if next <= seen || !next.starts_with(&prefix) {
                return Err(StoreError::Unavailable);
            }
            at = next;
            if tenants.len() >= page {
                break;
            }
        }
        Ok(Walked {
            tenants,
            at: Some(at),
        })
    }
}

/// The page tokens of `ListTenants`. The position of a walk can hold the name of a tenant that does not hold the kind, which the answer
/// must not give away, so a token is sealed (AES-256-GCM) and not only bound as a token of `List` is. The key is drawn at the start and
/// never leaves the process: a token is good at the instance that made it, until that instance ends.
pub(crate) struct Tokens(Option<RandomizedNonceKey>);

impl Tokens {
    /// The first byte of a token; a token of `List` starts with 1.
    const VERSION: u8 = 2;

    /// Draws the key. Without a random source there is none, and a walk that needs a token fails.
    pub(crate) fn new() -> Self {
        let mut key = [0u8; 32];
        Self(
            rand::fill(&mut key)
                .and_then(|()| RandomizedNonceKey::new(&AES_256_GCM, &key))
                .ok(),
        )
    }

    /// A token for the position `at`, good until `expires` (seconds since the epoch) for the query and the caller of `binding`.
    pub(crate) fn seal(&self, binding: &[u8; 16], expires: u64, at: &[u8]) -> Option<String> {
        let mut sealed = expires.to_be_bytes().to_vec();
        sealed.extend_from_slice(at);
        let nonce = self
            .0
            .as_ref()?
            .seal_in_place_append_tag(Aad::from(binding), &mut sealed)
            .ok()?;
        let mut raw = vec![Self::VERSION];
        raw.extend_from_slice(nonce.as_ref());
        raw.extend_from_slice(&sealed);
        Some(URL_SAFE_NO_PAD.encode(raw))
    }

    /// The position of a token that this instance made for `binding` and that is still good at `now`; None for any other.
    pub(crate) fn open(&self, binding: &[u8; 16], now: u64, token: &str) -> Option<Vec<u8>> {
        let raw = URL_SAFE_NO_PAD.decode(token).ok()?;
        let (nonce, sealed) = raw
            .strip_prefix(&[Self::VERSION])?
            .split_first_chunk::<NONCE_LEN>()?;
        let mut sealed = sealed.to_vec();
        let plain = self
            .0
            .as_ref()?
            .open_in_place(
                Nonce::assume_unique_for_key(*nonce),
                Aad::from(binding),
                &mut sealed,
            )
            .ok()?;
        let (expires, at) = plain.split_first_chunk::<8>()?;
        (u64::from_be_bytes(*expires) > now).then(|| at.to_vec())
    }
}

#[cfg(test)]
mod tests {
    #![allow(clippy::unwrap_used, clippy::expect_used)]

    use std::collections::BTreeSet;
    use std::sync::{Arc, Mutex};

    use atoom_store::atoom::store::v1alpha1::{DriverItem, QueryResponse};

    use super::*;

    /// A store that is a set of keys. It keeps the positions it was asked for, and may answer as a driver out of its contract does.
    #[derive(Clone, Default)]
    struct Keys {
        keys: Arc<BTreeSet<Vec<u8>>>,
        asked: Arc<Mutex<Vec<Vec<u8>>>>,
        /// Answers this page to every call.
        always: Option<QueryResponse>,
        /// Answers every second call with an empty page that goes on from the same position.
        stutters: bool,
    }

    fn page(key: &str, next: &str) -> QueryResponse {
        QueryResponse {
            items: if key.is_empty() {
                Vec::new()
            } else {
                vec![DriverItem {
                    key: key.into(),
                    ..DriverItem::default()
                }]
            },
            next_page_token: next.into(),
            ..QueryResponse::default()
        }
    }

    impl Keys {
        fn new(keys: &[&str]) -> Self {
            Self {
                keys: Arc::new(keys.iter().map(|k| k.as_bytes().to_vec()).collect()),
                ..Self::default()
            }
        }

        fn asked(&self) -> Vec<String> {
            self.asked
                .lock()
                .unwrap()
                .iter()
                .map(|k| String::from_utf8(k.clone()).unwrap())
                .collect()
        }
    }

    impl Engine for Keys {
        async fn get(&self, _: Vec<u8>, _: bool) -> Result<Option<DriverItem>, StoreError> {
            Err(StoreError::Unavailable)
        }

        async fn query(&self, q: QueryRequest) -> Result<QueryResponse, StoreError> {
            assert!(
                q.linearizable && q.page_size == 1,
                "a weak read, or a wide one"
            );
            assert!(q.page_token.is_empty() || q.page_token.starts_with(&q.prefix));
            let n = {
                let mut asked = self.asked.lock().unwrap();
                asked.push(q.page_token.clone());
                asked.len()
            };
            if let Some(r) = &self.always {
                return Ok(r.clone());
            }
            let mut rest = self
                .keys
                .iter()
                .filter(|k| k.starts_with(&q.prefix) && **k > q.page_token);
            let Some(first) = rest.next() else {
                return Ok(QueryResponse::default());
            };
            if self.stutters && n % 2 == 1 {
                // Just before the next key: what a driver that skips expired items could name.
                let mut before = first.clone();
                before.pop();
                before.push(b'!');
                return Ok(page("", std::str::from_utf8(&before).unwrap()));
            }
            let key = std::str::from_utf8(first).unwrap();
            Ok(page(key, if rest.next().is_some() { key } else { "" }))
        }
    }

    fn of<'a>(segment: &'a str, own: &'a str) -> Walk<'a> {
        Walk {
            scope: "s",
            segment,
            own,
            untenanted: false,
        }
    }

    /// The whole walk in pages of `page`, and the number of pages.
    async fn all(w: &Walk<'_>, keys: &Keys, page: usize) -> (Vec<String>, usize) {
        let (mut found, mut at, mut pages) = (Vec::new(), Vec::new(), 0);
        loop {
            let r = w.run(keys, at, page).await.unwrap();
            pages += 1;
            assert!(r.tenants.len() <= page);
            found.extend(r.tenants);
            match r.at {
                Some(next) => at = next,
                None => return (found, pages),
            }
        }
    }

    /// Kinds and tenants whose names begin with one another, with characters that sort before and after `/`: whatever order the keys have,
    /// each tenant is named once, for every page size.
    #[tokio::test]
    async fn names_that_begin_with_one_another() {
        let tenants = ["-a", "a", "a-b", "a.b", "a_b", "ab", "a0", "b", "0"];
        let kinds = ["job", "job-old", "job-old-er", "jo", "jobs", "k"];
        // Each kind is held by the tenants whose number has its bit set, so that a tenant holds every sort of neighbour.
        let mut keys = Vec::new();
        let mut want = vec![BTreeSet::new(); kinds.len()];
        for n in 1..64usize {
            for t in tenants {
                let tenant = format!("{t}{n}");
                for (i, k) in kinds.iter().enumerate() {
                    if n & (1 << i) != 0 {
                        keys.push(format!("s/{tenant}/{k}/x"));
                        keys.push(format!("s/{tenant}/{k}/y/z:1"));
                        want[i].insert(tenant.clone());
                    }
                }
            }
        }
        // Other scopes, whose names begin with this one's or sort beside it.
        for other in ["s-2", "s2", "r", "s.x"] {
            keys.push(format!("{other}/elsewhere/job/x"));
        }
        let refs: Vec<&str> = keys.iter().map(String::as_str).collect();
        for stutters in [false, true] {
            for (i, kind) in kinds.iter().enumerate() {
                for page in [1, 7, 500] {
                    let store = Keys {
                        stutters,
                        ..Keys::new(&refs)
                    };
                    let (found, _) = all(&of(kind, ""), &store, page).await;
                    let set: BTreeSet<String> = found.iter().cloned().collect();
                    assert_eq!(set.len(), found.len(), "{kind}: a tenant named twice");
                    assert_eq!(set, want[i], "{kind}, pages of {page}");
                }
            }
        }
    }

    #[tokio::test]
    async fn the_cost_is_of_the_tenants_and_not_of_the_items() {
        let mut keys = Vec::new();
        for t in ["a", "b", "c"] {
            for k in ["aa", "job", "zz"] {
                for i in 0..500 {
                    keys.push(format!("s/{t}/{k}/{i}"));
                }
            }
        }
        let refs: Vec<&str> = keys.iter().map(String::as_str).collect();
        let store = Keys::new(&refs);
        let (found, _) = all(&of("job", ""), &store, 500).await;
        assert_eq!(found, ["a", "b", "c"]);
        assert_eq!(
            store.asked(),
            [
                "", "s/a/job/", "s/a/~", "s/b/job/", "s/b/~", "s/c/job/", "s/c/~"
            ]
        );
    }

    #[tokio::test]
    async fn items_with_no_tenant() {
        let store = Keys::new(&["s/-/job/x", "s/a/job/x"]);
        let mut w = of("job", "");
        // A kind of a tenant has no such items; one left by an earlier declaration is no tenant.
        assert_eq!(all(&w, &store, 10).await.0, ["a"]);
        w.untenanted = true;
        assert_eq!(all(&w, &store, 10).await.0, ["", "a"]);
    }

    #[tokio::test]
    async fn the_callers_own_ids_only() {
        let store = Keys::new(&[
            "s/a/job/al/x",
            "s/a/job/alice2/x",
            "s/b/job/alice/x",
            "s/c/job/bob/x",
            "s/d/job/aa/x",
            "s/d/job/alice/x",
            "s/e/job/alice",
        ]);
        let own = of("job", "alice/");
        assert_eq!(all(&own, &store, 1).await.0, ["b", "d"]);
        assert_eq!(all(&own, &store, 10).await.0, ["b", "d"]);
    }

    /// Many tenants without the kind: a call ends after its steps, with no tenant and a position that goes on.
    #[tokio::test]
    async fn a_call_is_bounded() {
        let mut keys: Vec<String> = (0..STEPS_MAX * 2)
            .map(|i| format!("s/t{i:05}/zz/x"))
            .collect();
        keys.push("s/z/job/x".into());
        let refs: Vec<&str> = keys.iter().map(String::as_str).collect();
        let store = Keys::new(&refs);
        let w = of("job", "");
        let r = w.run(&store, Vec::new(), 500).await.unwrap();
        assert_eq!(store.asked().len(), STEPS_MAX);
        assert!(r.tenants.is_empty() && r.at.is_some());
        assert_eq!(all(&w, &store, 500).await, (vec!["z".to_owned()], 3));
    }

    /// The longest names: a prefix with no room for an id is never sent, and the tenant is passed.
    #[tokio::test]
    async fn the_longest_names() {
        let (t, k) = ("t".repeat(128), "k".repeat(128));
        let caller = format!("{}/", "c".repeat(128));
        let store = Keys::new(&[&format!("s/{t}/a/x"), "s/u/a/x"]);
        assert!(all(&of(&k, &caller), &store, 10).await.0.is_empty());
        assert!(store.asked().iter().all(|p| p.len() < ADDRESS_MAX));
    }

    /// A store out of its contract ends the walk with an error: a key that goes back or stands still, a key of another scope, one that is
    /// no address, an empty page that goes nowhere.
    #[tokio::test]
    async fn a_store_that_does_not_go_forward() {
        for (key, next) in [
            ("s/a/job/x", "s/a/job/x"),
            ("s2/a/job/x", "s2/a/job/x"),
            ("s/a", "s/a"),
            ("s/A/job/x", "s/A/job/x"),
            ("s/a/~~/x", "s/a/~~/x"),
            ("", "s/a/job/x"),
            ("", "t/a"),
        ] {
            let store = Keys {
                always: Some(page(key, next)),
                ..Keys::default()
            };
            let r = of("job", "").run(&store, Vec::new(), 500).await;
            assert_eq!(r, Err(StoreError::Unavailable), "{key:?} then {next:?}");
            assert!(store.asked().len() <= 2);
        }
    }

    #[test]
    fn a_token_is_sealed_and_bound() {
        let t = Tokens::new();
        let (b, at) = ([7u8; 16], b"s/hidden-tenant/~");
        let token = t.seal(&b, 100, at).unwrap();
        assert_eq!(t.open(&b, 99, &token).as_deref(), Some(&at[..]));
        // Its time, its query and caller, and the instance that made it.
        assert_eq!(t.open(&b, 100, &token), None);
        assert_eq!(t.open(&[8; 16], 99, &token), None);
        assert_eq!(Tokens::new().open(&b, 99, &token), None);
        // It does not show the position, and no changed byte of it opens.
        let raw = URL_SAFE_NO_PAD.decode(&token).unwrap();
        assert!(!raw.windows(6).any(|w| w == b"hidden"));
        for i in 0..raw.len() {
            let mut bad = raw.clone();
            bad[i] ^= 1;
            assert_eq!(t.open(&b, 99, &URL_SAFE_NO_PAD.encode(bad)), None, "{i}");
        }
        for bad in ["", "Ag", "not a token", &token[..token.len() - 4]] {
            assert_eq!(t.open(&b, 99, bad), None, "{bad:?}");
        }
    }
}
