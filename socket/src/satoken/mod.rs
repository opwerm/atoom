//! Verifies projected Kubernetes ServiceAccount tokens in the process, against the key set of the cluster's issuer (record 0027): the
//! token check of the network listener, which [`TokenAuthenticator`](crate::TokenAuthenticator) hands to it. It is the Rust half of the
//! Go `socket/satoken`, with the same rules, words and limits.
//!
//! A token is accepted when, in this order: the `Authorization` header is `Bearer` and at most 16 KiB; the token is three parts of
//! strict base64url; its header is one strict JSON object with `alg` `RS256` or `ES256`, a `kid`, a `typ` absent or `JWT`, and none of
//! `crit`, `jku`, `jwk`, `x5u` and `x5c`; the key set has the `kid`, of the header's algorithm (an RSA key of 2048 bits or more); the
//! signature verifies; `iss` is the configured issuer; `aud` (a string or an array) holds the configured audience; the token has no
//! `nonce` and no `at_hash` (an ID token is not an access token: `claims`); `exp` and `iat` are present, `now < exp + skew`, `iat <= now + skew` and `exp - iat <=` the longest lifetime; `nbf`, when present, is `<= now + skew`;
//! `sub` is `system:serviceaccount:<namespace>:<name>` and agrees with the `kubernetes.io` claims; `kubernetes.io` holds the
//! namespace, the ServiceAccount's name and uid, and the pod's name and uid (the token is bound to a pod). The pod's liveness is not
//! checked: a token of a deleted pod is accepted until it expires.
//!
//! Every refusal is an [`Error`], a fixed word for the log (`missing`, `malformed`, `signature`, `kid`, `issuer`, `audience`,
//! `expired`, `not_yet_valid`, `lifetime`, `claims`, `keys`), never the token. `keys` means that the verifier holds no key set recent
//! enough to verify with.
//!
//! The key set is fetched in the background from the issuer's discovery document (or a configured URL), refreshed every 15 minutes
//! (or at the answer's `Cache-Control` `max-age`, when it is between 5 minutes and 24 hours), fetched again for an unknown kid at most
//! once per 30 seconds by one fetch that every waiting request shares, and kept for at most 24 hours when a refresh fails. The fetch
//! is https only and follows no redirect; the key endpoint may be on a loopback or private address (the API server of the cluster),
//! and never on an unspecified, multicast or link-local one, nor on one that embeds another IPv4 address. A key set of more than 64
//! entries, or with no usable key, is refused, and the last good one kept.
//!
//! A request looks at the age of the set too, by the wall clock as well, because the timer does not run in a frozen process. Past
//! twice the refresh interval it waits for a new set, at most 2 seconds: a key that the issuer took away can still be accepted until
//! the set is that old, and also after that while the issuer does not answer with a new set in that time, up to `keep_last_good`.
//!
//! While the set is that old the pause between two tries starts at 1 second and doubles. While the issuer was down the pause grows to
//! 30 seconds, so a key that was taken away can still be accepted for up to 30 seconds after the issuer answers again.

mod claims;
mod fetch;
mod json;
#[cfg(test)]
mod tests;

use std::collections::HashMap;
use std::fmt;
use std::path::PathBuf;
use std::sync::{Arc, Mutex, Weak};
use std::time::{Duration, SystemTime};

use atoom_common::age::Moment;
use base64::Engine as _;
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use futures::FutureExt as _;
use futures::future::{BoxFuture, Shared};

use claims::{ALG_ES256, ALG_RS256};

