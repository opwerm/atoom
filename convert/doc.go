// Package convert is the convert port: a file goes in, its text comes out (record 0068; atoom.convert.v1alpha1).
//
// The package holds what hosts and drivers share besides the generated stubs (gen/). A host sends a file with [Send] and sorts a
// failure with [Classify]. A driver receives a file with a [Gate], which holds the rules of the request stream, the input limit and
// the places for files at once, and makes its text fit with [Clean] and [Cut].
//
// A driver may also draw pages of a file as pictures, for a host to have them read by a scan driver (record 0075): the host asks with
// [SendDraw], the driver serves with [Gate.Draw]. The rules are in docs/convert-port.md.
package convert
