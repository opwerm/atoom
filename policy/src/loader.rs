//! The loader (record 0019, "The loading rules", as record 0052 left them): the cold start, the atomic swap, the last good set and the
//! refresh over the source port. The document is the plain bundle its source serves: no signature, no publisher and no `seq` floor.

use std::fmt;
use std::sync::{Arc, RwLock};
use std::time::{Duration, SystemTime};

use atoom_common::age::Moment;
use atoom_socket::{Client, Transport};
use atoom_source::atoom::source::v1alpha1::{
    CapabilitiesRequest, ReadRequest, SourceServiceClient, SourceWatchRequest, Watch,
};
use atoom_strictjson::{Json, get, parse};
use aws_lc_rs::digest;
use connectrpc::ConnectError;
use tokio::sync::watch;

use crate::bundle::Fault;
use crate::set::{Set, resolve};

/// The name the bundle is read by through the source port (the file driver serves it from `policy-bundle.jws`, a file name it keeps;
/// the bytes are the plain bundle).
pub const DEFAULT_NAME: &str = "policy-bundle";
/// The largest document a loader reads: 3 MiB (record 0019).
pub const MAX_DOCUMENT: usize = 3 << 20;
/// The least time between two reads of the source by [`Loader::run`].
pub const DEFAULT_MIN_INTERVAL: Duration = Duration::from_secs(1);
/// How often [`Loader::run`] reads a POLL source that gives no `poll_after`, and a NOTIFY source while its watch cannot be opened.
pub const DEFAULT_POLL_EVERY: Duration = Duration::from_secs(30);
/// The bound of one call to the source.
const READ_TIMEOUT: Duration = Duration::from_secs(10);
/// The longest a caller of [`Loader::reload_if_due`] waits for a pass: the read and a second more.
const WAIT_FOR_PASS: Duration = READ_TIMEOUT.saturating_add(Duration::from_secs(1));

/// A hook the host gives to hear of the start and of every reload that is not [`Pass::Unchanged`], for its audit record.
pub type OnReload = Arc<dyn Fn(&Outcome) + Send + Sync>;

/// What a host gives the loader. The document is the plain bundle its source serves (record 0052): a host names no keys, and trusts the
/// document by who may write the source and which workload may read it.
#[derive(Clone)]
pub struct Options {
    /// The client of the source port that serves the bundle.
    pub source: Client,
    /// The name the bundle is read by.
    pub name: String,
    /// The program's own schema, in the Cedar schema syntax: the entity types, actions and fields that it gives a decision. The document
    /// then holds policies only, a schema in it is not used, and a policy that reads or tests a field that is not in this schema is
    /// refused ([`Set::compile_with`]). `None`: the document brings the schema.
    pub schema: Option<String>,
    /// The least time between two reads by [`Loader::run`].
    pub min_interval: Duration,
    /// See [`DEFAULT_POLL_EVERY`].
    pub poll_every: Duration,
    /// Told the outcome of the start and of every reload that is not unchanged.
    pub on_reload: Option<OnReload>,
}

impl Options {
    /// The options with the defaults: the name `policy-bundle`, a minimum interval of a second.
    #[must_use]
    pub fn new(source: Client) -> Self {
        Self {
            source,
            name: DEFAULT_NAME.to_owned(),
            schema: None,
            min_interval: DEFAULT_MIN_INTERVAL,
            poll_every: DEFAULT_POLL_EVERY,
            on_reload: None,
        }
    }
}

/// What one pass of the loader did.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Pass {
    /// A new set is in force.
    Applied,
    /// The source has the version in force, or a document with the digest in force.
    Unchanged,
    /// The document or the bundle was refused; the set in force stays.
    Rejected,
    /// The source could not be read; the set in force stays.
    Unavailable,
}

/// Why a pass did not apply a set.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum LoadError {
    /// The source could not be read, or answered unchanged with nothing in force.
    Unavailable(String),
    /// The document is a signed one (a JWS): a loader reads the bundle payload itself, so a source that still serves a JWS is found
    /// at the first read (record 0052).
    NotPlain,
    /// The document is larger than [`MAX_DOCUMENT`].
    TooLarge,
    /// The bundle was refused.
    Bundle(Fault),
    /// [`Options::schema`], the program's own, is not a schema.
    Schema(Fault),
    /// The first load found no valid set: the document that was read, by its name in the source, and why. Only [`Loader::start`]
    /// returns it; a later pass gives the reason alone.
    Start {
        document: String,
        why: Box<LoadError>,
    },
}

