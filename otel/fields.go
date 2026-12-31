package otel

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"slices"
	"time"

	"connectrpc.com/connect"
)

// What a log line may carry to the collector. A field is sent only when its name is in the table below. Its value is then a number,
// a bool, a duration or a time; a string is sent only when it has the shape the table gives the field. An error, under any name, is
// sent as error.type and never as its text. A group gives no name of its own: its fields are judged one by one.
//
// testdata/fields.txt is the same table, and a test compares them: a new field or word is a change that a review sees. A name
// belongs here only when its values say a time, a size, a count or a kind: never a text, a question, a name, an address, an id of a
// caller, a key or a card, or anything typed by a person.

// shape says which strings a field may carry.
type shape string

const (
	// shapeNone: no string. Numbers, bools, durations and times only.
	shapeNone shape = "number"
	// shapeWord: a word of the list below.
	shapeWord shape = "word"
	// shapeCode: a word of the list below, or what a database calls an error: a SQLSTATE (also after its name) or SQLITE and a number.
	shapeCode shape = "code"
	// shapeProcedure: a procedure of a port, such as atoom.store.v1alpha1.ItemService/Get.
	shapeProcedure shape = "procedure"
	// shapeVersion: a release, such as v1.2.3, or a pseudo-version, or (devel).
	shapeVersion shape = "version"
	// shapeDuration: what time.Duration prints.
	shapeDuration shape = "duration"
	// shapeTime: a time in RFC 3339.
	shapeTime shape = "time"
)

// errorTypeKey is the name under which an error is sent.
const errorTypeKey = "error.type"

var fields = map[string]shape{
	"after":                   shapeNone,
	"audio_bytes":             shapeNone,
	"bound":                   shapeNone,
	"buttons_removed":         shapeNone,
	"bytes":                   shapeNone,
	"call":                    shapeWord,
	"code":                    shapeCode,
	"cut":                     shapeNone,
	"cut_end":                 shapeWord,
	"depth":                   shapeNone,
	"dimensions":              shapeNone,
	"driver_holds_pin":        shapeNone,
	errorTypeKey:              shapeWord,
	"factory_defaults":        shapeNone,
	"failed":                  shapeWord,
	"failed_at":               shapeWord,
	"failures_in_a_row":       shapeNone,
	"freed":                   shapeNone,
	"hold":                    shapeDuration,
	"input_tokens":            shapeNone,
	"keys":                    shapeNone,
	"kind":                    shapeWord,
	"known":                   shapeNone,
	"looped":                  shapeNone,
	"method":                  shapeWord,
	"ms":                      shapeNone,
	"not_after":               shapeNone,
	"outcome":                 shapeWord,
	"output_tokens":           shapeNone,
	"pages":                   shapeNone,
	"pause":                   shapeNone,
	"pictures":                shapeNone,
	"procedure":               shapeProcedure,
	"reason":                  shapeWord,
	"recipients_refused":      shapeNone,
	"refused":                 shapeNone,
	"refused_since_last_line": shapeNone,
	"request_bytes":           shapeNone,
	"requests":                shapeNone,
	"segments":                shapeNone,
	"sent":                    shapeNone,
	"since":                   shapeTime,
	"sqlstate":                shapeCode,
	"started_anew":            shapeNone,
	"status":                  shapeNone,
	"stream_sequence":         shapeNone,
	"swept":                   shapeNone,
	"texts":                   shapeNone,
	"took":                    shapeNone,
	"tries":                   shapeNone,
	"values_at_least":         shapeNone,
	"version":                 shapeVersion,
	"wait":                    shapeDuration,
}

// words are the strings of the fields of shapeWord: the code words of Connect, the words of an outcome and a side, and the reason
// words of the ports.
var words = []string{
	// Connect.
	"aborted", "already_exists", "canceled", "data_loss", "deadline_exceeded", "failed_precondition", "internal", "invalid_argument",
	"not_found", "ok", "out_of_range", "permission_denied", "resource_exhausted", "unauthenticated", "unavailable", "unimplemented",
	"unknown",
	// Outcomes and sides.
	"accepted", "answered", "cancelled", "client", "conflict", "error", "expired", "gone", "held", "not_listed", "other", "pictures",
	"refused", "server", "taken", "text", "too_late", "unrecognized",
	// Reasons of the ports.
	"absent", "bound", "broken", "busy", "content_filter", "cut", "declined", "denied", "destination", "encrypted", "engine", "kind",
	"killed", "quota", "reach", "schema", "slow", "template", "unfit",
	// Where a request to a model failed.
	"body", "connection", "finish_reason", "read", "request", "size", "status",
	// How a cut answer of a model ends; also "unknown".
	"goes_on", "repeats",
	// What a driver asked of its store, queue or index when that failed.
	"Ack", "Add", "Consumer", "Create", "CreateStream", "DeleteMessageBatch", "Erase", "Export", "Fetch", "Get", "GetCursor",
	"GetObject", "List", "ListObjectsV2", "Publish", "PutObject", "Query", "Read", "ReceiveMessage", "Restore", "SendMessage",
	"Stat", "TailLog", "Transact",
	// The kinds of an error of the file system, as Rust names them.
	"AlreadyExists", "Interrupted", "InvalidData", "InvalidInput", "IsADirectory", "NotADirectory", "NotFound", "Other",
	"PermissionDenied", "ReadOnlyFilesystem", "StorageFull", "TimedOut", "Uncategorized", "UnexpectedEof",
}

