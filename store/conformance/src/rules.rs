//! The rules of the item contract that every engine applies in the same way, written once so that
//! the engines and the suite cannot drift apart (docs/store-port.md "The contract").
//!
//! The reasons are the ones of the closed list in docs/store-port.md "Refusals": a bad key or page token
//! is `invalid_argument` with `address`, a bad batch is `invalid_argument` with `batch`.

use atoom_common::refusal;
use buffa_types::google::protobuf::Timestamp;
use connectrpc::ConnectError;
use connectrpc::error::ErrorCode;
// The generated oneof of `Condition.expect` lives in the package's `__buffa::oneof` module.
use atoom_store::atoom::store::v1alpha1::__buffa::oneof::condition::Expect;
use atoom_store::atoom::store::v1alpha1::__buffa::oneof::export_response::Part;
use atoom_store::atoom::store::v1alpha1::{
    AddRequest, DriverItem, ExportBatch, ExportEnd, ExportGuarantee, ExportRequest, ExportResponse,
    ExportStart, RestoreOutcome, RestoreRequest, RestoreResponse, StoredItem, TransactRequest,
};
use atoom_store_export::Digest;
use connectrpc::ServiceStream;
use futures::{Stream, StreamExt};

/// The most items one page of `Query` holds (docs/store-port.md).
pub const MAX_PAGE: usize = 500;
/// The page size of a `Query` that names none.
pub const DEFAULT_PAGE: usize = 100;
/// The most operations (conditions, puts and deletes together) one `Transact` carries. A consumer
/// may refuse a batch of more than 64 operations; a driver is lenient to a limit of its own.
pub const MAX_OPS: usize = 256;
/// The longest key a driver takes (the address is at most 300 bytes in the consumer's address encoding).
pub const MAX_KEY: usize = 512;
/// The longest idempotency key of an `Add` (record 0044).
pub const MAX_IDEMPOTENCY_KEY: usize = 64;
/// The most items one `Restore` carries (docs/store-port.md "Restore").
pub const MAX_RESTORE: usize = 100;
/// The highest version a `Restore` takes: 2^62. Every engine keeps a version in a signed 64-bit integer and adds one to it at each
/// change, so an item restored at the end of that range could never be changed again.
pub const MAX_RESTORE_VERSION: u64 = 1 << 62;

/// A new epoch for a change log: a random nonzero value below 2^63, so it fits a signed 64-bit column and never equals
/// the 0 that means "no epoch" (docs/store-port.md "The contract"). Two logs share one with probability 2^-63. It is read
/// from the operating system's random generator, which every board and the local installation have.
///
/// # Errors
///
/// When the generator cannot be read: a log without an epoch is not made.
pub fn new_log_epoch() -> std::io::Result<u64> {
    use std::io::Read as _;
    let mut f = std::fs::File::open("/dev/urandom")?;
    loop {
        let mut b = [0u8; 8];
        f.read_exact(&mut b)?;
        let epoch = u64::from_be_bytes(b) >> 1;
        if epoch != 0 {
            return Ok(epoch);
        }
    }
}

/// A key is the address as text: printable ASCII without a space. A driver does not parse it into
/// kinds; it only needs a text it can order and take a prefix of byte by byte.
///
/// # Errors
///
/// `invalid_argument` with the reason `address` and `path` as the field path.
pub fn check_key(key: &[u8], path: &str) -> Result<(), ConnectError> {
    if key.is_empty() || key.len() > MAX_KEY || !key.iter().all(|b| (0x21..=0x7e).contains(b)) {
        return Err(refusal::new(ErrorCode::InvalidArgument, "address", path));
    }
    Ok(())
}

