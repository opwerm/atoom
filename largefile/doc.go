// Package largefile is the large file port, atoom.largefile.v1alpha1: a store of large files that are written once, put and read as
// streams (record 0093). The Go module is atoom.id/largefile. It holds the contract, the service that a driver is served through
// ([NewHandler] over a [Backend]) and what a host's code needs to call it ([Put], [Open], [Hasher]).
//
// The port and the library never see a key, and never the hash of the readable content: a file that is secret is sealed first.
package largefile
