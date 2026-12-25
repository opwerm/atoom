//! What both sides of an `Export` share (store/docs/store-port.md "Export"): the digest that the last message carries, and the check a
//! caller makes of a stream before it takes it. The Go twin is the package `atoom.id/store/export`.
//!
//! It is a crate of its own, and not a module of the port, because it needs a hash library, which the port does not require.

use atoom_store::atoom::store::v1alpha1::__buffa::oneof::export_response::Part;
use atoom_store::atoom::store::v1alpha1::{ExportGuarantee, ExportResponse, StoredItem};
use aws_lc_rs::digest::{Context, SHA256};
use buffa::ExtensionSet as _;
use buffa_types::google::protobuf::Timestamp;

/// The count and the SHA-256 of the items of an export, in the order sent. The encoding of an item is the one the proto comment of
/// `ExportEnd.sha256` states: every number big endian, and each run of bytes with its length (4 bytes) before it.
#[derive(Clone)]
pub struct Digest {
    hash: Context,
    items: u64,
}

impl Default for Digest {
    fn default() -> Self {
        Self::new()
    }
}

impl Digest {
    /// The digest of no item.
    #[must_use]
    pub fn new() -> Self {
        Self {
            hash: Context::new(&SHA256),
            items: 0,
        }
    }

    /// Takes bytes as they are.
    pub fn raw(&mut self, bytes: &[u8]) {
        self.hash.update(bytes);
    }

    /// Takes a run of bytes, its length first.
    pub fn bytes(&mut self, bytes: &[u8]) {
        self.raw(&u32::try_from(bytes.len()).unwrap_or(u32::MAX).to_be_bytes());
        self.raw(bytes);
    }

    /// Takes the expiry of an item.
    pub fn expiry(&mut self, at: Option<&Timestamp>) {
        match at {
            None => self.raw(&[0]),
            Some(t) => {
                self.raw(&[1]);
                self.raw(&t.seconds.to_be_bytes());
                self.raw(&t.nanos.to_be_bytes());
            }
        }
    }

    /// Takes the number of index entries of an item, before the entries themselves.
    pub fn entries(&mut self, n: usize) {
        self.raw(&u32::try_from(n).unwrap_or(u32::MAX).to_be_bytes());
    }

    /// Counts one item; the caller of the `raw` methods says when an item is complete.
    pub fn counted(&mut self) {
        self.items += 1;
    }

    /// Takes one item of the store port.
    pub fn item(&mut self, stored: &StoredItem) {
        let item = stored.item.as_option().cloned().unwrap_or_default();
        self.bytes(&item.key);
        self.raw(&item.version.to_be_bytes());
        self.bytes(&item.value);
        self.expiry(item.expires_at.as_option());
        self.entries(item.indexes.len());
        for e in &item.indexes {
            self.bytes(e.name.as_bytes());
            self.bytes(&e.value);
        }
        self.raw(&item.counter.to_be_bytes());
        self.raw(&[u8::from(stored.logged)]);
        self.counted();
    }

    /// The number of items taken, and the SHA-256 of them.
    #[must_use]
    pub fn finish(&self) -> (u64, Vec<u8>) {
        (self.items, self.hash.clone().finish().as_ref().to_vec())
    }
}

/// Why a stream is not an export.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Broken {
    /// A message out of its place: not `start` first, a second `start`, anything after `end`, or an empty message.
    Order,
    /// The stream stopped before `end`.
    Unfinished,
    /// `end` names another number of items than came.
    Count,
    /// `end` names another SHA-256 than that of what came.
    Digest,
    /// An item has a field this check does not know, so the digest does not cover it: the export cannot be checked.
    Unknown,
}

impl std::fmt::Display for Broken {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(match self {
            Self::Order => "the export has a message out of its place",
            Self::Unfinished => "the export stopped before its end message",
            Self::Count => "the export has another number of items than its end names",
            Self::Digest => "the export has other items than its end names",
            Self::Unknown => {
                "the export has an item with a field this check does not know: it cannot be checked"
            }
        })
    }
}

impl std::error::Error for Broken {}