/// The refusal of a token: a fixed word for the log ([`Error::as_str`]).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
#[non_exhaustive]
pub enum Error {
    /// `missing`: no `Authorization` header.
    Missing,
    /// `malformed`: not `Bearer`, too large, not three parts of base64url, a header or claims that are no strict JSON object, a header
    /// outside the rule.
    Malformed,
    /// `kid`: the key set has no key of the kid and the algorithm, even after a fetch.
    Kid,
    /// `signature`: the signature does not verify.
    Signature,
    /// `issuer`: `iss` is not the configured issuer.
    Issuer,
    /// `audience`: `aud` does not hold the configured audience.
    Audience,
    /// `expired`: now is at or after `exp` + skew.
    Expired,
    /// `not_yet_valid`: `iat` or `nbf` after now + skew.
    NotYetValid,
    /// `lifetime`: `exp - iat` longer than the longest lifetime.
    Lifetime,
    /// `claims`: `exp` or `iat` missing, or `sub` and the `kubernetes.io` claims missing or disagreeing.
    Claims,
    /// `keys`: no key set recent enough to verify with.
    Keys,
}

impl Error {
    /// The word of the refusal.
    #[must_use]
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Missing => "missing",
            Self::Malformed => "malformed",
            Self::Kid => "kid",
            Self::Signature => "signature",
            Self::Issuer => "issuer",
            Self::Audience => "audience",
            Self::Expired => "expired",
            Self::NotYetValid => "not_yet_valid",
            Self::Lifetime => "lifetime",
            Self::Claims => "claims",
            Self::Keys => "keys",
        }
    }
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(self.as_str())
    }
}

impl std::error::Error for Error {}

/// The value of the `Authorization` header is at most this long.
pub const MAX_TOKEN_SIZE: usize = 16 << 10;
/// The clock skew allowed by default.
pub const DEFAULT_SKEW: Duration = Duration::from_secs(60);
/// The most that [`Options::skew`] may be.
pub const MAX_SKEW: Duration = Duration::from_secs(5 * 60);
/// The longest lifetime (`exp - iat`) accepted by default.
pub const DEFAULT_MAX_LIFETIME: Duration = Duration::from_secs(24 * 3600);
/// How long the last key set fetched is used when the fetches fail, by default.
pub const DEFAULT_KEEP_LAST_GOOD: Duration = Duration::from_secs(24 * 3600);
/// How often the key set is fetched, unless the answer's `max-age` says otherwise within [`MIN_MAX_AGE`] and [`MAX_MAX_AGE`].
pub const REFRESH_EVERY: Duration = Duration::from_secs(15 * 60);
/// The shortest `max-age` followed.
pub const MIN_MAX_AGE: Duration = Duration::from_secs(5 * 60);
/// The longest `max-age` followed.
pub const MAX_MAX_AGE: Duration = Duration::from_secs(24 * 3600);
/// An unknown kid makes at most one fetch in this interval.
pub const UNKNOWN_KID_EVERY: Duration = Duration::from_secs(30);
/// When a failed fetch is tried again by the background loop.
pub const RETRY_EVERY: Duration = Duration::from_secs(30);
/// The longest a request with a usable set waits for a refresh. It is shorter than [`FETCH_TIMEOUT`].
const DUE_WAIT: Duration = Duration::from_secs(2);
/// The first pause between two tries while a usable set is older than twice its refresh interval. It doubles after each try that
/// brought no set, up to [`RETRY_EVERY`].
const STALE_RETRY: Duration = Duration::from_secs(1);
/// The time one fetch may take (the discovery document and the key set together).
pub const FETCH_TIMEOUT: Duration = Duration::from_secs(10);
/// The largest discovery document or key set read.
pub const MAX_KEY_SET_SIZE: usize = 256 << 10;

/// The clock of a verifier.
pub type Clock = Arc<dyn Fn() -> SystemTime + Send + Sync>;

