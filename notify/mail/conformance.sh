#!/usr/bin/env bash
# Runs the conformance kit of the notify port against the mail driver, through a UNIX socket (just conformance).
#
#   notify/mail/conformance.sh PATH-TO-notify-conformance
#
# The provider of this driver is a mail server, and the one of the kit's run is written in the tests of this module (TestKitSocket):
# the test serves the driver on a socket, over that server, and runs the kit's cases against it. The binary that is passed is not used.
set -euo pipefail
: "${1:?usage: conformance.sh PATH-TO-notify-conformance}"
cd "$(dirname "$0")"
go test -count=1 -run '^TestKitSocket$' .
