//! The stream of `Export` (record 0065; docs/state-block.md, "Export"): the driver's export of the whole scope, kept to the kinds the
//! call names, each item as the block's `Restore` takes it.
//!
//! The driver's stream is checked against its own count and digest as it is read, and the block's stream ends with a count and a digest of
//! what the block sent. A stream of the driver that breaks ends this one with an error and no `end`. Nothing is read ahead: a slow caller
//! holds the driver back.

use std::collections::{HashMap, VecDeque};
use std::sync::Arc;
use std::time::SystemTime;

use atoom_store::atoom::store::v1alpha1::__buffa::oneof::export_response::Part as StorePart;
use atoom_store::atoom::store::v1alpha1::{
    DriverItem, ExportGuarantee as StoreGuarantee, ExportResponse as StoreResponse,
};
use atoom_store_export::{Check, Digest};
use buffa_types::google::protobuf::Timestamp;
use connectrpc::{ConnectError, ServiceStream};
use futures::StreamExt;

use crate::atoom::state::v1alpha1::__buffa::oneof::export_response::Part;
use crate::atoom::state::v1alpha1::{
    Address, ExportBatch, ExportEnd, ExportGuarantee, ExportResponse, ExportStart, Item,
};
use crate::hooks::{Events, Verb};
use crate::lease;
use crate::service::{BATCH_MAX, Clock, Refuse, engine_down, fail_with, refusal_of, wire_item};
use crate::store::{ExportError, ExportRows};
use crate::watch;

/// About the most bytes of items of one batch, but for a single item that is larger.
const BATCH_BYTES: usize = 1 << 20;

/// The refusal of a driver's export that gave no rows, or stopped.
pub(crate) fn refused(e: ExportError) -> Refuse {
    use connectrpc::error::ErrorCode;
    let mut r = match e {
        ExportError::Unsupported => refusal_of(ErrorCode::Unimplemented, "export", ""),
        ExportError::Guarantee => {
            refusal_of(ErrorCode::FailedPrecondition, "guarantee", "at_least")
        }
        ExportError::Busy => refusal_of(ErrorCode::ResourceExhausted, "busy", ""),
        ExportError::TooLong => refusal_of(ErrorCode::DeadlineExceeded, "duration", ""),
        ExportError::Deadline => refusal_of(ErrorCode::DeadlineExceeded, "engine", ""),
        ExportError::Unavailable => engine_down(),
    };
    r.verb = Some(Verb::Export);
    r
}

/// What the stream needs of the block, which it outlives the call of.
pub(crate) struct Exporting {
    pub(crate) rows: ExportRows,
    pub(crate) scope: String,
    /// The segments of the kinds asked for, each with what the stream needs of it.
    pub(crate) kinds: HashMap<String, Wanted>,
    pub(crate) clock: Clock,
    pub(crate) events: Option<Arc<dyn Events>>,
    pub(crate) caller: String,
}

/// A kind asked for: whether it is a lease kind, and the indexes it declares.
pub(crate) struct Wanted {
    pub(crate) lease: bool,
    pub(crate) indexes: Vec<String>,
}

struct State {
    from: Exporting,
    check: Check,
    digest: Digest,
    pending: VecDeque<(Item, usize)>,
    pending_bytes: usize,
    /// The end of the driver's stream, once it came.
    ended_at: Option<Option<Timestamp>>,
    over: bool,
}

/// The stream of an export, from the driver's first message (`first`, which has not been checked) on.
///
/// # Errors
///
/// When the first message is not the start of an export.
pub(crate) fn stream(
    from: Exporting,
    first: StoreResponse,
) -> Result<ServiceStream<ExportResponse>, Refuse> {
    let started_at = match &first.part {
        Some(StorePart::Start(s)) => s.started_at.as_option().cloned(),
        _ => return Err(refused(ExportError::Unavailable)),
    };
    let mut check = Check::new();
    check
        .take(first)
        .map_err(|_| refused(ExportError::Unavailable))?;
    let guarantee = match check.guarantee() {
        Some(StoreGuarantee::EXPORT_GUARANTEE_SNAPSHOT) => {
            ExportGuarantee::EXPORT_GUARANTEE_SNAPSHOT
        }
        _ => ExportGuarantee::EXPORT_GUARANTEE_INTERVAL,
    };
    let start = message(Part::Start(Box::new(ExportStart {
        guarantee: guarantee.into(),
        started_at: started_at.into(),
        ..ExportStart::default()
    })));
    let state = State {
        from,
        check,
        digest: Digest::new(),
        pending: VecDeque::new(),
        pending_bytes: 0,
        ended_at: None,
        over: false,
    };
    let rest = futures::stream::unfold(state, |mut st| async move {
        if st.over {
            return None;
        }
        let next = st.next().await;
        Some((next, st))
    });
    Ok(Box::pin(
        futures::stream::once(async move { Ok(start) }).chain(rest),
    ))
}

