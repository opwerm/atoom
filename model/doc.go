// Package model is what the drivers of AI tasks share when they ask a model (records 0069 and 0071). It is a library and no port:
// a program never asks "a model". It asks a task, and the driver of the task holds the model, the instructions, the form of the
// answer and the checks.
//
// The library has no contract of its own and its types are plain Go. A driver makes a [Task] from the call of its port, passes it
// through a [Gate] with [Do], which holds the reach of the data, the limits and the places for calls at once and prepares the
// pictures (package picture), asks the model with a client (package openai) and gets a [Result] or a refusal ([Refuse]). The
// walls of an upload are [HandlerOptions] and [LimitUpload]; the host's side of one is [SendChunks] and [Classify]. Package
// modeltest is a stand-in for a model service, for tests.
package model