/// The page size of a `Query`: 0 is the default, more than [`MAX_PAGE`] is [`MAX_PAGE`].
///
/// # Errors
///
/// `invalid_argument` with the reason `argument` and the field path `page_size` for a negative
/// size, as every port refuses one.
pub fn page_size(n: i32) -> Result<usize, ConnectError> {
    match usize::try_from(n) {
        Ok(0) => Ok(DEFAULT_PAGE),
        Ok(n) => Ok(n.min(MAX_PAGE)),
        Err(_) => Err(refusal::new(
            ErrorCode::InvalidArgument,
            "argument",
            "page_size",
        )),
    }
}

/// A page token is a key under the prefix, of an item or not: the last key of the previous page is one.
///
/// # Errors
///
/// `invalid_argument` with the reason `address` and the field path `page_token`.
pub fn check_token(token: &[u8], prefix: &[u8]) -> Result<(), ConnectError> {
    if token.is_empty() {
        return Ok(());
    }
    check_key(token, "page_token")?;
    if !token.starts_with(prefix) {
        return Err(refusal::new(
            ErrorCode::InvalidArgument,
            "address",
            "page_token",
        ));
    }
    Ok(())
}

/// The smallest key that is greater than every key starting with `prefix`: the last byte plus one.
/// Keys are printable ASCII ([`check_key`]), so a prefix of those never ends in 0xff; `None` for
/// an empty prefix (no upper bound).
#[must_use]
pub fn prefix_successor(prefix: &[u8]) -> Option<Vec<u8>> {
    let (last, rest) = prefix.split_last()?;
    let mut end = rest.to_vec();
    end.push(last.saturating_add(1));
    Some(end)
}

/// Milliseconds since the epoch of a timestamp (the engines keep expiry in milliseconds).
#[must_use]
pub fn ts_to_ms(t: &Timestamp) -> i64 {
    t.seconds
        .saturating_mul(1000)
        .saturating_add(i64::from(t.nanos).div_euclid(1_000_000))
}

/// The timestamp of a number of milliseconds since the epoch.
#[must_use]
pub fn ms_to_ts(ms: i64) -> Timestamp {
    Timestamp {
        seconds: ms.div_euclid(1000),
        nanos: i32::try_from(ms.rem_euclid(1000) * 1_000_000).unwrap_or(0),
        ..Timestamp::default()
    }
}

/// The clock of an engine, in milliseconds since the epoch. An engine uses it only to compare
/// with an expiry that the consumer set; it never writes it into an item.
#[must_use]
pub fn now_ms() -> i64 {
    std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map_or(0, |d| i64::try_from(d.as_millis()).unwrap_or(i64::MAX))
}

/// What a condition expects of its key.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Expected {
    /// The key must not exist.
    Absent,
    /// The key must be at this version.
    Version(u64),
}

/// Checks a `Transact` request as an engine would before it touches the data, and returns what
/// each condition expects, in order.
///
/// # Errors
///
/// `invalid_argument` with `address` for a bad key, `batch` for too many operations, a condition
/// that expects nothing, a key written twice, or an index entry without a name.
pub fn check_transact(req: &TransactRequest) -> Result<Vec<Expected>, ConnectError> {
    let batch = |path: String| refusal::new(ErrorCode::InvalidArgument, "batch", &path);
    if req.conditions.len() + req.puts.len() + req.deletes.len() > MAX_OPS {
        return Err(batch("conditions".into()));
    }
    let mut expected = Vec::with_capacity(req.conditions.len());
    for (i, c) in req.conditions.iter().enumerate() {
        check_key(&c.key, &format!("conditions[{i}].key"))?;
        expected.push(match &c.expect {
            Some(Expect::Absent(true)) => Expected::Absent,
            Some(Expect::Version(v)) => Expected::Version(*v),
            // `absent: false` and no expectation say nothing a driver could enforce.
            _ => return Err(batch(format!("conditions[{i}].expect"))),
        });
    }
    let mut written = std::collections::BTreeSet::new();
    for (i, p) in req.puts.iter().enumerate() {
        check_key(&p.key, &format!("puts[{i}].key"))?;
        if !written.insert(p.key.as_slice()) {
            return Err(batch(format!("puts[{i}].key")));
        }
        for (j, e) in p.indexes.iter().enumerate() {
            if e.name.is_empty() {
                return Err(refusal::new(
                    ErrorCode::InvalidArgument,
                    "index",
                    &format!("puts[{i}].indexes[{j}].name"),
                ));
            }
        }
    }
    for (i, d) in req.deletes.iter().enumerate() {
        check_key(&d.key, &format!("deletes[{i}].key"))?;
        if !written.insert(d.key.as_slice()) {
            return Err(batch(format!("deletes[{i}].key")));
        }
    }
    Ok(expected)
}

