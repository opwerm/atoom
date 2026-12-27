#!/usr/bin/env bash
# tools/scripts/proto-breaking.sh on a repository made here: what it must pass, and what it must fail with the reason, so that a check
# that passes everything fails this test. It needs git and buf, and no network.
#
#   tools/scripts/proto-breaking-test.sh
set -euo pipefail
check=$(cd "$(dirname "$0")" && pwd)/proto-breaking.sh
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
g() { git -C "$repo" -c user.name=test -c user.email=test@example.com "$@"; }

# module <name> <type of its field>
module() {
    mkdir -p "$repo/$1/proto/atoom/$1/v1alpha1"
    printf 'syntax = "proto3";\npackage atoom.%s.v1alpha1;\nmessage M {\n  %s f = 1;\n}\n' "$1" "$2" >"$repo/$1/proto/atoom/$1/v1alpha1/$1.proto"
}
# modules <name>...: the buf.yaml
modules() {
    { echo 'version: v2'; echo 'modules:'; for m in "$@"; do echo "  - path: $m/proto"; done; echo 'breaking:'; echo '  use: [FILE]'; } >"$repo/buf.yaml"
}
# listed <line>...
listed() { printf '%s\n' "# removed" "$@" >"$repo/tools/scripts/proto-removed.txt"; }
release() { g add -A && g commit -qm "$1" && g tag "$1"; }
# begin: the release v0.1.0 holds the modules alpha, gone and zulu.
begin() {
    repo=$tmp/$1
    mkdir -p "$repo/tools/scripts" "$repo/docs/decisions"
    git init -q "$repo"
    touch "$repo/docs/decisions/0001-a-record.md"
    module alpha string && module gone string && module zulu string
    modules alpha gone zulu
    listed
    release v0.1.0
}
remove_gone() { rm -rf "$repo/gone" && modules alpha zulu; }

fail=0
# want <case> <exit 0|1> <text of the output>
want() {
    local out rc=0
    out=$(bash "$check" "$repo" 2>&1) || rc=1
    if [ "$rc" -eq "$2" ] && grep -qF -- "$3" <<<"$out"; then
        echo "ok   $1"
    else
        echo "FAIL $1: exit $rc, want $2 with \"$3\":" >&2
        echo "$out" >&2
        fail=1
    fi
}
entry='gone/proto v0.1.0 0001'

begin unchanged
want "nothing changed" 0 "no break since v0.1.0"

begin listed
remove_gone && listed "$entry"
want "a listed removal" 0 "no break since v0.1.0"

# The line alone must not leave a module that is there out of the comparison.
begin kept
listed "$entry" && module gone int64
want "a listed module that is still there" 1 "the tree still has .proto files there"

begin unlisted
remove_gone
want "an unlisted removal" 1 "atoom/gone/v1alpha1/gone.proto"

# The same count of modules under other names, and a new one that stands where another stood.
begin added
remove_gone && listed "$entry" && module bravo string && modules alpha bravo zulu
want "a removal and a new module" 0 "no break since v0.1.0"

begin field
remove_gone && listed "$entry" && module bravo string && modules alpha bravo zulu && module zulu int64
want "a field that changed, beside a listed removal and a new module" 1 'atoom/zulu/v1alpha1/zulu.proto'

begin wrong
remove_gone && listed 'gone/proto v0.0.9 0001'
want "a line that names a release without the module" 1 "the release v0.0.9 does not hold it"

begin record
remove_gone && listed 'gone/proto v0.1.0 0002'
want "a line that names no record" 1 "there is no record 0002"

begin past
remove_gone && listed "$entry"
release v0.2.0
want "a line of an earlier release" 0 "no break since v0.2.0"
# It excuses nothing: the module comes back, is released, and is removed again.
module gone string && modules alpha gone zulu
release v0.3.0
remove_gone
want "a line of an earlier release does not excuse a later removal" 1 "atoom/gone/v1alpha1/gone.proto"

# Removed calls: the module svc has a service of the calls Keep, Gone and Lost.
# service <call>...
service() {
    mkdir -p "$repo/svc/proto/atoom/svc/v1alpha1"
    {
        printf 'syntax = "proto3";\npackage atoom.svc.v1alpha1;\nservice S {\n'
        for c in "$@"; do echo "  rpc $c(${c}Request) returns (${c}Response);"; done
        echo '}'
        for c in "$@"; do printf 'message %sRequest {}\nmessage %sResponse {}\n' "$c" "$c"; done
    } >"$repo/svc/proto/atoom/svc/v1alpha1/svc.proto"
}
listed_calls() { printf '%s\n' "# removed" "$@" >"$repo/tools/scripts/proto-removed-calls.txt"; }
begin_calls() {
    begin "$1"
    service Keep Gone Lost && modules alpha gone zulu svc
    release v0.2.0
}
calls_entry='atoom.svc.v1alpha1.S Gone,Lost v0.2.0 0001'

begin_calls calls
service Keep && listed_calls "$calls_entry"
want "listed removed calls" 0 "no break since v0.2.0"

begin_calls calls_unlisted
service Keep
want "removed calls with no line" 1 'RPC "Gone" on service "S" was deleted'

begin_calls calls_other
service Keep && listed_calls "$calls_entry" && module zulu int64
want "another break beside listed removed calls" 1 'atoom/zulu/v1alpha1/zulu.proto'

begin_calls calls_part
service Keep && listed_calls 'atoom.svc.v1alpha1.S Gone v0.2.0 0001'
want "a removed call that the line does not name" 1 'RPC "Lost" on service "S" was deleted'

begin_calls calls_kept
service Keep Lost && listed_calls "$calls_entry"
want "a listed call that is still there" 1 "atoom.svc.v1alpha1.S.Lost: listed as removed, but it was not removed"

begin_calls calls_record
service Keep && listed_calls 'atoom.svc.v1alpha1.S Gone,Lost v0.2.0 0002'
want "a line of calls that names no record" 1 "there is no record 0002"

begin_calls calls_past
service Keep && listed_calls 'atoom.svc.v1alpha1.S Gone,Lost v0.1.0 0001'
want "a line of calls of an earlier release does nothing" 1 'RPC "Gone" on service "S" was deleted'

exit "$fail"
