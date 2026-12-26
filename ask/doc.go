// Package ask is the ask port: a question of a configured sentence with 2 to 4 answers goes to a named destination and takes one
// answer from a person listed for it (record 0073; atoom.ask.v1alpha1).
//
// An answer is not a proof: it only lets through, or stops, what the caller may already do. Everything but an answer means no.
//
// The package holds what hosts and drivers share besides the generated stubs (gen/). A host asks with [Ask] and waits with [Await],
// which says yes only for an answer. A driver implements [Driver], serves a [Service] and hands each press of a button to
// [Service.Answer]; the service holds the templates, the limits, the open questions (in memory: a restart means no) and every rule
// of who may answer. The rules are in docs/ask-port.md.
package ask
