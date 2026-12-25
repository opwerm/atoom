// Package transcribe is the transcribe port: a recording goes in, what was said in it comes out, by time and language (record 0074;
// atoom.transcribe.v1alpha1).
//
// The package holds what hosts and drivers share besides the generated stubs (gen/). A host sends a recording with [Send] and sorts
// a failure with [Classify]. A driver receives a recording with a [Gate], which holds the rules of the request stream, the input
// limit and the places for recordings at once, and makes its text fit with [Cut]. The bound of an upload, the chunks and the
// classes of a failure are those of atoom.id/model, the library under the ports that ask a model. The rules are in
// docs/transcribe-port.md.
package transcribe