fn message(part: Part) -> ExportResponse {
    ExportResponse {
        part: Some(part),
        ..ExportResponse::default()
    }
}

impl State {
    /// The next batch, or the end.
    async fn next(&mut self) -> Result<ExportResponse, ConnectError> {
        while self.ended_at.is_none()
            && self.pending.len() < BATCH_MAX
            && self.pending_bytes < BATCH_BYTES
        {
            let read = match self.from.rows.next().await {
                Some(Ok(m)) => self.take(m),
                Some(Err(e)) => Err(refused(e)),
                // The driver's stream ended without its end message.
                None => Err(refused(ExportError::Unavailable)),
            };
            if let Err(r) = read {
                self.over = true;
                return Err(fail_with(self.from.events.as_deref(), &self.from.caller, r).await);
            }
        }
        let mut items = Vec::new();
        let mut bytes = 0;
        while let Some(&(_, size)) = self.pending.front() {
            if !items.is_empty() && (items.len() == BATCH_MAX || bytes + size > BATCH_BYTES) {
                break;
            }
            let Some((item, size)) = self.pending.pop_front() else {
                break;
            };
            bytes += size;
            self.pending_bytes -= size;
            self.count(&item);
            items.push(item);
        }
        if !items.is_empty() {
            return Ok(message(Part::Batch(Box::new(ExportBatch {
                items,
                ..ExportBatch::default()
            }))));
        }
        self.over = true;
        let (count, sha256) = self.digest.finish();
        Ok(message(Part::End(Box::new(ExportEnd {
            ended_at: self.ended_at.clone().flatten().into(),
            items: count,
            sha256,
            ..ExportEnd::default()
        }))))
    }

    /// One message of the driver: held to the driver's own count and digest, and its items of the kinds asked for.
    fn take(&mut self, m: StoreResponse) -> Result<(), Refuse> {
        let ended = match &m.part {
            Some(StorePart::End(e)) => Some(e.ended_at.as_option().cloned()),
            _ => None,
        };
        let items = self
            .check
            .take(m)
            .map_err(|_| refused(ExportError::Unavailable))?;
        let now = (self.from.clock)();
        for stored in items {
            let item = stored.item.into_option().unwrap_or_default();
            let prefix = format!("{}/", self.from.scope);
            if !item.key.starts_with(prefix.as_bytes()) {
                return Err(refused(ExportError::Unavailable));
            }
            // Other code may keep keys in the same store that are no address of the block: they are not exported.
            let Some(address) = watch::address_of(&self.from.scope, &item.key) else {
                continue;
            };
            let Some(wanted) = self.from.kinds.get(&address.kind) else {
                continue;
            };
            let mut item = exported(address, wanted.lease, &item, now);
            // An item written while the kind declared an index it no longer declares still has the entry, and `Restore` refuses it.
            item.indexes.retain(|e| wanted.indexes.contains(&e.name));
            let size = size(&item);
            self.pending_bytes += size;
            self.pending.push_back((item, size));
        }
        if ended.is_some() {
            self.ended_at = ended;
        }
        Ok(())
    }

    /// Counts and hashes an item that is sent, as the proto comment of `ExportEnd.sha256` says.
    fn count(&mut self, item: &Item) {
        let d = &mut self.digest;
        let address = item.address.as_option().cloned().unwrap_or_default();
        d.bytes(address.tenant.as_bytes());
        d.bytes(address.kind.as_bytes());
        d.bytes(address.id.as_bytes());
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
}

/// A driver item as `Restore` takes it: as stored, but for a lease (record 0042). A lease that has not ended is shown as a `Get` shows
/// it. One that has ended, and that the store still holds, has no value and no index entry, and its expiry is its end: `Restore` brings
/// it back ended at its version, so its next holder gets a higher one.
fn exported(address: Address, is_lease: bool, item: &DriverItem, now: SystemTime) -> Item {
    if !is_lease {
        return wire_item(address, item);
    }
    if let Some(live) = lease::seen(true, item, now) {
        return wire_item(address, &live);
    }
    let mut ended = lease::shown(item);
    ended.value = Vec::new();
    ended.indexes = Vec::new();
    wire_item(address, &ended)
}

/// About how many bytes an item takes in a message.
fn size(item: &Item) -> usize {
    let address = item
        .address
        .as_option()
        .map_or(0, |a| a.tenant.len() + a.kind.len() + a.id.len());
    address
        + item.value.len()
        + item
            .indexes
            .iter()
            .map(|e| e.name.len() + e.value.len() + 8)
            .sum::<usize>()
        + 48
}
