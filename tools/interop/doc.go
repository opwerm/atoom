// Package interop holds the tests that need more than one driver at once. A driver may not require another driver
// (tools/isolation), so such a test cannot live in either. The program that tools/shapes starts in every installation shape is here for the
// same reason (example). It is the repository's own tooling: not a library, never released.
package interop