/// The configuration of a [`Verifier`].
#[derive(Clone)]
pub struct Options {
    /// The cluster's issuer, compared with `iss` as an exact string. Required. Without `jwks_url` it is an https URL, and the key set is
    /// found by its discovery document (`<issuer>/.well-known/openid-configuration`), whose `issuer` must be this one.
    pub issuer: String,
    /// The host's audience, one per service, which `aud` must hold. Required.
    pub audience: String,
    /// The https URL of the key set, in place of the issuer's discovery: the API server's own `/openid/v1/jwks` inside a cluster
    /// without egress.
    pub jwks_url: Option<String>,
    /// The PEM file of the CAs the key set's server is verified against (the cluster's CA file); `None` means the system's roots. It is
    /// read at each fetch.
    pub jwks_ca_file: Option<PathBuf>,
    /// A file whose content is sent as a bearer token with each fetch to the host of the configured source (`jwks_url`, or the issuer):
    /// the pod's own token, for a key set the API server serves to authenticated callers. It is read at each fetch.
    pub jwks_bearer_file: Option<PathBuf>,
    /// The clock skew allowed: zero means [`DEFAULT_SKEW`]; at most [`MAX_SKEW`].
    pub skew: Duration,
    /// The longest `exp - iat` accepted: zero means [`DEFAULT_MAX_LIFETIME`].
    pub max_lifetime: Duration,
    /// How long the last key set fetched is used while the fetches fail: zero means [`DEFAULT_KEEP_LAST_GOOD`].
    pub keep_last_good: Duration,
    /// The clock of the token checks, of the age of the key set and of the limit of fetches for an unknown kid; `None` means the
    /// system's clock.
    pub now: Option<Clock>,
}

impl fmt::Debug for Options {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("Options")
            .field("issuer", &self.issuer)
            .field("audience", &self.audience)
            .field("jwks_url", &self.jwks_url)
            .field("jwks_ca_file", &self.jwks_ca_file)
            .field("jwks_bearer_file", &self.jwks_bearer_file)
            .field("skew", &self.skew)
            .field("max_lifetime", &self.max_lifetime)
            .field("keep_last_good", &self.keep_last_good)
            .field("now", &self.now.as_ref().map(|_| ".."))
            .finish()
    }
}

impl Options {
    /// The options of a verifier of this issuer and audience, with every default.
    #[must_use]
    pub fn new(issuer: impl Into<String>, audience: impl Into<String>) -> Self {
        Self {
            issuer: issuer.into(),
            audience: audience.into(),
            jwks_url: None,
            jwks_ca_file: None,
            jwks_bearer_file: None,
            skew: Duration::ZERO,
            max_lifetime: Duration::ZERO,
            keep_last_good: Duration::ZERO,
            now: None,
        }
    }
}

/// What a verified token says.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Identity {
    /// The issuer, as configured.
    pub issuer: String,
    /// `kubernetes.io.namespace`.
    pub namespace: String,
    /// `kubernetes.io.serviceaccount.name`.
    pub service_account: String,
    /// `kubernetes.io.serviceaccount.uid`.
    pub service_account_uid: String,
    /// `kubernetes.io.pod.name`.
    pub pod: String,
    /// `kubernetes.io.pod.uid`.
    pub pod_uid: String,
    /// `kubernetes.io.node.name`, when the cluster sets it.
    pub node: Option<String>,
    /// `kubernetes.io.node.uid`, when the cluster sets it.
    pub node_uid: Option<String>,
    /// `jti`, when the cluster sets it.
    pub token_id: Option<String>,
    /// `exp`.
    pub expiry: SystemTime,
}

impl Default for Identity {
    fn default() -> Self {
        Self {
            issuer: String::new(),
            namespace: String::new(),
            service_account: String::new(),
            service_account_uid: String::new(),
            pod: String::new(),
            pod_uid: String::new(),
            node: None,
            node_uid: None,
            token_id: None,
            expiry: SystemTime::UNIX_EPOCH,
        }
    }
}

/// One key of the key set.
#[derive(Clone, Debug)]
pub(crate) enum PublicKey {
    /// RS256: the modulus and the exponent, big-endian.
    Rsa { n: Vec<u8>, e: Vec<u8> },
    /// ES256: the uncompressed P-256 point.
    Ec(Vec<u8>),
}

impl PublicKey {
    fn alg(&self) -> &'static str {
        match self {
            Self::Rsa { .. } => ALG_RS256,
            Self::Ec(_) => ALG_ES256,
        }
    }

    fn verify(&self, input: &[u8], sig: &[u8]) -> bool {
        use aws_lc_rs::signature;
        match self {
            Self::Rsa { n, e } => signature::RsaPublicKeyComponents { n, e }
                .verify(&signature::RSA_PKCS1_2048_8192_SHA256, input, sig)
                .is_ok(),
            Self::Ec(point) => {
                sig.len() == 64
                    && signature::UnparsedPublicKey::new(&signature::ECDSA_P256_SHA256_FIXED, point)
                        .verify(input, sig)
                        .is_ok()
            }
        }
    }
}

