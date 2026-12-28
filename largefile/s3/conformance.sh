#!/usr/bin/env bash
# Runs the conformance kit of the large file port against this driver as atoom-aws serves it, through its UNIX socket, over the
# in-memory S3 fake of the blob driver's tests run as a process (just conformance). Nothing reaches AWS: the endpoint is the fake's,
# and the credentials are placeholders the fake does not check.
#
#   largefile/s3/conformance.sh PATH-TO-largefile-conformance
set -euo pipefail
kit=${1:?usage: conformance.sh PATH-TO-largefile-conformance}
cd "$(dirname "$0")/../.."
# A UNIX socket path holds about 108 bytes: the temporary directory is a short one.
tmp=$(mktemp -d /tmp/atoom-largefile-s3.XXXXXX)
pids=()
cleanup() {
    for p in "${pids[@]}"; do kill "$p" 2>/dev/null || true; done
    for p in "${pids[@]}"; do wait "$p" 2>/dev/null || true; done
    rm -rf "$tmp"
}
trap cleanup EXIT
wait_for() { # what, test...
    local what=$1
    shift
    for _ in $(seq 1 200); do
        if "$@"; then return 0; fi
        sleep 0.05
    done
    echo "conformance: $what did not come up" >&2
    exit 1
}
(cd programs/aws && CGO_ENABLED=0 go build -o "$tmp/atoom-aws" ./cmd/aws)
(cd blob/s3 && go build -o "$tmp/s3server" ./internal/s3fake/cmd/s3server)
"$tmp/s3server" --url-file "$tmp/s3.url" --bucket conformance &
pids+=($!)
wait_for "the S3 fake" test -s "$tmp/s3.url"
printf '{"drivers":[{"name":"kit","driver":"largefile-s3","socket":"%s","endpoint":"%s","settings":{"bucket":"conformance","prefix":"kit/","pathStyle":true}}]}\n' \
    "$tmp/s" "$(cat "$tmp/s3.url")" >"$tmp/s3.json"
AWS_REGION=us-east-1 AWS_ACCESS_KEY_ID=conformance AWS_SECRET_ACCESS_KEY=conformance \
    "$tmp/atoom-aws" serve --config "$tmp/s3.json" &
pids+=($!)
wait_for "the driver" test -S "$tmp/s"
"$kit" --socket "$tmp/s"
