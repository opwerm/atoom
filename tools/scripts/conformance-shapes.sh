#!/usr/bin/env bash
# One small program made of atoom's parts (tools/interop/example) does the same work in every installation shape: as one program alone, on one
# machine, on three boards with rqlite, in two restricted containers on PostgreSQL, and as an AWS Lambda function on DynamoDB and KMS, with
# stand-ins for AWS. The test (tools/shapes) then kills parts of each installation. It prints the memory that the programs use. Linux only.
#
#   tools/scripts/conformance-shapes.sh
#
# ATOOM_REQUIRE_SHAPES=1 turns a missing rqlited (`just rqlite-fetch`) and a missing container runtime into a failure; without it the shapes
# that need them are left out and the run says so. CI sets it on Linux.
set -euo pipefail
cd "$(dirname "$0")/../.."
. tools/scripts/images.sh

if [ "$(uname -s)" != Linux ]; then
    echo "conformance-shapes: SKIP: the shapes are tested on Linux only; this is $(uname -s)"
    exit 0
fi

tmp=$(mktemp -d "${TMPDIR:-/tmp}/atoom-conf-shapes.XXXXXX")
image=
cleanup() {
    if [ -n "$image" ]; then docker image rm --force "$image" >/dev/null 2>&1 || true; fi
    rm -rf "$tmp"
}
trap cleanup EXIT

missing() { # what
    if [ -n "${ATOOM_REQUIRE_SHAPES:-}" ]; then
        echo "::error::conformance-shapes: there is no $1 and the run is required to use it" >&2
        exit 1
    fi
    echo "conformance-shapes: SKIP: the shapes that need $1"
}

case "$(uname -m)" in
    x86_64) arch=amd64 ;;
    *) arch=arm64 ;;
esac
skip=()
rqlited=.cache/rqlite/linux-$arch/rqlited
if [ -x "$rqlited" ]; then
    cp "$rqlited" "$tmp/rqlited"
else
    missing "rqlited (just rqlite-fetch)"
    skip+=(TestOneMachine TestThreeBoards)
fi

export CGO_ENABLED=0
(cd tools/interop && go build -o "$tmp/example" ./example)
(cd programs/aws && go build -o "$tmp/atoom-aws" ./cmd/aws)
(cd key/awskms && go build -o "$tmp/kmsserver" ./internal/kmsfake/cmd/kmsserver)
cargo build --locked -p atoom-store-rqlite
cp "${CARGO_TARGET_DIR:-$PWD/target}/debug/store-rqlite" "$tmp/"

if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then
    pull_image "${dynamodb_image[@]}"
    export ATOOM_SHAPES_DYNAMODB_IMAGE=$pulled
    pull_image "${postgres_image[@]}"
    export ATOOM_SHAPES_POSTGRES_IMAGE=$pulled
    # An image with the executable and nothing else.
    image=localhost/atoom-shapes-example:$$
    tar -C "$tmp" -cf - example | docker import --change 'ENTRYPOINT ["/example"]' - "$image" >/dev/null
    export ATOOM_SHAPES_EXAMPLE_IMAGE=$image
else
    missing "container runtime"
fi

cd tools
ATOOM_SHAPES_PARTS=$tmp go test -count=1 -v -skip "^($(IFS='|'; echo "${skip[*]:-none}"))\$|^TestEveryReleasedExtension" ./shapes | grep -vE '^=== '