type Keys = HashMap<String, Vec<PublicKey>>;
type Inflight = Shared<BoxFuture<'static, ()>>;

/// The state of the key set.
struct State {
    keys: Option<Keys>,
    /// When the fetch of the keys that are held began.
    fetched: Moment,
    /// The refresh interval of the keys that are held.
    every: Duration,
    inflight: Option<Inflight>,
    /// When the last fetch began.
    last_attempt: Option<Moment>,
    last_kid_fetch: Option<Moment>,
    /// When the background loop fetches again.
    next: Duration,
    /// The wait that requests share for a set past twice its refresh interval.
    round: Option<Inflight>,
    /// When the last such wait that took [`STALE_RETRY`] or more ended without a new set.
    gave_up: Option<Moment>,
    /// The pause after the last try for a set past twice its refresh interval; zero after a good fetch.
    backoff: Duration,
}

struct Inner {
    o: Options,
    now: Clock,
    /// The host and port of the configured source, to which alone the bearer token goes.
    src_authority: String,
    state: Mutex<State>,
    task: Mutex<Option<tokio::task::JoinHandle<()>>>,
}

impl Drop for Inner {
    fn drop(&mut self) {
        if let Ok(mut t) = self.task.lock()
            && let Some(t) = t.take()
        {
            t.abort();
        }
    }
}

/// A verifier of the tokens of one issuer and one audience. Clones share the key set. The background fetches stop when the last clone
/// is dropped.
#[derive(Clone)]
pub struct Verifier {
    inner: Arc<Inner>,
}

impl fmt::Debug for Verifier {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("Verifier")
            .field("issuer", &self.inner.o.issuer)
            .field("audience", &self.inner.o.audience)
            .field("ready", &self.ready())
            .finish()
    }
}

/// The next refresh after a good fetch: at the answer's `max-age` when it is within [`MIN_MAX_AGE`] and [`MAX_MAX_AGE`], else
/// [`REFRESH_EVERY`].
pub(crate) fn next_refresh(max_age: Option<Duration>) -> Duration {
    match max_age {
        Some(d) if (MIN_MAX_AGE..=MAX_MAX_AGE).contains(&d) => d,
        _ => REFRESH_EVERY,
    }
}

