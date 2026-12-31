#!/usr/bin/env bash
# Starts every program that is released as a Lambda extension zip (the column `lambda` of tools/release/drivers.tsv) the way Lambda does,
# without Lambda: by its name, with no argument, beside a stand-in of the Extensions API and under a filter that refuses the one step of the
# hardening that Lambda refuses (tools/shapes, record 0085). The programs are built for this machine, Go without cgo and Rust as cargo
# builds it. store/memory is started too, though it has no zip. Linux only: Lambda is.
#
#   tools/scripts/conformance-lambda.sh
set -euo pipefail
cd "$(dirname "$0")/../.."

if [ "$(uname -s)" != Linux ]; then
    echo "conformance-lambda: SKIP: the stand-in of Lambda is Linux only; this is $(uname -s)"
    exit 0
fi

tmp=$(mktemp -d "${TMPDIR:-/tmp}/atoom-conf-lambda.XXXXXX")
trap 'rm -rf "$tmp"' EXIT

crates=()
while IFS=$'\t' read -r id lang dir target _ _ lambda _; do
    case "$id" in '#'* | '') continue ;; esac
    [ "$lambda" = extension ] || continue
    mkdir "$tmp/$id"
    case "$lang" in
        go) (cd "$dir" && CGO_ENABLED=0 go build -o "$tmp/$id/atoom-$id" "$target") ;;
        rust) crates+=("$id $target") ;;
    esac
done <tools/release/drivers.tsv
# store/memory has no zip (record 0053), but its program keeps the extension mode, so it is built and started all the same.
mkdir "$tmp/store-memory"
crates+=("store-memory atoom-store-memory:store-memory")
for c in "${crates[@]}"; do
    id=${c%% *} target=${c#* }
    cargo build --locked -p "${target%%:*}" --bin "${target##*:}"
    cp "${CARGO_TARGET_DIR:-$PWD/target}/debug/${target##*:}" "$tmp/$id/atoom-$id"
done

echo "conformance-lambda: $(find "$tmp" -name 'atoom-*' -type f | wc -l) extensions"
cd tools
ATOOM_LAMBDA_PROGRAMS=$tmp go test -count=1 -v -run "^TestEveryReleasedExtension" ./shapes | grep -vE '^=== '