/// Checks an `Add` request as an engine would before it touches the data, and returns the most the counter may hold before
/// the add: `ceiling - delta`. A counter above it is refused with [`ceiling_refusal`]; below 0, every add is. With `delta` at
/// least 1 and `ceiling` at least 0 the subtraction cannot overflow, and a counter at most that bound plus `delta` cannot either.
///
/// # Errors
///
/// `invalid_argument` with `address` for a bad key, with `counter` for a `delta` below 1 or a `ceiling` below 0 (the field
/// path names which), and with `idempotency_key` for a key that is not 1 to [`MAX_IDEMPOTENCY_KEY`] bytes of printable ASCII
/// without a space (an empty key is none).
pub fn check_add(req: &AddRequest) -> Result<i64, ConnectError> {
    check_key(&req.key, "key")?;
    check_idempotency_key(&req.idempotency_key)?;
    if req.delta < 1 {
        return Err(refusal::new(ErrorCode::InvalidArgument, "counter", "delta"));
    }
    if req.ceiling < 0 {
        return Err(refusal::new(
            ErrorCode::InvalidArgument,
            "counter",
            "ceiling",
        ));
    }
    Ok(req.ceiling - req.delta)
}

/// An idempotency key is empty (none) or 1 to [`MAX_IDEMPOTENCY_KEY`] bytes of printable ASCII without a space (record 0044).
///
/// # Errors
///
/// `invalid_argument` with the reason `idempotency_key` and the field path `idempotency_key`.
pub fn check_idempotency_key(key: &str) -> Result<(), ConnectError> {
    if key.len() > MAX_IDEMPOTENCY_KEY || !key.bytes().all(|b| (0x21..=0x7e).contains(&b)) {
        return Err(refusal::new(
            ErrorCode::InvalidArgument,
            "idempotency_key",
            "idempotency_key",
        ));
    }
    Ok(())
}

/// The refusal of an `Add` that names an idempotency key, of a driver that does not serve it (`Capabilities.counter_idempotent`
/// false): `unimplemented` with the reason `idempotency_key`. Nothing is written, and the add is never made as a plain one.
#[must_use]
pub fn idempotency_unimplemented() -> ConnectError {
    refusal::new(
        ErrorCode::Unimplemented,
        "idempotency_key",
        "idempotency_key",
    )
}

/// The refusal of an `Add` whose sum would pass its ceiling: `resource_exhausted` with the reason `ceiling`. Nothing is written.
#[must_use]
pub fn ceiling_refusal() -> ConnectError {
    refusal::new(ErrorCode::ResourceExhausted, "ceiling", "ceiling")
}

/// An item of a `Restore`, checked: the fields as an engine keeps them.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct RestoreItem {
    /// The key.
    pub key: Vec<u8>,
    /// The version the item is written at: 1 to [`MAX_RESTORE_VERSION`].
    pub version: u64,
    /// The value.
    pub value: Vec<u8>,
    /// The expiry in milliseconds since the epoch, or none.
    pub expires_ms: Option<i64>,
    /// Written with a change-log row.
    pub logged: bool,
    /// The index entries, sorted by name and value, without repeats: two items hold the same entries when these are equal.
    pub indexes: Vec<(String, Vec<u8>)>,
    /// The counter: 0 or more.
    pub counter: i64,
}