impl Verifier {
    /// Checks the options and starts fetching the key set in the background, on the current Tokio runtime. Until the first key set is
    /// in, every token is refused with [`Error::Keys`]; [`Verifier::ready`] says when it is in.
    ///
    /// # Errors
    ///
    /// When an option is missing or out of its bounds, when the source of the key set is not an https URL, or when the CA file cannot
    /// be read.
    ///
    /// # Panics
    ///
    /// Outside a Tokio runtime.
    pub fn new(mut o: Options) -> anyhow::Result<Self> {
        if o.issuer.is_empty() {
            anyhow::bail!("satoken: an issuer is required");
        }
        if o.audience.is_empty() {
            anyhow::bail!("satoken: an audience is required");
        }
        if o.skew > MAX_SKEW {
            anyhow::bail!("satoken: the skew is from 0 to 5 minutes");
        }
        if o.skew.is_zero() {
            o.skew = DEFAULT_SKEW;
        }
        if o.max_lifetime.is_zero() {
            o.max_lifetime = DEFAULT_MAX_LIFETIME;
        }
        if o.keep_last_good.is_zero() {
            o.keep_last_good = DEFAULT_KEEP_LAST_GOOD;
        }
        let src = o.jwks_url.clone().unwrap_or_else(|| o.issuer.clone());
        let Some(authority) = fetch::https_authority(&src) else {
            if o.jwks_url.is_none() {
                anyhow::bail!(
                    "satoken: without a key-set URL the issuer is an https URL (its discovery document)"
                );
            }
            anyhow::bail!("satoken: the key-set URL is an https URL");
        };
        if let Some(ca) = &o.jwks_ca_file {
            fetch::roots_of(ca)?;
        }
        let now = o
            .now
            .clone()
            .unwrap_or_else(|| Arc::new(SystemTime::now) as Clock);
        let inner = Arc::new(Inner {
            o,
            now,
            src_authority: authority,
            state: Mutex::new(State {
                keys: None,
                fetched: Moment::of_wall(SystemTime::UNIX_EPOCH),
                every: REFRESH_EVERY,
                inflight: None,
                last_attempt: None,
                last_kid_fetch: None,
                next: REFRESH_EVERY,
                round: None,
                gave_up: None,
                backoff: Duration::ZERO,
            }),
            task: Mutex::new(None),
        });
        let task = tokio::spawn(run(Arc::downgrade(&inner)));
        *inner
            .task
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner) = Some(task);
        Ok(Self { inner })
    }

    /// Whether the verifier holds a key set recent enough to verify with: for the readiness of the host.
    #[must_use]
    pub fn ready(&self) -> bool {
        let s = self.inner.lock();
        self.inner.fresh(&s)
    }

    /// Reads the `Authorization` header of a request and verifies its bearer token.
    ///
    /// # Errors
    ///
    /// The refusal, as a fixed word.
    pub async fn verify(&self, headers: &http::HeaderMap) -> Result<Identity, Error> {
        let mut vals = headers.get_all(http::header::AUTHORIZATION).iter();
        let Some(v) = vals.next() else {
            return Err(Error::Missing);
        };
        if vals.next().is_some() || v.len() > MAX_TOKEN_SIZE {
            return Err(Error::Malformed);
        }
        let v = v.to_str().map_err(|_| Error::Malformed)?;
        let Some((scheme, token)) = v.split_once(' ') else {
            return Err(Error::Malformed);
        };
        if !scheme.eq_ignore_ascii_case("Bearer") {
            return Err(Error::Malformed);
        }
        self.verify_token(token).await
    }

    /// Verifies a token.
    ///
    /// # Errors
    ///
    /// The refusal, as a fixed word.
    pub async fn verify_token(&self, token: &str) -> Result<Identity, Error> {
        if token.len() > MAX_TOKEN_SIZE {
            return Err(Error::Malformed);
        }
        let parts: Vec<&str> = token.split('.').collect();
        let [h, c, s] = parts.as_slice() else {
            return Err(Error::Malformed);
        };
        let mut raw: [Vec<u8>; 3] = Default::default();
        for (i, p) in [h, c, s].into_iter().enumerate() {
            match URL_SAFE_NO_PAD.decode(p.as_bytes()) {
                Ok(b) if !b.is_empty() => raw[i] = b,
                _ => return Err(Error::Malformed),
            }
        }
        let (alg, kid) = claims::header(&raw[0])?;
        let key = self.key(&kid, alg).await?;
        let input = &token[..h.len() + 1 + c.len()];
        if !key.verify(input.as_bytes(), &raw[2]) {
            return Err(Error::Signature);
        }
        let o = &self.inner.o;
        claims::claims(
            &raw[1],
            &claims::Expect {
                issuer: &o.issuer,
                audience: &o.audience,
                now: (self.inner.now)(),
                skew: o.skew,
                max_lifetime: o.max_lifetime,
            },
        )
    }

    /// The key of kid and alg, fetching the key set once more when the kid is not known.
    ///
    /// A process that stood still did not run the timer of the background loop, so a request looks at the age of the set itself. A set
    /// that is due for its refresh starts one and is used meanwhile; past twice the refresh interval the request waits for it first, at
    /// most 2 seconds, and past `keep_last_good` it waits as long as the fetch may take.
    async fn key(&self, kid: &str, alg: &str) -> Result<PublicKey, Error> {
        let due = {
            let mut s = self.inner.lock();
            let now = self.inner.moment();
            let age = now.age_of(s.fetched);
            if s.keys.is_none() {
                None
            } else if age > self.inner.o.keep_last_good {
                due_fetch(&self.inner, &mut s, now)
            } else if age >= s.every {
                let fetch = due_fetch(&self.inner, &mut s, now);
                if age >= s.every * 2 {
                    round(&self.inner, &mut s, fetch, now)
                } else {
                    None
                }
            } else {
                None
            }
        };
        if let Some(due) = due {
            due.await;
            // A fetch that began before a freeze longer than the window brings a set that is past it already: ask once more.
            let again = {
                let mut s = self.inner.lock();
                if self.inner.fresh(&s) {
                    None
                } else {
                    let now = self.inner.moment();
                    due_fetch(&self.inner, &mut s, now)
                }
            };
            if let Some(again) = again {
                again.await;
            }
        }
        let wait = {
            let mut s = self.inner.lock();
            if !self.inner.fresh(&s) {
                return Err(Error::Keys);
            }
            if let Some(k) = lookup(&s, kid, alg) {
                return Ok(k);
            }
            if s.keys.as_ref().is_some_and(|k| k.contains_key(kid)) {
                // The kid is known with another algorithm: a fetch would not change that.
                return Err(Error::Kid);
            }
            let now = self.inner.moment();
            if let Some(f) = &s.inflight {
                f.clone()
            } else if s
                .last_kid_fetch
                .is_none_or(|t| now.age_of(t) >= UNKNOWN_KID_EVERY)
            {
                s.last_kid_fetch = Some(now);
                start_fetch(&self.inner, &mut s)
            } else {
                return Err(Error::Kid);
            }
        };
        wait.await;
        let s = self.inner.lock();
        if !self.inner.fresh(&s) {
            return Err(Error::Keys);
        }
        lookup(&s, kid, alg).ok_or(Error::Kid)
    }
}

