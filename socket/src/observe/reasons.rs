//! The closed list of the reason words that the contracts of atoom name, sorted. It is the list of `common/testdata/observe.json`: the
//! test of the parent module reads both.

#[rustfmt::skip] // A group for each first letter, as the table and the Go list have it.
pub(super) const REASONS: &[&str] = &[
    "absent", "address", "algorithm", "answer_text", "argument", "attestation", "attestation_unread",
    "batch", "blob", "bound", "boundary", "broken", "busy",
    "caller", "canceled", "card", "ceiling", "certificate", "claims", "compromised", "conflict", "content", "context", "counter", "create", "cut",
    "declined", "denied", "destination", "differs", "digest", "duration",
    "encrypted", "engine", "expected_key", "export",
    "fallback", "firmware",
    "generation", "guarantee",
    "held",
    "idempotency_key", "importing", "index", "interface_busy", "invalid", "items",
    "key", "keys", "killed", "kind",
    "label", "limit", "locked", "log",
    "management_key", "management_key_or_touch", "management_key_type", "memory", "min_generation",
    "no_attestation", "node", "not_active", "not_examined",
    "occupied", "one_time_key", "open",
    "path", "peer", "peer_keys", "peer_public", "pin", "pin_blocked", "pin_not_blocked", "pin_refused", "pin_retries", "pin_session",
    "plaintext", "puk", "puk_blocked", "puk_retries", "purpose",
    "quota",
    "range", "reach", "recipients", "refused", "request_text", "restore", "resume_point_expired", "revoked", "ring", "role", "root", "rotate", "rule",
    "schema", "scope", "seal", "seal_purpose", "sealed", "sequence_expired", "served", "shortcut", "signature", "size", "slot", "slow",
    "spec", "stale", "store",
    "taken", "template", "time", "token", "touch", "ttl", "typ",
    "under_root", "unfit", "unknown_name", "unlocked", "unsupported",
    "value", "version",
    "watch_limit", "window", "wrap",
];
