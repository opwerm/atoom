#!/usr/bin/env bash
# Runs the conformance kit of the search port against the thin main of this driver, through its two UNIX sockets (just conformance).
#
#   search/sqlite/conformance.sh PATH-TO-search-conformance
set -euo pipefail
kit=${1:?usage: conformance.sh PATH-TO-search-conformance}
cd "$(dirname "$0")"
# A UNIX socket path holds about 108 bytes: the temporary directory is a short one.
tmp=$(mktemp -d /tmp/atoom-search-sqlite.XXXXXX)
pid=""
cleanup() {
    if [ -n "$pid" ]; then kill "$pid" 2>/dev/null || true; wait "$pid" 2>/dev/null || true; fi
    rm -rf "$tmp"
}
trap cleanup EXIT
go build -o "$tmp/sqlite" ./cmd/sqlite
"$kit" --print-declaration >"$tmp/declaration.json"
"$tmp/sqlite" serve --db "$tmp/search.db" --declaration "$tmp/declaration.json" --socket "$tmp/w" --read-socket "$tmp/r" &
pid=$!
for _ in $(seq 1 200); do
    [ -S "$tmp/w" ] && [ -S "$tmp/r" ] && break
    kill -0 "$pid" 2>/dev/null || { echo "conformance: the driver exited before it served" >&2; exit 1; }
    sleep 0.05
done
[ -S "$tmp/w" ] && [ -S "$tmp/r" ] || { echo "conformance: the sockets did not appear" >&2; exit 1; }
"$kit" --socket "$tmp/w" --read-socket "$tmp/r"
