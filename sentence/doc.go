// Package sentence is what the notify and ask ports share (record 0073): a fixed sentence of a configuration with typed fields and a
// text for each locale, its checks at start and at each call, the rules against links and secrets in what is sent, the limits of a
// rate, the memory of idempotency keys and the name of a caller. It is a shared library, not a port: it has no contract.
//
// Nothing here logs, and no error of it holds a value of a call.
package sentence