var (
	procedureForm = regexp.MustCompile(`^atoom(\.[a-z][a-z0-9_]{0,30}){1,5}\.[A-Z][A-Za-z]{0,60}Service/[A-Z][A-Za-z]{0,60}$`)
	codeForm      = regexp.MustCompile(`^((SQLSTATE )?[0-9A-Z]{5}|SQLITE [0-9]{1,6})$`)
	versionForm   = regexp.MustCompile(`^(\(devel\)|v?[0-9]{1,6}\.[0-9]{1,6}\.[0-9]{1,6}(-(rc|alpha|beta|dev)(\.?[0-9]{1,6})?|-([0-9]+\.)?[0-9]{14}-[0-9a-f]{12})?(\+dirty)?)$`)
)

// allows reports whether a field of this shape may carry the string v.
func (s shape) allows(v string) bool {
	switch s {
	case shapeWord:
		return slices.Contains(words, v)
	case shapeCode:
		return slices.Contains(words, v) || codeForm.MatchString(v)
	case shapeProcedure:
		return procedureForm.MatchString(v)
	case shapeVersion:
		return versionForm.MatchString(v)
	case shapeDuration:
		_, err := time.ParseDuration(v)
		return err == nil
	case shapeTime:
		_, err := time.Parse(time.RFC3339Nano, v)
		return err == nil
	}
	return false
}

// errorFields are the names under which atoom's code logs an error, also as its text.
var errorFields = []string{"cause", "err", "error"}

// errorType is the one word that says what an error was: the code word of Connect, or "other".
func errorType(err error) string {
	var ce *connect.Error
	switch {
	case errors.As(err, &ce) && ce != nil:
		if word := ce.Code().String(); slices.Contains(words, word) {
			return word
		}
	case errors.Is(err, context.Canceled):
		return connect.CodeCanceled.String()
	case errors.Is(err, context.DeadlineExceeded):
		return connect.CodeDeadlineExceeded.String()
	}
	return "other"
}

// maxGroups is how deep a group in a group is read.
const maxGroups = 8

// filter appends to out what of a may be sent. A name is appended once: the first stands.
func filter(out []slog.Attr, a slog.Attr, depth int) []slog.Attr {
	if depth > maxGroups {
		return out
	}
	add := func(a slog.Attr) []slog.Attr {
		if slices.ContainsFunc(out, func(b slog.Attr) bool { return b.Key == a.Key }) {
			return out
		}
		return append(out, a)
	}
	// Before Resolve: an error that is also a LogValuer is still an error.
	if a.Value.Kind() == slog.KindAny || a.Value.Kind() == slog.KindLogValuer {
		if err, ok := a.Value.Any().(error); ok {
			return add(slog.String(errorTypeKey, errorType(err)))
		}
	}
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindAny:
		if err, ok := v.Any().(error); ok {
			return add(slog.String(errorTypeKey, errorType(err)))
		}
	case slog.KindGroup:
		for _, m := range v.Group() {
			out = filter(out, m, depth+1)
		}
		return out
	}
	if v.Kind() == slog.KindString && v.String() != "" && slices.Contains(errorFields, a.Key) {
		// The text of an error: only that there was one is sent.
		return add(slog.String(errorTypeKey, "other"))
	}
	s, ok := fields[a.Key]
	if !ok {
		return out
	}
	switch v.Kind() {
	case slog.KindInt64, slog.KindUint64, slog.KindFloat64, slog.KindBool, slog.KindDuration, slog.KindTime:
		return add(slog.Attr{Key: a.Key, Value: v})
	case slog.KindString:
		if s.allows(v.String()) {
			return add(slog.Attr{Key: a.Key, Value: v})
		}
	}
	return out
}
