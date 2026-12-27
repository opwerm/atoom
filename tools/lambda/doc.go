// Package lambda holds the test that starts every program that atoom releases as a Lambda extension the way Lambda does (records 0038 and
// 0085), without Lambda: by its file name, with no argument, beside a stand-in of the Extensions API, and under a system call filter that
// refuses what Lambda refuses. tools/scripts/conformance-lambda.sh builds the programs and runs it. It is the repository's own tooling: not a
// library, never released.
//
// What it cannot show is what else Lambda does: its kernel, its limits and its clock. A run on real Lambda shows that.
package lambda
