#!/usr/bin/env bash
# Runs the conformance kit of the key port against the thin main of this driver, through its UNIX socket (just conformance), with a real
# seal service behind it: tools/interop/sealservice, a seal block over key/software and store/memory. The driver asks it over TLS on a
# loopback port with a token, and then over its UNIX socket.
#
#   key/service/conformance.sh PATH-TO-key-conformance
set -euo pipefail
kit=${1:?usage: conformance.sh PATH-TO-key-conformance}
cd "$(dirname "$0")"
# The thin main hardens for a root (records 0049 and 0055), and that is Linux only: elsewhere this run has nothing to start.
if [ "$(uname -s)" != Linux ]; then
    echo "conformance: skipped: the key kit against key/service starts a thin main, which hardens and runs on Linux only (record 0049)"
    exit 0
fi
# A UNIX socket path holds about 108 bytes: the temporary directory is a short one.
tmp=$(mktemp -d /tmp/atoom-key-service.XXXXXX)
service="" driver=""
stop() { if [ -n "$1" ]; then kill "$1" 2>/dev/null || true; wait "$1" 2>/dev/null || true; fi; }
cleanup() {
    stop "$driver"
    stop "$service"
    rm -rf "$tmp"
}
trap cleanup EXIT
go build -o "$tmp/service" ./cmd/service
(cd ../../tools/interop && go build -o "$tmp/sealservice" ./sealservice)
wait_for() { # test path pid what
    for _ in $(seq 1 200); do
        test "$1" "$2" && return 0
        kill -0 "$3" 2>/dev/null || { echo "conformance: $4 exited before it served" >&2; exit 1; }
        sleep 0.05
    done
    echo "conformance: $4 did not serve" >&2
    exit 1
}
(umask 077 && printf 'conformance-%s-%s' $$ $RANDOM$RANDOM >"$tmp/token")
"$tmp/sealservice" --dir "$tmp" &
service=$!
wait_for -s "$tmp/address" "$service" "the seal service"

# The kit's root purposes alone: the driver has no signing and no agreeing key and refuses a declaration of one.
"$kit" --print-declaration --root | jq '{purposes: [.purposes[] | select(.algorithm == "ROOT")]}' >"$tmp/purposes.json"
run_kit() { # the flags that name the seal service
    "$tmp/service" serve --socket "$tmp/s" --seal-purpose keys --purposes "$tmp/purposes.json" "$@" &
    driver=$!
    wait_for -S "$tmp/s" "$driver" "the driver"
    "$kit" --socket "$tmp/s"
    echo "conformance: the same over HTTP/1.1"
    "$kit" --socket "$tmp/s" --http1
    stop "$driver"
    driver=""
    rm -f "$tmp/s"
}
echo "conformance: the seal service over TLS"
run_kit --address "$(cat "$tmp/address")" --ca-file "$tmp/ca.pem" --token-file "$tmp/token"
echo "conformance: the seal service over its UNIX socket"
run_kit --address "unix:$tmp/seal"