fn lookup(s: &State, kid: &str, alg: &str) -> Option<PublicKey> {
    s.keys
        .as_ref()?
        .get(kid)?
        .iter()
        .find(|k| k.alg() == alg)
        .cloned()
}

impl Inner {
    fn lock(&self) -> std::sync::MutexGuard<'_, State> {
        self.state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
    }

    /// This moment: by both clocks, or by the host's clock alone when it gave one.
    fn moment(&self) -> Moment {
        match &self.o.now {
            Some(clock) => Moment::of_wall(clock()),
            None => Moment::now(),
        }
    }

    fn fresh(&self, s: &State) -> bool {
        s.keys.is_some() && self.moment().age_of(s.fetched) <= self.o.keep_last_good
    }
}

/// The fetch in flight, or a new one when the last began at least [`RETRY_EVERY`] ago; while a usable set is older than twice its
/// refresh interval, the pause is [`STALE_RETRY`], doubled after each try up to [`RETRY_EVERY`]. A good fetch, or no try for twice
/// [`RETRY_EVERY`] (a frozen process), starts the pauses anew. The state's lock is held.
fn due_fetch(inner: &Arc<Inner>, s: &mut State, now: Moment) -> Option<Inflight> {
    if let Some(f) = &s.inflight {
        return Some(f.clone());
    }
    let since = s.last_attempt.map_or(Duration::MAX, |t| now.age_of(t));
    if since >= RETRY_EVERY * 2 {
        s.backoff = Duration::ZERO;
    }
    let stale = inner.fresh(s) && now.age_of(s.fetched) >= s.every * 2;
    let pause = if stale {
        s.backoff.max(STALE_RETRY)
    } else {
        RETRY_EVERY
    };
    if since < pause {
        return None;
    }
    if stale {
        s.backoff = (s.backoff * 2).clamp(STALE_RETRY, RETRY_EVERY);
    }
    Some(start_fetch(inner, s))
}

