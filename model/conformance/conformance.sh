#!/usr/bin/env bash
# Runs the conformance kit of the model port through a UNIX socket against its test driver (just conformance). A driver adds a
# conformance.sh of its own.
#
#   model/conformance/conformance.sh PATH-TO-model-conformance
set -euo pipefail
kit=${1:?usage: conformance.sh PATH-TO-model-conformance}
cd "$(dirname "$0")"
# A UNIX socket path holds about 108 bytes: the temporary directory is a short one.
tmp=$(mktemp -d /tmp/atoom-model-plain.XXXXXX)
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
# The driver connects to the stand-in only when it is asked, so it starts first; the kit then serves the stand-in on this port.
address=127.0.0.1:$((20000 + RANDOM % 20000))
"$tmp/plain" --socket "$tmp/s" --address "http://$address" &
pid=$!
for _ in $(seq 1 200); do
    [ -S "$tmp/s" ] && break
    kill -0 "$pid" 2>/dev/null || { echo "conformance: the driver exited before it served" >&2; exit 1; }
    sleep 0.05
done
[ -S "$tmp/s" ] || { echo "conformance: the socket did not appear" >&2; exit 1; }
"$kit" --socket "$tmp/s" --standin "$address"
