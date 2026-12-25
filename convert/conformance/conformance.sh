#!/usr/bin/env bash
# Runs the conformance kit of the convert port through a UNIX socket against its test drivers (just conformance): the one without Draw
# with the default limits, and once with a text limit over 4 MiB so that the case of the large answer runs; then the one that draws.
# A driver adds a conformance.sh of its own.
#
#   convert/conformance/conformance.sh PATH-TO-convert-conformance
set -euo pipefail
kit=${1:?usage: conformance.sh PATH-TO-convert-conformance}
cd "$(dirname "$0")"
# A UNIX socket path holds about 108 bytes: the temporary directory is a short one.
tmp=$(mktemp -d /tmp/atoom-convert-plain.XXXXXX)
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
run() {
    "$tmp/plain" serve --socket "$tmp/s" "$@" &
    pid=$!
    for _ in $(seq 1 200); do
        [ -S "$tmp/s" ] && break
        kill -0 "$pid" 2>/dev/null || { echo "conformance: the driver exited before it served" >&2; exit 1; }
        sleep 0.05
    done
    [ -S "$tmp/s" ] || { echo "conformance: the socket did not appear" >&2; exit 1; }
    "$kit" --socket "$tmp/s"
    stop
}
run
run --text-bytes 6291456 --pages 100 --concurrency 1
# The driver that draws, for the cases of Draw.
run --draws
