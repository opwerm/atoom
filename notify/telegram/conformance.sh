#!/usr/bin/env bash
# Runs the conformance kit of the notify port against the bot driver, through a UNIX socket (just conformance).
#
#   notify/telegram/conformance.sh PATH-TO-notify-conformance
#
# The provider of this driver is Telegram, and the one of the kit's run is the fake Bot API of atoom.id/telegram/bot/bottest: the test
# of this module serves the driver on a socket, over the fake, and runs the kit's cases against it. The binary that is passed is not
# used.
set -euo pipefail
: "${1:?usage: conformance.sh PATH-TO-notify-conformance}"
cd "$(dirname "$0")"
go test -count=1 -run '^TestKitSocket$' .