/// Whether the item, or a message it holds, has a field this build does not know. The protobuf form keeps such a field; the JSON form
/// drops it while it is read, so this does not see it there.
fn has_unknown(stored: &StoredItem) -> bool {
    !stored.unknown_fields().is_empty()
        || stored.item.as_option().is_some_and(|item| {
            !item.unknown_fields().is_empty()
                || item
                    .expires_at
                    .as_option()
                    .is_some_and(|at| !at.unknown_fields().is_empty())
                || item.indexes.iter().any(|e| !e.unknown_fields().is_empty())
        })
}

/// What a complete export said of itself.
#[derive(Clone, Debug, PartialEq)]
pub struct Summary {
    /// The guarantee the driver gave.
    pub guarantee: ExportGuarantee,
    /// The driver's clock when it began to read.
    pub started_at: Option<Timestamp>,
    /// The driver's clock when it had read the last item.
    pub ended_at: Option<Timestamp>,
    /// The number of items.
    pub items: u64,
}

/// The check of one stream: give it every message with [`Check::take`], and call [`Check::finish`] when the stream has ended without an
/// error. **The items are good only once `finish` has answered**: a caller that wrote them somewhere as they came throws them away when it
/// does not.
#[derive(Default)]
pub struct Check {
    digest: Digest,
    start: Option<(ExportGuarantee, Option<Timestamp>)>,
    end: Option<Option<Timestamp>>,
}

impl Check {
    /// The check of a stream of which no message has come.
    #[must_use]
    pub fn new() -> Self {
        Self::default()
    }

    /// The guarantee of the `start` message, once it has come.
    #[must_use]
    pub fn guarantee(&self) -> Option<ExportGuarantee> {
        self.start.as_ref().map(|s| s.0)
    }

    /// Takes the next message and gives the items it carries.
    ///
    /// # Errors
    ///
    /// [`Broken`]: the stream is no export.
    pub fn take(&mut self, message: ExportResponse) -> Result<Vec<StoredItem>, Broken> {
        if self.end.is_some() {
            return Err(Broken::Order);
        }
        match message.part {
            Some(Part::Start(s)) if self.start.is_none() => {
                let guarantee = s
                    .guarantee
                    .as_known()
                    .filter(|g| *g != ExportGuarantee::EXPORT_GUARANTEE_UNSPECIFIED)
                    .ok_or(Broken::Order)?;
                self.start = Some((guarantee, s.started_at.as_option().cloned()));
                Ok(Vec::new())
            }
            Some(Part::Batch(b)) if self.start.is_some() => {
                for item in &b.items {
                    if has_unknown(item) {
                        return Err(Broken::Unknown);
                    }
                    self.digest.item(item);
                }
                Ok(b.items)
            }
            Some(Part::End(e)) if self.start.is_some() => {
                let (items, sha256) = self.digest.finish();
                if e.items != items {
                    return Err(Broken::Count);
                }
                if e.sha256 != sha256 {
                    return Err(Broken::Digest);
                }
                self.end = Some(e.ended_at.as_option().cloned());
                Ok(Vec::new())
            }
            _ => Err(Broken::Order),
        }
    }

