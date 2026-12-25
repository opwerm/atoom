#!/usr/bin/env bash
# Runs the conformance kit of the key port (the binary key-conformance) against the AWS KMS driver as it is released: through a socket of
# atoom-aws, over the KMS fake of the driver's tests (key/awskms/internal/kmsfake) run as a process, over h2c and over HTTP/1.1. The
# other key drivers run the kit in their own tests. The kit runs on Linux only: see below.
#
#   tools/scripts/conformance-key.sh
set -euo pipefail
cd "$(dirname "$0")/../.."

tmp=$(mktemp -d "${TMPDIR:-/tmp}/atoom-ck.XXXXXX")
pids=()
cleanup() {
    for p in "${pids[@]}"; do kill "$p" 2>/dev/null || true; done
    for p in "${pids[@]}"; do wait "$p" 2>/dev/null || true; done
    rm -rf "$tmp"
}
trap cleanup EXIT

wait_for() { # description command...
    local what=$1
    shift
    for _ in $(seq 1 150); do
        if "$@" >/dev/null 2>&1; then return 0; fi
        sleep 0.2
    done
    echo "::error::conformance-key: $what did not come up in 30 seconds" >&2
    return 1
}

(cd key/conformance && go build -o "$tmp/key-conformance" ./cmd/key-conformance)
(cd key/awskms && go build -o "$tmp/kmsserver" ./internal/kmsfake/cmd/kmsserver)
(cd programs/aws && CGO_ENABLED=0 go build -o "$tmp/atoom-aws" ./cmd/aws)

"$tmp/kmsserver" --url-file "$tmp/kms.url" &
pids+=($!)
wait_for "the KMS fake" test -s "$tmp/kms.url"
"$tmp/key-conformance" --print-declaration >"$tmp/purposes.json"
cat >"$tmp/atoom-aws.json" <<JSON
{"drivers": [{"name": "kit", "driver": "key-awskms", "socket": "$tmp/kms.sock", "endpoint": "$(cat "$tmp/kms.url")",
  "settings": {"purposes": "$tmp/purposes.json", "createKeys": true, "aliasPrefix": "ci/kit"}}]}
JSON
# The kit's declaration has a purpose that agrees, so the process hardens itself before it serves (record 0055), and that is Linux only: on
# another system it must refuse to start. There is no switch that lets it run unhardened, so that refusal is all there is to see here.
if [ "$(uname -s)" != Linux ]; then
    status=0
    AWS_REGION=us-east-1 AWS_ACCESS_KEY_ID=conformance AWS_SECRET_ACCESS_KEY=conformance \
        "$tmp/atoom-aws" serve --config "$tmp/atoom-aws.json" 2>"$tmp/refused" || status=$?
    if [ "$status" != 1 ] || ! grep -q 'hardening is Linux only' "$tmp/refused"; then
        echo "::error::conformance-key: a declaration that agrees was not refused on $(uname -s) (status $status): $(cat "$tmp/refused")" >&2
        exit 1
    fi
    echo "conformance-key: SKIP: the kit is not run: its declaration has a purpose that agrees, which atoom-aws serves only hardened, on Linux (record 0055); it refused to start here, as it must"
    exit 0
fi
# The credentials are placeholders that the fake does not check.
AWS_REGION=us-east-1 AWS_ACCESS_KEY_ID=conformance AWS_SECRET_ACCESS_KEY=conformance \
    "$tmp/atoom-aws" serve --config "$tmp/atoom-aws.json" &
pids+=($!)
wait_for "atoom-aws" "$tmp/atoom-aws" ready --config "$tmp/atoom-aws.json"
echo "conformance-key: key-conformance against key/awskms (atoom-aws, over the KMS fake), h2c"
"$tmp/key-conformance" --socket "$tmp/kms.sock"
echo "conformance-key: the same over HTTP/1.1"
"$tmp/key-conformance" --socket "$tmp/kms.sock" --http1
echo "conformance-key: done"