/// The wait that a request joins when the set is past twice its refresh interval: none when there is no fetch to wait for, or a wait
/// that took [`STALE_RETRY`] or more ended without a new set less than [`RETRY_EVERY`] ago. The state's lock is held.
fn round(
    inner: &Arc<Inner>,
    s: &mut State,
    fetch: Option<Inflight>,
    now: Moment,
) -> Option<Inflight> {
    if let Some(r) = &s.round {
        return Some(r.clone());
    }
    let fetch = fetch?;
    if s.gave_up.is_some_and(|t| now.age_of(t) < RETRY_EVERY) {
        return None;
    }
    // Only the first try after a good fetch or after a freeze has a second one at once.
    let first = s.backoff <= STALE_RETRY;
    let inner = inner.clone();
    let handle = tokio::spawn(async move {
        let began = std::time::Instant::now();
        let _ = tokio::time::timeout(DUE_WAIT, async {
            fetch.await;
            // One more try at once: the fetch failed, as one may on the first use of the network after a freeze, or it began before
            // the freeze and brought a set that is old already. Each fetch makes a new connection.
            let again = {
                let mut s = inner.lock();
                if first && inner.moment().age_of(s.fetched) >= s.every * 2 {
                    Some(match &s.inflight {
                        Some(f) => f.clone(),
                        None => start_fetch(&inner, &mut s),
                    })
                } else {
                    None
                }
            };
            if let Some(f) = again {
                f.await;
            }
        })
        .await;
        let mut s = inner.lock();
        let now = inner.moment();
        if now.age_of(s.fetched) >= s.every * 2 && began.elapsed() >= STALE_RETRY {
            s.gave_up = Some(now);
        }
        s.round = None;
    });
    let f = async move {
        let _ = handle.await;
    }
    .boxed()
    .shared();
    s.round = Some(f.clone());
    Some(f)
}

/// Clears the fetch in flight when the task of the fetch ends, however it ends. One that ended without a result (a panic) is tried
/// again after [`RETRY_EVERY`].
struct ClearInflight(Arc<Inner>);

impl Drop for ClearInflight {
    fn drop(&mut self) {
        let mut s = self.0.lock();
        if std::thread::panicking() {
            s.next = RETRY_EVERY;
        }
        s.inflight = None;
    }
}

/// Starts one fetch, which every caller shares, and returns the future that is done when it is. The state's lock is held.
fn start_fetch(inner: &Arc<Inner>, s: &mut State) -> Inflight {
    let weak = Arc::downgrade(inner);
    let started = inner.moment();
    s.last_attempt = Some(started);
    let handle = tokio::spawn(async move {
        let Some(inner) = weak.upgrade() else { return };
        // The fetch is over however this task ends, a panic or an abort included: the next caller starts another.
        let _done = ClearInflight(inner.clone());
        let got = fetch::fetch(&inner.o, &inner.src_authority).await;
        let mut s = inner.lock();
        match got {
            Ok((keys, max_age)) => {
                s.keys = Some(keys);
                // The age of a set counts from when it was asked for: a fetch that was frozen half way does not bring a new one.
                s.fetched = started;
                s.next = next_refresh(max_age);
                s.every = s.next;
                // A set that came after a wait was given up may be old already: the next request waits for a newer one.
                s.gave_up = None;
                s.backoff = Duration::ZERO;
            }
            Err(e) => {
                s.next = RETRY_EVERY;
                tracing::warn!(issuer = %inner.o.issuer, error = %format!("{e:#}"), "satoken: the key set was not fetched; the last one is kept");
            }
        }
    });
    let f = async move {
        let _ = handle.await;
    }
    .boxed()
    .shared();
    s.inflight = Some(f.clone());
    f
}

/// Fetches the key set at the start and then at each refresh, until the verifier is dropped.
async fn run(weak: Weak<Inner>) {
    loop {
        let wait = {
            let Some(inner) = weak.upgrade() else { return };
            let mut s = inner.lock();
            match &s.inflight {
                Some(f) => f.clone(),
                None => start_fetch(&inner, &mut s),
            }
        };
        wait.await;
        let next = {
            let Some(inner) = weak.upgrade() else { return };
            inner.lock().next
        };
        tokio::time::sleep(next).await;
    }
}
