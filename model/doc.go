// Package model is the model port: instructions, text and pictures go in; text, or JSON that fits a schema, comes out (record 0069;
// atoom.model.v1alpha1). One call is one question to one model.
//
// The package holds what hosts and drivers share besides the generated stubs (gen/). A host builds a [Request], sends it with [Send]
// and sorts a failure with [Classify]. A driver receives a task with a [Gate], which holds the rules of the request stream, the
// limits, the reach of the data and the places for calls at once, and prepares the pictures (package picture); it judges what the
// model said with [Answer]. The rules are in docs/model-port.md.
package model
