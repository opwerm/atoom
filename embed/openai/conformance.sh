#!/usr/bin/env bash
# Runs the conformance kit of the embed port against the thin main of this driver, through its UNIX socket (just conformance).
#
#   embed/openai/conformance.sh PATH-TO-embed-conformance
#
# The driver asks a model server, which the run brings: a stand-in behind a UNIX socket. So the run is a test of this module
# (TestKit): it builds the thin main, starts it against the stand-in and runs the kit's cases through its socket. The binary that
# is passed is not used.
set -euo pipefail
: "${1:?usage: conformance.sh PATH-TO-embed-conformance}"
cd "$(dirname "$0")"
go test -count=1 -run '^TestKit$' .