impl RestoreItem {
    /// Whether the item's expiry has passed, so that a `Restore` writes nothing.
    #[must_use]
    pub fn expired(&self, now: i64) -> bool {
        self.expires_ms.is_some_and(|e| e <= now)
    }
}

/// Checks a `Restore` request whole, as an engine does before it touches the data, and returns its items in order. An engine with a
/// limit of its own (the size of a value, say) checks that too before it writes anything.
///
/// # Errors
///
/// `invalid_argument` with `batch` for more than [`MAX_RESTORE`] items or a key given twice, `address` for a bad key, `version` for a
/// version of 0 or above [`MAX_RESTORE_VERSION`], `counter` for a counter below 0, and `index` for an index entry without a name.
pub fn check_restore(req: RestoreRequest) -> Result<Vec<RestoreItem>, ConnectError> {
    let invalid = |reason: &str, path: &str| refusal::new(ErrorCode::InvalidArgument, reason, path);
    if req.items.len() > MAX_RESTORE {
        return Err(invalid("batch", "items"));
    }
    let mut keys = std::collections::BTreeSet::new();
    let mut items = Vec::with_capacity(req.items.len());
    for (i, stored) in req.items.into_iter().enumerate() {
        let logged = stored.logged;
        // An item that is not there is one with an empty key, which is refused.
        let item: DriverItem = stored.item.into_option().unwrap_or_default();
        check_key(&item.key, &format!("items[{i}].item.key"))?;
        if !keys.insert(item.key.clone()) {
            return Err(invalid("batch", &format!("items[{i}].item.key")));
        }
        if item.version == 0 || item.version > MAX_RESTORE_VERSION {
            return Err(invalid("version", &format!("items[{i}].item.version")));
        }
        if item.counter < 0 {
            return Err(invalid("counter", &format!("items[{i}].item.counter")));
        }
        if let Some(j) = item.indexes.iter().position(|e| e.name.is_empty()) {
            return Err(invalid(
                "index",
                &format!("items[{i}].item.indexes[{j}].name"),
            ));
        }
        let expires_ms = item.expires_at.as_option().map(ts_to_ms);
        let mut indexes: Vec<(String, Vec<u8>)> = item
            .indexes
            .into_iter()
            .map(|e| (e.name, e.value))
            .collect();
        indexes.sort();
        indexes.dedup();
        items.push(RestoreItem {
            key: item.key,
            version: item.version,
            value: item.value,
            expires_ms,
            logged,
            indexes,
            counter: item.counter,
        });
    }
    Ok(items)
}

/// The refusal of a `Restore` of a driver whose host did not turn it on (`Capabilities.restore` false): `unimplemented` with the reason
/// `restore`. It is judged before the request is.
#[must_use]
pub fn restore_unimplemented() -> ConnectError {
    refusal::new(ErrorCode::Unimplemented, "restore", "")
}

/// The answer of a `Restore`: one outcome for each item, in order.
#[must_use]
pub fn restored(outcomes: Vec<RestoreOutcome>) -> RestoreResponse {
    RestoreResponse {
        outcomes: outcomes.into_iter().map(Into::into).collect(),
        ..RestoreResponse::default()
    }
}

// ---- Export ------------------------------------------------------------------------------------

/// The most prefixes one `Export` names.
pub const MAX_EXPORT_PREFIXES: usize = 64;
/// The most bytes of items one batch of an export holds, but for a single item that is larger: a batch goes into one `Restore`, and a
/// socket reads a message of 4 MiB at most.
pub const EXPORT_BATCH_BYTES: usize = 1 << 20;

