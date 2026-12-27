#!/usr/bin/env bash
# `buf breaking` of the contracts of the work tree against the last release tag.
#
# Each side is built into ONE image, so a file is compared with the file of its path, never with whatever module stands at the same
# place in buf.yaml: a new module adds files and hides nothing, and a removed one is files that were deleted, which fails. A module
# removed on purpose is a line of tools/scripts/proto-removed.txt, and only that line leaves it out of the OLD side.
# Calls removed on purpose from a service are a line of tools/scripts/proto-removed-calls.txt: for that line only, the findings
# "RPC deleted" of those calls and "message deleted" of their <Call>Request and <Call>Response are not failures.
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

# The removed calls: what each line excuses, as patterns of whole findings of `buf breaking`.
calls_list=tools/scripts/proto-removed-calls.txt
excused=() # patterns
listed=()  # the pattern of the deleted RPC of each listed call, which must be found
names=()   # its name, for the messages
if [ -f "$calls_list" ]; then
    while read -r service calls release record rest; do
        case "$service" in '' | '#'*) continue ;; esac
        if [ -z "$record" ] || [ -n "$rest" ] || ! [[ $service =~ ^([a-z0-9]+\.)+[A-Za-z0-9]+$ ]] || ! [[ $calls =~ ^[A-Za-z0-9]+(,[A-Za-z0-9]+)*$ ]]; then
            echo "proto-breaking: $calls_list: '$service': a line is: <package.Service> <Call>[,<Call>...] <last release that held them> <record number>" >&2
            fail=1
        elif ! git rev-parse -q --verify "refs/tags/$release" >/dev/null; then
            echo "proto-breaking: $calls_list: $service: there is no release $release" >&2
            fail=1
        elif ! ls docs/decisions/"$record"-*.md >/dev/null 2>&1; then
            echo "proto-breaking: $calls_list: $service: there is no record $record" >&2
            fail=1
        elif [ "$release" = "$prev" ]; then
            # As above, a line of an earlier release does nothing and can be deleted.
            package=${service%.*}
            where="^${package//.//}/[^/:]+\\.proto:[0-9]+:[0-9]+:Previously present"
            IFS=, read -r -a each <<<"$calls"
            for call in "${each[@]}"; do
                rpc="$where RPC \"$call\" on service \"${service##*.}\" was deleted\\.\$"
                excused+=(-e "$rpc" -e "$where message \"$call(Request|Response)\" was deleted from file\\.\$")
                listed+=("$rpc")
                names+=("$service.$call")
            done
            echo "proto-breaking: left out of $prev, removed by record $record: $service $calls"
        fi
    done <"$calls_list"
fi
[ "$fail" -eq 0 ] || exit 1

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
buf build ".git#tag=$prev" -o "$tmp/old.binpb"
if [ ${#exclude[@]} -gt 0 ]; then
    buf build "$tmp/old.binpb" "${exclude[@]}" -o "$tmp/left.binpb"
    mv "$tmp/left.binpb" "$tmp/old.binpb"
fi
buf build . -o "$tmp/new.binpb"
rc=0
findings=$(buf breaking "$tmp/new.binpb" --against "$tmp/old.binpb" --error-format=text) || rc=$?
# 100 is buf's status for findings; anything else than that and success is a failure of buf.
if [ "$rc" -ne 0 ] && [ "$rc" -ne 100 ]; then
    printf '%s\n' "$findings"
    exit "$rc"
fi
for i in "${!listed[@]}"; do
    if ! grep -qE -- "${listed[$i]}" <<<"$findings"; then
        echo "proto-breaking: $calls_list: ${names[$i]}: listed as removed, but it was not removed since $prev" >&2
        fail=1
    fi
done
if [ "$rc" -eq 100 ]; then
    if [ ${#excused[@]} -gt 0 ]; then
        findings=$(grep -vE "${excused[@]}" <<<"$findings") || findings=
    fi
    if [ -n "$findings" ]; then
        printf '%s\n' "$findings"
        fail=1
    elif [ ${#excused[@]} -eq 0 ]; then
        fail=1 # findings that buf did not print
    fi
fi
[ "$fail" -eq 0 ] || exit 1
echo "proto-breaking: no break since $prev"
