#!/usr/bin/env bash
# Runs the conformance kit of the large file port against the thin main of this driver, through its UNIX socket, over a scratch
# directory (just conformance). It runs the kit twice: against the program as it is, which refuses every delete, and against the
# program with --allow-delete.
#
#   largefile/fs/conformance.sh PATH-TO-largefile-conformance
set -euo pipefail
kit=${1:?usage: conformance.sh PATH-TO-largefile-conformance}
cd "$(dirname "$0")"
# A UNIX socket path holds about 108 bytes: the temporary directory is a short one.
tmp=$(mktemp -d /tmp/atoom-largefile-fs.XXXXXX)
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
go build -o "$tmp/fs" ./cmd/fs
mkdir -m 0750 "$tmp/root"
run() { # the flag of the program, the flag of the kit
    rm -f "$tmp/s"
    "$tmp/fs" serve --socket "$tmp/s" --root "$tmp/root" ${1:+"$1"} &
    pid=$!
    for _ in $(seq 1 200); do
        [ -S "$tmp/s" ] && break
        kill -0 "$pid" 2>/dev/null || { echo "conformance: the driver exited before it served" >&2; exit 1; }
        sleep 0.05
    done
    [ -S "$tmp/s" ] || { echo "conformance: the socket did not appear" >&2; exit 1; }
    "$kit" --socket "$tmp/s" ${2:+"$2"}
    stop
}
run "" ""
run --allow-delete --delete
