#!/usr/bin/env bash
# `buf breaking` of the contracts of the work tree against the last release tag.
#
# Each side is built into ONE image, so a file is compared with the file of its path, never with whatever module stands at the same
# place in buf.yaml: a new module adds files and hides nothing, and a removed one is files that were deleted, which fails. A module
# removed on purpose is a line of tools/scripts/proto-removed.txt, and only that line leaves it out of the OLD side.
#
#   tools/scripts/proto-breaking.sh [root]      root defaults to the repository of this script
set -euo pipefail
cd "${1:-$(dirname "$0")/../..}"
list=tools/scripts/proto-removed.txt

prev=$(git tag --list 'v[0-9]*' --sort=-v:refname | head -n 1)
if [ -z "$prev" ]; then
    echo "proto-breaking: SKIP: there is no release yet, nothing to compare with"
    exit 0
fi

exclude=()
fail=0
while read -r module release record rest; do
    case "$module" in '' | '#'*) continue ;; esac
    if [ -z "$record" ] || [ -n "$rest" ]; then
        echo "proto-breaking: $list: '$module': a line is: <module> <last release that held it> <record number>" >&2
        fail=1
    elif [ -d "$module" ] && [ -n "$(find "$module" -type f -name '*.proto' -print -quit)" ]; then
        echo "proto-breaking: $list: $module: listed as removed, but the tree still has .proto files there" >&2
        fail=1
    elif [ -z "$(git ls-tree -r --name-only "refs/tags/$release" -- "$module" 2>/dev/null)" ]; then
        echo "proto-breaking: $list: $module: the release $release does not hold it" >&2
        fail=1
    elif ! ls docs/decisions/"$record"-*.md >/dev/null 2>&1; then
        echo "proto-breaking: $list: $module: there is no record $record" >&2
        fail=1
    elif [ "$release" = "$prev" ]; then
        # A line of an earlier release does nothing: that module is not in the release compared with. It can be deleted.
        # In an image a file has its path below the module, so each file of the module is named.
        while read -r file; do
            exclude+=(--exclude-path "${file#"$module"/}")
        done < <(git ls-tree -r --name-only "refs/tags/$release" -- "$module" | grep '\.proto$')
        echo "proto-breaking: left out of $prev, removed by record $record: $module"
    fi
done <"$list"
[ "$fail" -eq 0 ] || exit 1

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
buf build ".git#tag=$prev" -o "$tmp/old.binpb"
if [ ${#exclude[@]} -gt 0 ]; then
    buf build "$tmp/old.binpb" "${exclude[@]}" -o "$tmp/left.binpb"
    mv "$tmp/left.binpb" "$tmp/old.binpb"
fi
buf build . -o "$tmp/new.binpb"
buf breaking "$tmp/new.binpb" --against "$tmp/old.binpb"
echo "proto-breaking: no break since $prev"
