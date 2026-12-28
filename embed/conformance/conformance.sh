#!/usr/bin/env bash
# Runs the conformance kit of the embed port through a UNIX socket against its test driver (just conformance): as a driver of the
# machine, as one that claims the network, so that the cases of the reach run, with a space check that fails, and with a picture
# check that fails.
#
#   embed/conformance/conformance.sh PATH-TO-embed-conformance
set -euo pipefail
kit=${1:?usage: conformance.sh PATH-TO-embed-conformance}
cd "$(dirname "$0")"
# A UNIX socket path holds about 108 bytes: the temporary directory is a short one.
tmp=$(mktemp -d /tmp/atoom-embed-plain.XXXXXX)
pid=""
stop() {
    if [ -n "$pid" ]; then kill "$pid" 2>/dev/null || true; wait "$pid" 2>/dev/null || true; fi
    pid=""
}
cleanup() {
    stop
    rm -rf "$tmp"
}
trap cleanup EXIT
go build -o "$tmp/plain" ./cmd/plain
serve() {
    "$tmp/plain" serve --socket "$tmp/s" "$@" &
    pid=$!
    for _ in $(seq 1 200); do
        [ -S "$tmp/s" ] && break
        kill -0 "$pid" 2>/dev/null || { echo "conformance: the driver exited before it served" >&2; exit 1; }
        sleep 0.05
    done
    [ -S "$tmp/s" ] || { echo "conformance: the socket did not appear" >&2; exit 1; }
}
serve
"$kit" --socket "$tmp/s"
stop
serve --reach network
"$kit" --socket "$tmp/s"
stop
serve --check wrong
"$kit" --socket "$tmp/s" --failed-check
stop
serve --picture-check wrong
"$kit" --socket "$tmp/s" --failed-picture-check
stop
