#!/usr/bin/env bash
# Runs the conformance kit of the convert port against the thin main of this driver, through its UNIX socket (just conformance).
#
#   convert/scan-blocks/conformance.sh PATH-TO-convert-conformance
#
# The kit's own command makes test files for the test driver only, and this driver needs two servers. So the run is a test of this
# module (TestKit): it builds the thin main, starts it against a stand-in for both servers, with pictures of this module
# (internal/scantest), and runs the kit's cases against the socket. The binary that is passed is not used.
set -euo pipefail
: "${1:?usage: conformance.sh PATH-TO-convert-conformance}"
cd "$(dirname "$0")"
go test -count=1 -run '^TestKit$' .