impl fmt::Display for LoadError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Unavailable(why) => write!(f, "the source could not be read: {why}"),
            Self::NotPlain => f.write_str(
                "not a plain document: it is a signed document (a JWS), and the loader reads the bundle payload itself",
            ),
            Self::TooLarge => f.write_str("the document is larger than the bound"),
            Self::Bundle(b) => b.fmt(f),
            Self::Schema(b) => write!(f, "the schema of the program: {}", b.rule),
            Self::Start { document, why } => write!(
                f,
                "no valid policy set at start: the document {document:?}: {why}"
            ),
        }
    }
}

impl std::error::Error for LoadError {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Self::Start { why, .. } => Some(&**why),
            _ => None,
        }
    }
}

/// The result of one pass, the digest of the set in force after it, and the error of a rejected or unavailable pass.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Outcome {
    pub pass: Pass,
    pub digest: String,
    pub error: Option<LoadError>,
}

/// Since when the set in force is an older one, and the last reason. The reason names an id or a field of the document, never a value of a
/// request.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Behind {
    pub since: SystemTime,
    pub why: LoadError,
}

/// What one pass keeps between passes.
struct Held {
    version: String,
    digest: [u8; 48],
    poll_after: Option<Duration>,
    /// When `run` read last.
    last: Option<Moment>,
    refused: Option<Refused>,
}

impl Held {
    fn new() -> Self {
        Self {
            version: String::new(),
            digest: [0; 48],
            poll_after: None,
            last: None,
            refused: None,
        }
    }
}

/// When the source was asked last, for [`Loader::reload_if_due`].
#[derive(Clone, Copy)]
struct Checked {
    /// When the last pass began.
    tried: Moment,
    /// When the last pass that was applied or unchanged began.
    checked: Moment,
    /// The source's `poll_after`, as of the last pass.
    after: Option<Duration>,
}

impl Checked {
    fn is_due(&self, now: Moment, poll_every: Duration, min_interval: Duration) -> bool {
        let every = self
            .after
            .filter(|d| !d.is_zero())
            .unwrap_or(poll_every)
            .max(min_interval);
        now.age_of(self.checked) > every && now.age_of(self.tried) >= min_interval
    }
}

/// What is left of the pause between two reads of `run`.
fn pause_left(last: Option<Moment>, now: Moment, min_interval: Duration) -> Duration {
    last.map_or(Duration::ZERO, |l| {
        min_interval.saturating_sub(now.age_of(l))
    })
}

/// Keeps the set of one bundle in force, by the loading rules of record 0019.
pub struct Loader {
    inner: Arc<Inner>,
}

/// What the loader shares with the pass that [`Loader::reload_if_due`] makes in a task of its own.
struct Inner {
    opts: Options,
    current: RwLock<Arc<Set>>,
    held: tokio::sync::Mutex<Held>,
    behind: RwLock<Option<Behind>>,
    checked: RwLock<Checked>,
    /// The last pass of [`Loader::reload_if_due`]: its outcome, once it is there. It runs while there is none and its sender lives.
    running: std::sync::Mutex<Option<watch::Receiver<Option<Outcome>>>>,
}

impl Inner {
    fn current(&self) -> Arc<Set> {
        self.current
            .read()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
            .clone()
    }