/// Checks an `Export` request against what the engine gives, before anything is read, and returns the prefixes to read: in order, none
/// within another, so that their keys follow each other in the order of the keys. None: the whole store.
///
/// # Errors
///
/// `invalid_argument` with `batch` for too many prefixes, `address` for a prefix that is not a good key, and `guarantee` for a value of
/// `at_least` that this build does not know; `failed_precondition` with `guarantee` when the engine gives less than the caller accepts.
pub fn check_export(
    req: &ExportRequest,
    gives: ExportGuarantee,
) -> Result<Vec<Vec<u8>>, ConnectError> {
    if req.prefixes.len() > MAX_EXPORT_PREFIXES {
        return Err(refusal::new(
            ErrorCode::InvalidArgument,
            "batch",
            "prefixes",
        ));
    }
    for (i, p) in req.prefixes.iter().enumerate() {
        check_key(p, &format!("prefixes[{i}]"))?;
    }
    let at_least = req
        .at_least
        .as_known()
        .ok_or_else(|| refusal::new(ErrorCode::InvalidArgument, "guarantee", "at_least"))?;
    if at_least != ExportGuarantee::EXPORT_GUARANTEE_INTERVAL
        && gives != ExportGuarantee::EXPORT_GUARANTEE_SNAPSHOT
    {
        return Err(refusal::new(
            ErrorCode::FailedPrecondition,
            "guarantee",
            "at_least",
        ));
    }
    let mut sorted = req.prefixes.clone();
    sorted.sort();
    let mut out: Vec<Vec<u8>> = Vec::with_capacity(sorted.len());
    for p in sorted {
        if out.last().is_none_or(|held| !p.starts_with(held)) {
            out.push(p);
        }
    }
    Ok(out)
}

/// The refusal of an `Export` of an engine that runs as many exports as it takes.
#[must_use]
pub fn export_busy() -> ConnectError {
    refusal::new(ErrorCode::ResourceExhausted, "busy", "")
}

/// The end of an `Export` that took longer than the engine lets one take.
#[must_use]
pub fn export_too_long() -> ConnectError {
    refusal::new(ErrorCode::DeadlineExceeded, "duration", "")
}

/// About how many bytes an item takes in a message.
#[must_use]
pub fn stored_size(stored: &StoredItem) -> usize {
    stored.item.as_option().map_or(0, |i| {
        i.key.len()
            + i.value.len()
            + i.indexes
                .iter()
                .map(|e| e.name.len() + e.value.len() + 8)
                .sum::<usize>()
            + 48
    })
}

/// Where the stream of an export is.
enum ExportAt {
    Start,
    Items,
    End,
    Over,
}

struct Exporting<S> {
    items: std::pin::Pin<Box<S>>,
    at: ExportAt,
    held: Option<StoredItem>,
    digest: Digest,
}

fn export_message(part: Part) -> ExportResponse {
    ExportResponse {
        part: Some(part),
        ..ExportResponse::default()
    }
}

