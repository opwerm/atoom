// Package notify is the notify port: a notice of a configured sentence goes to a configured destination (record 0073;
// atoom.notify.v1alpha1).
//
// The package holds what hosts and drivers share besides the generated stubs (gen/). A host sends with [Send], which sorts the result
// into accepted, unknown, counted or refused. A driver implements [Driver] and serves a [Service], which holds everything that is not
// the provider's: the templates and their checks, the destinations and classes, the limits, the memory of idempotency keys, the
// templates that are counted, the expected templates and the heartbeat. The rules are in docs/notify-port.md.
package notify
