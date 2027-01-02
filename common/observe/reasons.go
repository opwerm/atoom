package observe

import "slices"

// reasons is the closed list of the reason words that the contracts of atoom name, sorted. It is the list of
// common/testdata/observe.json: the test of this package reads both, and reads the sources of the repository for a word that is missing.
var reasons = []string{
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
}

// word is the reason as an observer gets it: a word of the list, "other" for any other, "" for none.
func word(reason string) string {
	if reason == "" {
		return ""
	}
	if _, ok := slices.BinarySearch(reasons, reason); ok {
		return reason
	}
	return "other"
}