    /// [`Loader::reload`]. With `quiet`, a document that was refused less than a poll time ago is not compiled and reported again.
    async fn pass_and_report(&self, quiet: bool) -> Outcome {
        let mut held = self.held.lock().await;
        let current = self.current();
        let began = Moment::now();
        let mut repeat = false;
        let (p, error) = match pass(&self.opts, &mut held, Some(&current), quiet).await {
            Step::Repeat(e) => {
                repeat = true;
                (Pass::Rejected, Some(e))
            }
            Step::Apply(s) => {
                *self
                    .current
                    .write()
                    .unwrap_or_else(std::sync::PoisonError::into_inner) = s;
                (Pass::Applied, None)
            }
            Step::Unchanged => (Pass::Unchanged, None),
            Step::Fail(p, e) => (p, Some(e)),
        };
        {
            let mut c = self
                .checked
                .write()
                .unwrap_or_else(std::sync::PoisonError::into_inner);
            c.tried = began;
            c.after = held.poll_after;
            if error.is_none() {
                c.checked = began;
                held.refused = None;
            }
        }
        {
            let mut behind = self
                .behind
                .write()
                .unwrap_or_else(std::sync::PoisonError::into_inner);
            *behind = error.clone().map(|why| Behind {
                since: behind.as_ref().map_or_else(SystemTime::now, |b| b.since),
                why,
            });
        }
        let now = self.current();
        let out = Outcome {
            pass: p,
            digest: now.digest().to_owned(),
            error,
        };
        if p != Pass::Unchanged
            && !repeat
            && let Some(hook) = &self.opts.on_reload
        {
            hook(&out);
        }
        out
    }
}

impl fmt::Debug for Loader {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("Loader")
            .field("name", &self.inner.opts.name)
            .field("current", &*self.current())
            .finish_non_exhaustive()
    }
}

fn rpc(c: &Client) -> SourceServiceClient<Transport> {
    SourceServiceClient::new(c.transport(), c.config())
}

/// The result of a pass, before it is reported.
enum Step {
    Apply(Arc<Set>),
    Unchanged,
    Fail(Pass, LoadError),
    /// The document of the last refusal, told less than a poll time ago and not compiled again; only a quiet pass answers so.
    Repeat(LoadError),
}

/// The last document that was refused: its digest, when it was reported, and why.
struct Refused {
    sum: [u8; 48],
    at: Moment,
    why: LoadError,
}

async fn pass(opts: &Options, held: &mut Held, current: Option<&Arc<Set>>, quiet: bool) -> Step {
    let read = tokio::time::timeout(
        READ_TIMEOUT,
        rpc(&opts.source).read(ReadRequest {
            name: opts.name.clone(),
            if_none_match: held.version.clone(),
            ..ReadRequest::default()
        }),
    )
    .await;
    let r = match read {
        Err(_) => {
            return Step::Fail(
                Pass::Unavailable,
                LoadError::Unavailable("no answer".into()),
            );
        }
        Ok(Err(e)) => {
            return Step::Fail(Pass::Unavailable, LoadError::Unavailable(e.to_string()));
        }
        Ok(Ok(r)) => r.into_owned(),
    };
    if let Some(d) = r.poll_after.as_option() {
        held.poll_after = u64::try_from(d.seconds)
            .ok()
            .map(|s| Duration::new(s, u32::try_from(d.nanos).unwrap_or(0)));
    }
    if r.unchanged {
        return if current.is_some() {
            Step::Unchanged
        } else {
            Step::Fail(
                Pass::Unavailable,
                LoadError::Unavailable(
                    "the source answered unchanged with nothing in force".into(),
                ),
            )
        };
    }
    let mut seen = [0u8; 48];
    seen.copy_from_slice(digest::digest(&digest::SHA384, &r.data).as_ref());
    let every = held
        .poll_after
        .filter(|d| !d.is_zero())
        .unwrap_or(opts.poll_every);
    let now = Moment::now();
    if quiet
        && let Some(last) = &held.refused
        && last.sum == seen
        && now.age_of(last.at) < every
    {
        return Step::Repeat(last.why.clone());
    }
    let refuse = |held: &mut Held, why: LoadError| {
        held.refused = Some(Refused {
            sum: seen,
            at: now,
            why: why.clone(),
        });
        Step::Fail(Pass::Rejected, why)
    };
    let sum = match read_document(&r.data) {
        Ok(sum) => sum,
        Err(e) => return refuse(held, e),
    };
    // There is no seq floor (record 0052): a document with the digest in force is the same, and any other valid one replaces the set,
    // an earlier one included.
    if current.is_some() && sum == held.digest {
        held.version = r.version;
        return Step::Unchanged;
    }
    match Set::from_document(&r.data, &sum, opts.schema.as_deref()) {
        Ok(s) => {
            held.version = r.version;
            held.digest = sum;
            Step::Apply(Arc::new(s))
        }
        Err(f) => refuse(held, LoadError::Bundle(f)),
    }
}