/// The messages of an export over an engine's items, which come in the order of their keys: `start`, the batches, and `end` with the count
/// and the digest. An error of the items ends the stream with no `end`. The items are asked for one batch at a time, so a slow caller
/// holds the engine back and nothing piles up here.
pub fn export_stream<S>(
    guarantee: ExportGuarantee,
    started_ms: i64,
    items: S,
) -> ServiceStream<ExportResponse>
where
    S: Stream<Item = Result<StoredItem, ConnectError>> + Send + 'static,
{
    let state = Exporting {
        items: Box::pin(items),
        at: ExportAt::Start,
        held: None,
        digest: Digest::new(),
    };
    Box::pin(futures::stream::unfold(state, move |mut st| async move {
        match st.at {
            ExportAt::Over => None,
            ExportAt::Start => {
                st.at = ExportAt::Items;
                let start = ExportStart {
                    guarantee: guarantee.into(),
                    started_at: ms_to_ts(started_ms).into(),
                    ..ExportStart::default()
                };
                Some((Ok(export_message(Part::Start(Box::new(start)))), st))
            }
            ExportAt::Items => {
                let mut batch = Vec::new();
                let mut size = 0;
                loop {
                    let next = match st.held.take() {
                        Some(item) => Some(Ok(item)),
                        None => st.items.next().await,
                    };
                    match next {
                        Some(Ok(item)) => {
                            let n = stored_size(&item);
                            if !batch.is_empty()
                                && (batch.len() == MAX_RESTORE || size + n > EXPORT_BATCH_BYTES)
                            {
                                st.held = Some(item);
                                break;
                            }
                            size += n;
                            st.digest.item(&item);
                            batch.push(item);
                        }
                        Some(Err(e)) => {
                            st.at = ExportAt::Over;
                            return Some((Err(e), st));
                        }
                        None => {
                            st.at = ExportAt::End;
                            break;
                        }
                    }
                }
                if batch.is_empty() {
                    let end = export_end(&st.digest);
                    st.at = ExportAt::Over;
                    return Some((Ok(end), st));
                }
                let batch = ExportBatch {
                    items: batch,
                    ..ExportBatch::default()
                };
                Some((Ok(export_message(Part::Batch(Box::new(batch)))), st))
            }
            ExportAt::End => {
                let end = export_end(&st.digest);
                st.at = ExportAt::Over;
                Some((Ok(end), st))
            }
        }
    }))
}

fn export_end(digest: &Digest) -> ExportResponse {
    let (items, sha256) = digest.finish();
    export_message(Part::End(Box::new(ExportEnd {
        ended_at: ms_to_ts(now_ms()).into(),
        items,
        sha256,
        ..ExportEnd::default()
    })))
}

#[cfg(test)]
mod tests {
    use atoom_store::atoom::common::v1alpha1::IndexEntry;
    use atoom_store_export::Check;

    use super::*;

    fn export_request(prefixes: &[&str], at_least: ExportGuarantee) -> ExportRequest {
        ExportRequest {
            prefixes: prefixes.iter().map(|p| p.as_bytes().to_vec()).collect(),
            at_least: at_least.into(),
            ..ExportRequest::default()
        }
    }

    #[test]
    fn an_export_is_checked_before_the_data_is_read() {
        use ExportGuarantee::{
            EXPORT_GUARANTEE_INTERVAL as INTERVAL, EXPORT_GUARANTEE_SNAPSHOT as SNAPSHOT,
            EXPORT_GUARANTEE_UNSPECIFIED as UNSET,
        };
        for gives in [SNAPSHOT, INTERVAL] {
            assert!(check_export(&export_request(&[], INTERVAL), gives).is_ok());
        }
        for asked in [UNSET, SNAPSHOT] {
            assert!(check_export(&export_request(&[], asked), SNAPSHOT).is_ok());
            let e = check_export(&export_request(&[], asked), INTERVAL).unwrap_err();
            assert_eq!(e.code, ErrorCode::FailedPrecondition);
            assert_eq!(refusal::reason(&e).as_deref(), Some("guarantee"));
        }
        let got = check_export(
            &export_request(&["c/", "a/b/", "a/", "a/", "b"], UNSET),
            SNAPSHOT,
        );
        assert_eq!(
            got.unwrap(),
            [b"a/".to_vec(), b"b".to_vec(), b"c/".to_vec()]
        );
        for bad in [&[""][..], &["a b"]] {
            assert!(check_export(&export_request(bad, UNSET), SNAPSHOT).is_err());
        }
        let many = ["a"; MAX_EXPORT_PREFIXES + 1];
        assert!(check_export(&export_request(&many, UNSET), SNAPSHOT).is_err());
    }

    async fn exported(
        items: Vec<Result<StoredItem, ConnectError>>,
    ) -> Vec<Result<ExportResponse, ConnectError>> {
        export_stream(
            ExportGuarantee::EXPORT_GUARANTEE_SNAPSHOT,
            1,
            futures::stream::iter(items),
        )
        .collect()
        .await
    }

