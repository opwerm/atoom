#!/usr/bin/env bash
# Runs the conformance kit of the convert port against the thin main of this driver, through its UNIX socket (just conformance).
#
#   convert/speech-openai/conformance.sh PATH-TO-convert-conformance
#
# The kit's own command makes test files for the test driver only, and this driver needs a model server. So the run is a test of
# this module (TestKit): it builds the thin main, starts it against a stand-in for the server, with recordings of this module
# (internal/speechtest), and runs the kit's cases against the socket. The binary that is passed is not used.
set -euo pipefail
: "${1:?usage: conformance.sh PATH-TO-convert-conformance}"
cd "$(dirname "$0")"
go test -count=1 -run '^TestKit$' .
