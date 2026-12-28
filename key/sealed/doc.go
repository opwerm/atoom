// Package sealed opens the sealed keys of a program once, at its start (record 0092): the program keeps one sealed value for each key
// in a file, a key service that speaks atoom.seal.v1alpha1 opens them in one call, and the program holds the opened keys in memory.
// The Go module is atoom.id/key/sealed.
//
// [New] reads the settings file and the sealed files and checks everything that can be checked before the service is asked.
// [Opener.Open] asks the service, waits while it is away, stops when it refuses, and checks that each value is the key that the settings
// expect. [Opener.State] says for a health page how the wait stands. [NewSealer] is the other direction: the step that makes a sealed
// file, which is never a part of a start.
//
// The library knows no key driver: it returns octets, a key_id and a root version, and the host says with [Options.Identify] what a
// value is (atoom.id/key/software.Identify for the software driver). A start never makes a key.
//
// The host hardens its process first (atoom.id/common/harden, record 0049), and clears the keys once its driver has them ([Keys.Clear]).
// Clearing is best effort: the answer of the service passed through buffers that nobody clears, and Go may move and copy memory.
package sealed