    #[tokio::test]
    async fn an_export_is_batched_to_go_into_a_restore() {
        let small: Vec<_> = (0..MAX_RESTORE * 2 + 1)
            .map(|i| Ok(stored(format!("k{i:04}").as_bytes(), 1)))
            .collect();
        let mut large = stored(b"z", 1);
        large.item.get_or_insert_default().value = vec![0; EXPORT_BATCH_BYTES * 2];
        for (items, sizes) in [
            (small, vec![MAX_RESTORE, MAX_RESTORE, 1]),
            (
                vec![Ok(stored(b"a", 1)), Ok(large.clone()), Ok(stored(b"zz", 1))],
                vec![1, 1, 1],
            ),
            (vec![], vec![]),
        ] {
            let mut check = Check::new();
            let mut got = Vec::new();
            for m in exported(items).await {
                let batch = check.take(m.unwrap()).unwrap();
                if !batch.is_empty() {
                    got.push(batch.len());
                }
            }
            assert_eq!(got, sizes);
            assert!(check.finish().is_ok());
        }
        // An error of the engine ends the stream with no end.
        let broken = exported(vec![Ok(stored(b"a", 1)), Err(export_too_long())]).await;
        assert_eq!(broken.len(), 2);
        assert!(broken[1].is_err());
    }

    #[test]
    fn successor_of_a_prefix() {
        assert_eq!(prefix_successor(b"a/b/"), Some(b"a/b0".to_vec()));
        assert_eq!(prefix_successor(b""), None);
        assert!(b"a/b/zzz".as_slice() < prefix_successor(b"a/b/").unwrap().as_slice());
    }

    #[test]
    fn keys_are_printable_ascii() {
        assert!(check_key(b"prod/-/lease/a.b_c-d", "key").is_ok());
        for bad in [&b""[..], b"a b", b"a\x00b", "é".as_bytes(), &[b'a'; 513]] {
            assert!(check_key(bad, "key").is_err());
        }
    }

    #[test]
    fn timestamps_round_trip_at_a_millisecond() {
        for ms in [0, 1, 999, 1000, 1_700_000_123_456, -1_500] {
            assert_eq!(ts_to_ms(&ms_to_ts(ms)), ms);
        }
    }

    #[test]
    fn an_add_is_bounded_before_the_data_is_touched() {
        let add = |key: &[u8], delta, ceiling| AddRequest {
            key: key.to_vec(),
            delta,
            ceiling,
            ..AddRequest::default()
        };
        assert_eq!(check_add(&add(b"k", 1, 10)).unwrap(), 9);
        assert_eq!(check_add(&add(b"k", 3, 0)).unwrap(), -3);
        assert_eq!(check_add(&add(b"k", i64::MAX, 0)).unwrap(), -i64::MAX);
        assert_eq!(check_add(&add(b"k", 1, i64::MAX)).unwrap(), i64::MAX - 1);
        for (req, path) in [
            (add(b"a b", 1, 1), "key"),
            (add(b"k", 0, 1), "delta"),
            (add(b"k", -1, 1), "delta"),
            (add(b"k", 1, -1), "ceiling"),
        ] {
            let e = check_add(&req).unwrap_err();
            assert_eq!(e.code, ErrorCode::InvalidArgument);
            let r = refusal::detail(&e).unwrap();
            assert_eq!(r.field_path, path);
        }
    }

    #[test]
    fn an_idempotency_key_is_empty_or_printable_ascii() {
        for ok in ["", "a", "01JABC-def_9.x", &"k".repeat(MAX_IDEMPOTENCY_KEY)] {
            assert!(check_idempotency_key(ok).is_ok(), "{ok:?}");
        }
        for bad in ["a b", "a\u{0}b", "é", &"k".repeat(MAX_IDEMPOTENCY_KEY + 1)] {
            let e = check_idempotency_key(bad).unwrap_err();
            assert_eq!(e.code, ErrorCode::InvalidArgument);
            let r = refusal::detail(&e).unwrap();
            assert_eq!(
                (r.reason.as_str(), r.field_path.as_str()),
                ("idempotency_key", "idempotency_key")
            );
        }
    }