/// Checks the bound and refuses a JWS, and gives the digest of the bytes: the SHA-384 that `sha384sum` gives. The bytes are
/// [`crate::Bundle::parse`]'s.
fn read_document(doc: &[u8]) -> Result<[u8; 48], LoadError> {
    if doc.len() > MAX_DOCUMENT {
        return Err(LoadError::TooLarge);
    }
    // A JWS in the general serialisation has a payload string and a signatures list; a bundle has neither member.
    if let Some(Json::Obj(m)) = parse(doc)
        && matches!(get(&m, "payload"), Some(Json::Str(_)))
        && matches!(get(&m, "signatures"), Some(Json::Arr(_)))
    {
        return Err(LoadError::NotPlain);
    }
    let mut sum = [0u8; 48];
    sum.copy_from_slice(digest::digest(&digest::SHA384, doc).as_ref());
    Ok(sum)
}

impl Loader {
    /// Reads and compiles the bundle once: the cold start.
    ///
    /// # Errors
    ///
    /// The reason when there is no valid set: a host does not start without one.
    pub async fn start(opts: Options) -> Result<Self, LoadError> {
        if let Some(schema) = &opts.schema {
            resolve(schema).map_err(LoadError::Schema)?;
        }
        let mut held = Held::new();
        let began = Moment::now();
        let refused = |why| LoadError::Start {
            document: opts.name.clone(),
            why: Box::new(why),
        };
        let set = match pass(&opts, &mut held, None, false).await {
            Step::Apply(s) => s,
            Step::Fail(_, e) | Step::Repeat(e) => return Err(refused(e)),
            Step::Unchanged => {
                return Err(refused(LoadError::Unavailable(
                    "the source answered unchanged with nothing in force".into(),
                )));
            }
        };
        if let Some(hook) = &opts.on_reload {
            hook(&Outcome {
                pass: Pass::Applied,
                digest: set.digest().to_owned(),
                error: None,
            });
        }
        let checked = Checked {
            tried: began,
            checked: began,
            after: held.poll_after,
        };
        Ok(Self {
            inner: Arc::new(Inner {
                opts,
                checked: RwLock::new(checked),
                running: std::sync::Mutex::new(None),
                current: RwLock::new(set),
                held: tokio::sync::Mutex::new(held),
                behind: RwLock::new(None),
            }),
        })
    }

    /// The set in force.
    #[must_use]
    pub fn current(&self) -> Arc<Set> {
        self.inner.current()
    }

    /// Since when the set in force is an older one, because the source could not be read or its document was refused; `None` while it is
    /// the one that the source serves. It is for an alert and does not wait for a pass: `on_reload` alone does not say when a refused
    /// document was put back to the one in force.
    #[must_use]
    pub fn behind(&self) -> Option<Behind> {
        self.inner
            .behind
            .read()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
            .clone()
    }

    /// One pass: read the source with the version label in force, read the document, compile, and swap the set in, or keep the set in
    /// force. [`Loader::run`] calls it.
    pub async fn reload(&self) -> Outcome {
        self.inner.pass_and_report(false).await
    }

