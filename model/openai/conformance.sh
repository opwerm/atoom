#!/usr/bin/env bash
# Runs the conformance kit of the model port against the thin main of this driver, through its UNIX socket (just conformance).
#
#   model/openai/conformance.sh PATH-TO-model-conformance
#
# The kit brings the server the driver asks, a stand-in on the loopback, so the run is a test of this module (TestKit): it builds
# the thin main, starts it against the stand-in and runs the kit's cases through its socket. The binary that is passed is not used.
set -euo pipefail
: "${1:?usage: conformance.sh PATH-TO-model-conformance}"
cd "$(dirname "$0")"
go test -count=1 -run '^TestKit$' .
