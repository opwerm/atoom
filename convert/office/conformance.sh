#!/usr/bin/env bash
# Runs the conformance kit of the convert port against the thin main of this driver, through its UNIX socket (just conformance).
#
#   convert/office/conformance.sh PATH-TO-convert-conformance
#
# The kit's own command makes test files for the test driver only. The Office files come from this module (internal/officetest), so
# the run is a test of this module (TestKit): it builds the thin main, starts it twice (the default limits, and a text limit over
# 4 MiB for the case of the large answer) and runs the kit's cases against each socket. The binary that is passed is not used.
set -euo pipefail
: "${1:?usage: conformance.sh PATH-TO-convert-conformance}"
cd "$(dirname "$0")"
# A child of this driver sets Linux limits: elsewhere there is nothing to start.
if [ "$(uname -s)" != Linux ]; then
    echo "conformance: skipped: the thin main of convert/office runs on Linux only"
    exit 0
fi
go test -count=1 -run '^TestKit$' .