    /// Makes one pass ([`Loader::reload`]) when the last check that succeeded is older than the time between two polls (the source's
    /// `poll_after`, else `poll_every`), and gives its outcome; `None` when none was due. A host whose process can stand still, such as
    /// an AWS Lambda function, calls it at the start of each invocation, before it decides: the timer of [`Loader::run`] does not
    /// advance while the process is frozen, and a decision does no I/O, so it cannot do this itself. The age is by the longer of the
    /// monotonic and the wall clock.
    ///
    /// A document that was refused is read again at each call that is due, so that a changed one is taken at once; the same one is
    /// compiled and reported (`on_reload`) once in the time between two polls.
    ///
    /// Callers that come while such a pass runs get its outcome, a failure too, and make none of their own. The pass runs in a task of
    /// its own, so a caller that goes away does not end it. A pass that fails keeps the set in force, and the next one is made at the
    /// earliest `min_interval` later. A pass whose runtime was dropped counts as none, and the next call makes its own. A caller waits no
    /// longer than a read may take and a second more, then answers [`Pass::Unavailable`].
    pub async fn reload_if_due(&self) -> Option<Outcome> {
        let (mut rx, mine) = {
            let mut running = self
                .inner
                .running
                .lock()
                .unwrap_or_else(std::sync::PoisonError::into_inner);
            // A pass that ended has its outcome; one that will never end has lost its sender.
            if let Some(rx) = running
                .as_ref()
                .filter(|rx| rx.borrow().is_none() && rx.has_changed().is_ok())
            {
                (rx.clone(), None)
            } else {
                let checked = *self
                    .inner
                    .checked
                    .read()
                    .unwrap_or_else(std::sync::PoisonError::into_inner);
                let opts = &self.inner.opts;
                if !checked.is_due(Moment::now(), opts.poll_every, opts.min_interval) {
                    return None;
                }
                let (tx, rx) = watch::channel(None);
                *running = Some(rx.clone());
                (rx, Some(tx))
            }
        };
        // Outside the lock: a runtime that is shutting down drops the task inside `spawn`.
        if let Some(tx) = mine {
            let inner = self.inner.clone();
            tokio::spawn(async move {
                let _ = tx.send(Some(inner.pass_and_report(true).await));
            });
        }
        if let Ok(Ok(out)) = tokio::time::timeout(WAIT_FOR_PASS, rx.wait_for(Option::is_some)).await
        {
            return out.clone();
        }
        // No outcome: the task was dropped, a hook panicked, or its runtime is not driven.
        Some(Outcome {
            pass: Pass::Unavailable,
            digest: self.current().digest().to_owned(),
            error: Some(LoadError::Unavailable("the pass did not finish".into())),
        })
    }

    /// Waits until the minimum interval has passed since the last read by `run`, then reloads.
    async fn throttled(&self) {
        let wait = {
            let held = self.inner.held.lock().await;
            pause_left(held.last, Moment::now(), self.inner.opts.min_interval)
        };
        if !wait.is_zero() {
            tokio::time::sleep(wait).await;
        }
        self.inner.held.lock().await.last = Some(Moment::now());
        self.reload().await;
    }

    /// Keeps the set current, as the source says it can: NOTIFY, a watch of the name and a read after each message; POLL, a read after
    /// `poll_after`; NONE, nothing (a Lambda layer does not change), and it returns at once. Two reads are at least the minimum interval
    /// apart. A failed read or a refused document keeps the set in force. Otherwise it runs until its future is dropped.
    ///
    /// # Errors
    ///
    /// The error of the `Capabilities` call.
    pub async fn run(&self) -> Result<(), ConnectError> {
        let caps = rpc(&self.inner.opts.source)
            .capabilities(CapabilitiesRequest::default())
            .await?
            .into_owned();
        match caps.watch.as_known() {
            Some(Watch::NONE) => Ok(()),
            Some(Watch::NOTIFY) => {
                self.run_watch().await;
                Ok(())
            }
            _ => {
                self.run_poll().await;
                Ok(())
            }
        }
    }

    async fn run_poll(&self) {
        loop {
            let after = self.inner.held.lock().await.poll_after;
            let wait = after
                .filter(|d| !d.is_zero())
                .unwrap_or(self.inner.opts.poll_every)
                .max(self.inner.opts.min_interval);
            tokio::time::sleep(wait).await;
            self.throttled().await;
        }
    }

    async fn run_watch(&self) {
        loop {
            let opened = rpc(&self.inner.opts.source)
                .watch(SourceWatchRequest {
                    name: self.inner.opts.name.clone(),
                    ..SourceWatchRequest::default()
                })
                .await;
            let Ok(mut stream) = opened else {
                // The watch cannot be opened: read on a timer until it can.
                tokio::time::sleep(self.inner.opts.poll_every).await;
                self.throttled().await;
                continue;
            };
            // A change may have come between the last read and the opening of the watch.
            self.throttled().await;
            while let Ok(Some(_)) = stream.message().await {
                self.throttled().await;
            }
            tokio::time::sleep(self.inner.opts.min_interval).await;
        }
    }
}

#[cfg(test)]
mod age_tests {
    use std::sync::atomic::{AtomicUsize, Ordering::SeqCst};

    use atoom_source::atoom::source::v1alpha1::{
        CapabilitiesResponse, ReadResponse, SourceService, SourceServiceExt, SourceWatchResponse,
    };
    use connectrpc::{
        RequestContext, Response, Router, ServiceRequest, ServiceResult, ServiceStream,
    };

