#!/usr/bin/env bash
# Runs the conformance kit of the large file port against the thin main of this driver, through its UNIX socket, over a scratch
# directory (just conformance). The kit writes under a prefix of its own and cannot remove it: the port has no delete yet.
#
#   largefile/fs/conformance.sh PATH-TO-largefile-conformance
set -euo pipefail
kit=${1:?usage: conformance.sh PATH-TO-largefile-conformance}
cd "$(dirname "$0")"
# A UNIX socket path holds about 108 bytes: the temporary directory is a short one.
tmp=$(mktemp -d /tmp/atoom-largefile-fs.XXXXXX)
pid=""
cleanup() {
    if [ -n "$pid" ]; then kill "$pid" 2>/dev/null || true; wait "$pid" 2>/dev/null || true; fi
    rm -rf "$tmp"
}
trap cleanup EXIT
go build -o "$tmp/fs" ./cmd/fs
mkdir -m 0750 "$tmp/root"
"$tmp/fs" serve --socket "$tmp/s" --root "$tmp/root" &
pid=$!
for _ in $(seq 1 200); do
    [ -S "$tmp/s" ] && break
    kill -0 "$pid" 2>/dev/null || { echo "conformance: the driver exited before it served" >&2; exit 1; }
    sleep 0.05
done
[ -S "$tmp/s" ] || { echo "conformance: the socket did not appear" >&2; exit 1; }
"$kit" --socket "$tmp/s"