    /// Ends the check.
    ///
    /// # Errors
    ///
    /// [`Broken::Unfinished`] when no `end` came.
    pub fn finish(self) -> Result<Summary, Broken> {
        let (items, _) = self.digest.finish();
        match (self.start, self.end) {
            (Some((guarantee, started_at)), Some(ended_at)) => Ok(Summary {
                guarantee,
                started_at,
                ended_at,
                items,
            }),
            _ => Err(Broken::Unfinished),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use atoom_store::atoom::common::v1alpha1::IndexEntry;
    use atoom_store::atoom::store::v1alpha1::{DriverItem, ExportBatch, ExportEnd, ExportStart};

    fn two_items() -> Vec<StoredItem> {
        let first = DriverItem {
            key: b"a".to_vec(),
            version: 3,
            value: b"v".to_vec(),
            expires_at: Timestamp {
                seconds: 7,
                nanos: 5_000_000,
                ..Timestamp::default()
            }
            .into(),
            indexes: vec![IndexEntry {
                name: "n".into(),
                value: vec![0xff],
                ..IndexEntry::default()
            }],
            counter: 2,
            ..DriverItem::default()
        };
        let second = DriverItem {
            key: b"b".to_vec(),
            version: 1,
            ..DriverItem::default()
        };
        [(first, true), (second, false)]
            .into_iter()
            .map(|(item, logged)| StoredItem {
                item: item.into(),
                logged,
                ..StoredItem::default()
            })
            .collect()
    }

    fn hex(bytes: &[u8]) -> String {
        bytes.iter().map(|b| format!("{b:02x}")).collect()
    }

    /// The vector that the Go package checks too, so that the two languages hash the same bytes.
    #[test]
    fn the_digest_of_two_items_and_of_none() {
        let mut d = Digest::new();
        assert_eq!(
            hex(&d.finish().1),
            "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
        );
        for item in two_items() {
            d.item(&item);
        }
        let (items, sha256) = d.finish();
        assert_eq!(items, 2);
        assert_eq!(hex(&sha256), VECTOR);
    }

    const VECTOR: &str = "de77ad627703a90304fb1653fbe664a48ed7c12a9bc1ab2eb3b56283a9200d9c";

    fn message(part: Part) -> ExportResponse {
        ExportResponse {
            part: Some(part),
            ..ExportResponse::default()
        }
    }

    fn start() -> ExportResponse {
        message(Part::Start(Box::new(ExportStart {
            guarantee: ExportGuarantee::EXPORT_GUARANTEE_SNAPSHOT.into(),
            ..ExportStart::default()
        })))
    }

    fn batch(items: Vec<StoredItem>) -> ExportResponse {
        message(Part::Batch(Box::new(ExportBatch {
            items,
            ..ExportBatch::default()
        })))
    }

    fn end(items: u64, sha256: Vec<u8>) -> ExportResponse {
        message(Part::End(Box::new(ExportEnd {
            items,
            sha256,
            ..ExportEnd::default()
        })))
    }

    fn checked(messages: Vec<ExportResponse>) -> Result<Summary, Broken> {
        let mut check = Check::new();
        for m in messages {
            check.take(m)?;
        }
        check.finish()
    }

    #[test]
    fn an_item_with_an_unknown_field_cannot_be_checked() {
        let new = || {
            let mut fields = buffa::UnknownFields::new();
            fields.push(buffa::UnknownField {
                number: 99,
                data: buffa::UnknownFieldData::Varint(1),
            });
            fields
        };
        let spoil: [fn(&mut StoredItem, buffa::UnknownFields); 4] = [
            |s, f| s.__buffa_unknown_fields = f,
            |s, f| {
                if let Some(i) = s.item.as_option_mut() {
                    i.__buffa_unknown_fields = f;
                }
            },
            |s, f| {
                if let Some(at) = s
                    .item
                    .as_option_mut()
                    .and_then(|i| i.expires_at.as_option_mut())
                {
                    at.__buffa_unknown_fields = f;
                }
            },
            |s, f| {
                if let Some(e) = s.item.as_option_mut().and_then(|i| i.indexes.first_mut()) {
                    e.__buffa_unknown_fields = f;
                }
            },
        ];
        for spoil in spoil {
            let mut items = two_items();
            if let Some(first) = items.first_mut() {
                spoil(first, new());
            }
            assert_eq!(checked(vec![start(), batch(items)]), Err(Broken::Unknown));
        }
    }

    #[test]
    fn a_stream_is_an_export_only_when_it_is_whole() {
        let mut d = Digest::new();
        for item in two_items() {
            d.item(&item);
        }
        let (n, sha) = d.finish();
        let whole = || vec![start(), batch(two_items()), end(n, sha.clone())];
        assert_eq!(checked(whole()).map(|s| s.items), Ok(2));
        assert_eq!(checked(vec![]), Err(Broken::Unfinished));
        assert_eq!(
            checked(whole().into_iter().take(2).collect()),
            Err(Broken::Unfinished)
        );
        assert_eq!(
            checked(vec![batch(two_items()), end(n, sha.clone())]),
            Err(Broken::Order)
        );
        assert_eq!(
            checked(vec![start(), end(n, sha.clone())]),
            Err(Broken::Count)
        );
        let mut other = two_items();
        other.reverse();
        assert_eq!(
            checked(vec![start(), batch(other), end(n, sha.clone())]),
            Err(Broken::Digest)
        );
        let mut after = whole();
        after.push(batch(two_items()));
        assert_eq!(checked(after), Err(Broken::Order));
    }
}