    use super::*;

    const HOUR: Duration = Duration::from_secs(3600);

    fn wall_moved(by: Duration, back: bool) -> Moment {
        let now = Moment::now();
        Moment {
            wall: if back { now.wall - by } else { now.wall + by },
            ..now
        }
    }

    /// A source with one document, which the test replaces.
    #[derive(Clone)]
    struct Fake(
        Arc<std::sync::Mutex<(Vec<u8>, u64)>>,
        Arc<AtomicUsize>,
        /// `Some`: a read takes 200 ms, and fails when it is `true`.
        Arc<std::sync::Mutex<Option<bool>>>,
    );

    #[allow(refining_impl_trait)]
    impl SourceService for Fake {
        async fn capabilities(
            &self,
            _ctx: RequestContext,
            _r: ServiceRequest<'_, CapabilitiesRequest>,
        ) -> ServiceResult<CapabilitiesResponse> {
            Response::ok(CapabilitiesResponse::default())
        }

        async fn read(
            &self,
            _ctx: RequestContext,
            _r: ServiceRequest<'_, ReadRequest>,
        ) -> ServiceResult<ReadResponse> {
            self.1.fetch_add(1, SeqCst);
            let slow = *self.2.lock().unwrap();
            if let Some(fail) = slow {
                tokio::time::sleep(Duration::from_millis(200)).await;
                if fail {
                    return Err(ConnectError::unavailable("down"));
                }
            }
            let held = self.0.lock().unwrap();
            Response::ok(ReadResponse {
                data: held.0.clone(),
                version: held.1.to_string(),
                ..ReadResponse::default()
            })
        }

        async fn watch(
            &self,
            _ctx: RequestContext,
            _r: ServiceRequest<'_, SourceWatchRequest>,
        ) -> ServiceResult<ServiceStream<SourceWatchResponse>> {
            Err(ConnectError::unimplemented("watch"))
        }
    }

    const GOOD: &[u8] = br#"{"schema":"entity User; entity Route; action \"GET\" appliesTo { principal: [User], resource: [Route] };","policies":{}}"#;

    fn fake() -> Fake {
        Fake(
            Arc::new(std::sync::Mutex::new((GOOD.to_vec(), 1))),
            Arc::default(),
            Arc::default(),
        )
    }

    /// A loader whose next `reload_if_due` makes a pass.
    async fn due(fake: &Fake) -> Loader {
        let router: Router = Arc::new(fake.clone()).register(Router::new());
        let l = Loader::start(Options::new(atoom_socket::in_process(router)))
            .await
            .unwrap();
        {
            let mut c = l.inner.checked.write().unwrap();
            c.checked.wall -= HOUR;
            c.tried.wall -= HOUR;
        }
        fake.1.store(0, SeqCst);
        l
    }

    #[tokio::test]
    async fn callers_of_one_moment_share_a_pass_that_fails() {
        let fake = fake();
        let l = due(&fake).await;
        *fake.2.lock().unwrap() = Some(true);
        let got = tokio::join!(
            l.reload_if_due(),
            l.reload_if_due(),
            l.reload_if_due(),
            l.reload_if_due(),
            l.reload_if_due()
        );
        assert_eq!(fake.1.load(SeqCst), 1, "one read");
        for out in [got.0, got.1, got.2, got.3, got.4] {
            assert_eq!(out.expect("that pass").pass, Pass::Unavailable);
        }
    }

    #[tokio::test]
    async fn a_pass_goes_on_when_its_first_caller_goes_away() {
        let fake = fake();
        let l = due(&fake).await;
        *fake.2.lock().unwrap() = Some(false);
        let first = tokio::time::timeout(Duration::from_millis(50), l.reload_if_due());
        let (first, second) = tokio::join!(first, l.reload_if_due());
        assert!(first.is_err(), "the first caller went away");
        assert_eq!(second.expect("that pass").pass, Pass::Unchanged);
        assert_eq!(fake.1.load(SeqCst), 1, "one read");
        assert!(l.reload_if_due().await.is_none(), "the pass is done");
    }

    fn runtime() -> tokio::runtime::Runtime {
        tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
    }