    fn stored(key: &[u8], version: u64) -> StoredItem {
        StoredItem {
            item: DriverItem {
                key: key.to_vec(),
                version,
                ..DriverItem::default()
            }
            .into(),
            ..StoredItem::default()
        }
    }

    fn restore(items: Vec<StoredItem>) -> Result<Vec<RestoreItem>, ConnectError> {
        check_restore(RestoreRequest {
            items,
            ..RestoreRequest::default()
        })
    }

    #[test]
    fn a_restore_is_checked_whole_before_the_data_is_touched() {
        let entry = |name: &str, value: &[u8]| IndexEntry {
            name: name.into(),
            value: value.to_vec(),
            ..IndexEntry::default()
        };
        let mut unnamed = stored(b"b", 1);
        unnamed.item.get_or_insert_default().indexes = vec![entry("x", b"1"), entry("", b"1")];
        let mut negative = stored(b"b", 1);
        negative.item.get_or_insert_default().counter = -1;
        for (second, reason, path) in [
            (stored(b"a b", 1), "address", "items[1].item.key"),
            (StoredItem::default(), "address", "items[1].item.key"),
            (stored(b"a", 1), "batch", "items[1].item.key"),
            (stored(b"b", 0), "version", "items[1].item.version"),
            (
                stored(b"b", MAX_RESTORE_VERSION + 1),
                "version",
                "items[1].item.version",
            ),
            (negative, "counter", "items[1].item.counter"),
            (unnamed, "index", "items[1].item.indexes[1].name"),
        ] {
            let e = restore(vec![stored(b"a", 1), second]).unwrap_err();
            assert_eq!(e.code, ErrorCode::InvalidArgument);
            let r = refusal::detail(&e).unwrap();
            assert_eq!((r.reason.as_str(), r.field_path.as_str()), (reason, path));
        }
        let many = |n: usize| {
            restore(
                (0..n)
                    .map(|i| stored(format!("k{i}").as_bytes(), 1))
                    .collect(),
            )
        };
        assert_eq!(many(MAX_RESTORE).unwrap().len(), MAX_RESTORE);
        let r = refusal::detail(&many(MAX_RESTORE + 1).unwrap_err()).unwrap();
        assert_eq!(
            (r.reason.as_str(), r.field_path.as_str()),
            ("batch", "items")
        );
        assert_eq!(many(0).unwrap(), vec![]);
    }

    #[test]
    fn a_restored_item_is_compared_as_the_engines_keep_it() {
        let entry = |name: &str, value: &[u8]| IndexEntry {
            name: name.into(),
            value: value.to_vec(),
            ..IndexEntry::default()
        };
        let one = |nanos, indexes| {
            let mut s = stored(b"a", MAX_RESTORE_VERSION);
            let item = s.item.get_or_insert_default();
            item.expires_at = Timestamp {
                seconds: 5,
                nanos,
                ..Timestamp::default()
            }
            .into();
            item.indexes = indexes;
            restore(vec![s]).unwrap().remove(0)
        };
        let a = one(7_000_001, vec![entry("x", b"2"), entry("x", b"1")]);
        let b = one(
            7_999_999,
            vec![entry("x", b"1"), entry("x", b"2"), entry("x", b"1")],
        );
        assert_eq!(a, b);
        assert_eq!(a.expires_ms, Some(5007));
        assert!(a.expired(5007) && !a.expired(5006));
    }

    #[test]
    fn page_sizes() {
        assert_eq!(page_size(0).unwrap(), DEFAULT_PAGE);
        assert_eq!(page_size(7).unwrap(), 7);
        assert_eq!(page_size(100_000).unwrap(), MAX_PAGE);
        assert!(page_size(-1).is_err());
    }
}