    /// A loader and a runtime on which one caller asked for a pass whose task never ran.
    fn a_pass_left_behind(fake: &Fake) -> (Loader, tokio::runtime::Runtime) {
        let first = runtime();
        let l = first.block_on(due(fake));
        first.block_on(async {
            let mut call = std::pin::pin!(l.reload_if_due());
            assert!(futures::poll!(&mut call).is_pending());
        });
        (l, first)
    }

    #[test]
    fn a_pass_of_a_runtime_that_is_gone_is_made_again() {
        let fake = fake();
        let (l, first) = a_pass_left_behind(&fake);
        drop(first);
        let out = runtime().block_on(l.reload_if_due()).expect("a pass");
        assert_eq!(out.pass, Pass::Unchanged);
        assert_eq!(fake.1.load(SeqCst), 1, "one read");
    }

    #[test]
    fn a_pass_of_a_runtime_that_is_not_driven_is_not_waited_for_without_end() {
        let fake = fake();
        let (l, first) = a_pass_left_behind(&fake);
        let second = runtime();
        second.block_on(async {
            tokio::time::pause();
            let began = tokio::time::Instant::now();
            let out = l.reload_if_due().await.expect("that pass");
            assert_eq!(out.pass, Pass::Unavailable);
            assert!(began.elapsed() < Duration::from_secs(60));
        });
        assert_eq!(fake.1.load(SeqCst), 0, "no read of its own");
        drop(first);
        let out = runtime().block_on(l.reload_if_due()).expect("a pass");
        assert_eq!(out.pass, Pass::Unchanged);
    }

    #[tokio::test]
    async fn a_refused_document_is_reported_once_in_a_poll_time() {
        let fake = fake();
        let told = Arc::new(AtomicUsize::new(0));
        let router: Router = Arc::new(fake.clone()).register(Router::new());
        let mut opts = Options::new(atoom_socket::in_process(router));
        let count = told.clone();
        opts.on_reload = Some(Arc::new(move |_| {
            count.fetch_add(1, SeqCst);
        }));
        let l = Loader::start(opts).await.unwrap();
        // The last good check was long ago by the wall clock, so that a pass is due.
        {
            let mut c = l.inner.checked.write().unwrap();
            c.checked.wall -= HOUR;
            c.tried.wall -= HOUR;
        }
        let call = async || {
            l.inner.checked.write().unwrap().tried.wall -= HOUR;
            l.reload_if_due().await.expect("a pass is due").pass
        };
        told.store(0, SeqCst);
        fake.0.lock().unwrap().0 = b"not a bundle".to_vec();
        for _ in 0..3 {
            assert_eq!(call().await, Pass::Rejected);
        }
        assert_eq!(told.load(SeqCst), 1, "the same document");
        fake.0.lock().unwrap().0 = b"another that is not one".to_vec();
        assert_eq!(call().await, Pass::Rejected);
        assert_eq!(told.load(SeqCst), 2, "a changed document");
        l.inner.held.lock().await.refused.as_mut().unwrap().at.wall -= HOUR;
        assert_eq!(call().await, Pass::Rejected);
        assert_eq!(told.load(SeqCst), 3, "a poll time later");
        assert_eq!(l.reload().await.pass, Pass::Rejected);
        assert_eq!(told.load(SeqCst), 4, "reload reports as it did");
    }

    #[test]
    fn a_check_is_due_by_either_clock() {
        let then = Moment::now();
        let c = Checked {
            tried: then,
            checked: then,
            after: None,
        };
        let (poll, min) = (Duration::from_secs(60), Duration::from_secs(1));
        assert!(!c.is_due(Moment::now(), poll, min), "normal life");
        assert!(c.is_due(wall_moved(HOUR, false), poll, min), "frozen");
        assert!(c.is_due(wall_moved(HOUR, true), poll, min), "set back");
    }

    #[test]
    fn the_pause_between_two_reads_ends_by_either_clock() {
        let last = Some(Moment::now());
        let min = Duration::from_secs(60);
        assert!(
            pause_left(last, Moment::now(), min) > min / 2,
            "normal life"
        );
        assert!(
            pause_left(last, wall_moved(HOUR, false), min).is_zero(),
            "frozen"
        );
        assert!(
            pause_left(last, wall_moved(HOUR, true), min).is_zero(),
            "set back"
        );
    }
}
