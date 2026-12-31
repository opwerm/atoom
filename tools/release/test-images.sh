#!/usr/bin/env bash
# Tests of the patience of images.sh with a registry that fails for a moment, against stand-ins for docker and syft on a throw-away copy of
# the tree with two made-up drivers: no registry, no docker and no waiting (every pause comes from a variable, set to 0 here).
# test-candidate.sh runs it (`just release-candidate-test`).
set -euo pipefail
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
fails=0
ok() { echo "test-images: ok: $*"; }
no() { echo "test-images: FAILED: $*" >&2; fails=$((fails + 1)); }

# The tree: the scripts, the templates, a table of two drivers and their tarballs, in a repository of its own.
repo=$tmp/repo
bin=$tmp/bin
mkdir -p "$repo/tools/release" "$repo/deploy/release" "$repo/dist/release" "$bin"
cp "$here/images.sh" "$here/drivers.sh" "$repo/tools/release/"
cp "$here"/../../deploy/release/Dockerfile.*.tmpl "$repo/deploy/release/"
for id in a-one b-two; do
    printf '%s\tgo\ta/%s\t.\tportable\tlinux\t-\t-\t-\t-\t-\tA made-up driver\n' "$id" "$id" >>"$repo/tools/release/drivers.tsv"
    echo "the executable of atoom-$id" >"$tmp/atoom-$id"
    tar -czf "$repo/dist/release/atoom-${id}_1.0.0_linux_amd64.tar.gz" -C "$tmp" "atoom-$id"
done
g() { git -C "$repo" -c user.name=t -c user.email=t@example.invalid -c commit.gpgsign=false "$@"; }
g init -q -b master
g add tools deploy
g commit -q -m tree

cat >"$bin/docker" <<'STUB'
#!/usr/bin/env bash
# A stand-in for docker. FAKE holds its state. A file $FAKE/answers/<image name> holds one answer a line for the next plain
# `imagetools inspect` of that image (404, 403, 503 or ok), and a line `always <code>` stays. FAKE_PUSH_FAILS builds fail first;
# with FAKE_PUSH_HALF a build that fails has written the tag. FAKE_FORGED: the image holds another executable.
set -euo pipefail
name_of() { local r=${1%@*}; r=${r##*/}; echo "${r%%:*}"; }
answer() { # ref: fails as the next answer of the image says
    local f=$FAKE/answers/$(name_of "$1") a
    [ -s "$f" ] || return 0
    a=$(head -n 1 "$f")
    case "$a" in 'always '*) a=${a#always } ;; *) sed -i 1d "$f" ;; esac
    case "$a" in
        404) echo "ERROR: $1: not found" >&2 ;;
        403) echo "ERROR: failed to authorize: unexpected status from GET request: 403 Forbidden" >&2 ;;
        401) echo "ERROR: failed to authorize: unexpected status from GET request: 401 Unauthorized" >&2 ;;
        unauthorized) echo "ERROR: unauthorized: authentication required" >&2 ;;
        denied) echo "ERROR: denied: requested access to the resource is denied" >&2 ;;
        daemon) echo "permission denied while trying to connect to the Docker daemon socket at unix:///var/run/docker.sock" >&2 ;;
        503) echo "ERROR: unexpected status from HEAD request to $1: 503 Service Unavailable" >&2 ;;
        nodigest) echo "Name: $1"; exit 0 ;;
        *) return 0 ;;
    esac
    return 1
}
flaky() { # kind: fails while FAKE_FAIL_<KIND> says so (that many times)
    local var=FAKE_FAIL_$1 left
    left=$(cat "$FAKE/left-$1" 2>/dev/null || echo "${!var:-0}")
    [ "$left" -gt 0 ] || return 0
    echo $((left - 1)) >"$FAKE/left-$1"
    echo "ERROR: unexpected status from GET request ($1): 503 Service Unavailable" >&2
    exit 1
}
write_tag() { # ref revision
    local n
    n=$(name_of "$1")
    printf 'sha256:%s\n' "$(printf '%s' "$1" | sha256sum | cut -d' ' -f1)" >"$FAKE/tag-$n"
    echo "$2" >"$FAKE/revision-$n"
}
case "$1 $2" in
    'buildx inspect') ;;
    'buildx build')
        while [ $# -gt 1 ]; do
            case "$1" in --tag) ref=$2 ;; --metadata-file) meta=$2 ;; esac
            shift
        done
        echo "build $(name_of "$ref")" >>"$FAKE/log"
        rev=$(sed -n 's/.*image\.revision="\([^"]*\)".*/\1/p' "$1/Dockerfile")
        left=$(cat "$FAKE/push-fails" 2>/dev/null || echo "${FAKE_PUSH_FAILS:-0}")
        if [ "$left" -gt 0 ]; then
            echo $((left - 1)) >"$FAKE/push-fails"
            [ -z "${FAKE_PUSH_HALF:-}" ] || write_tag "$ref" "$rev"
            echo "ERROR: failed to push $ref: blob unknown to registry" >&2
            exit 1
        fi
        write_tag "$ref" "$rev"
        printf '{"containerimage.digest":"%s"}\n' "$(cat "$FAKE/tag-$(name_of "$ref")")" >"$meta"
        ;;
    'buildx imagetools')
        case "$4" in
            --format)
                case "$6" in
                    *distroless*) echo '{"config":{"Env":["PATH=/bin"],"WorkingDir":"/home/nonroot"}}' ;;
                    *)
                        flaky FORMAT
                        printf '{"config":{"Labels":{"org.opencontainers.image.revision":"%s"}}}\n' "$(cat "$FAKE/revision-$(name_of "$6")")"
                        ;;
                esac
                ;;
            --raw)
                flaky RAW
                printf '{"manifests":[{"digest":"%s","platform":{"os":"linux","architecture":"amd64"}}]}\n' "${5#*@}" ;;
            *)
                echo "inspect $(name_of "$4")" >>"$FAKE/log"
                answer "$4" || exit 1
                case "$4" in
                    *@*) echo "Name: $4" ;;
                    *)
                        [ -f "$FAKE/tag-$(name_of "$4")" ] || { echo "ERROR: $4: not found" >&2; exit 1; }
                        echo "Digest: $(cat "$FAKE/tag-$(name_of "$4")")"
                        ;;
                esac
                ;;
        esac
        ;;
    'image inspect')
        printf '{"Entrypoint":["/usr/bin/%s"],"User":"65532:65532","Env":["PATH=/bin"],"WorkingDir":"/home/nonroot"}\n' "$(name_of "$5")"
        ;;
    create\ *) name_of "${!#}" ;;
    cp\ *)
        n=${2%%:*}
        d=$(mktemp -d)
        echo "the executable of $n${FAKE_FORGED:+, forged}" >"$d/$n"
        tar -cf - -C "$d" "$n"
        rm -rf "$d"
        ;;
    pull\ *) flaky PULL ;;
    rm\ * | 'image rm') ;;
    *) echo "fake docker: $*" >&2; exit 64 ;;
esac
STUB
cat >"$bin/syft" <<'STUB'
#!/usr/bin/env bash
# A stand-in for syft: FAKE_SYFT_FAILS scans fail first.
set -euo pipefail
echo "scan" >>"$FAKE/log"
[ "$(grep -c '^scan' "$FAKE/log")" -gt "${FAKE_SYFT_FAILS:-0}" ] || { echo "syft: 503 Service Unavailable" >&2; exit 1; }
out=${!#}
echo '{"spdxVersion":"SPDX-2.3"}' >"${out#spdx-json=}"
STUB
chmod +x "$bin/docker" "$bin/syft"
mkdir "$tmp/nosleep"
# shellcheck disable=SC2016 # the stand-in expands these, not this script
printf '#!/usr/bin/env bash\necho "$1" >>"$FAKE/slept"\n' >"$tmp/nosleep/sleep"
chmod +x "$tmp/nosleep/sleep"

export FAKE=$tmp/fake
fresh() { rm -rf "$FAKE" "$repo/dist/images"; mkdir -p "$FAKE/answers"; }
# run NAME=VALUE... -- COMMAND...: images.sh of the tree with the stand-ins and no pause; sets out and rc.
run() {
    local -a env=()
    while [ "$1" != -- ]; do env+=("$1"); shift; done
    shift
    rc=0
    out=$(env PATH="$bin:$PATH" ATOOM_ARCHES=amd64 ATOOM_DRIVERS= ATOOM_RELEASE_TABLE= ATOOM_REGISTRY= \
        ATOOM_REGISTRY_PAUSES='0 0 0' ATOOM_PUSH_PAUSES='0 0 0' ATOOM_CONFIRM_PAUSES='0 0 0' ATOOM_PUBLIC_PAUSES='0 0 0' \
        "${env[@]}" "$repo/tools/release/images.sh" "$@" 2>&1) || rc=$?
}
# run_default NAME=VALUE... -- COMMAND...: the same with the pauses of the script itself, and a stand-in for sleep that only records them
# in $FAKE/slept.
run_default() {
    local -a env=()
    while [ "$1" != -- ]; do env+=("$1"); shift; done
    shift
    rc=0
    out=$(env -u ATOOM_REGISTRY_PAUSES -u ATOOM_PUSH_PAUSES -u ATOOM_CONFIRM_PAUSES -u ATOOM_PUBLIC_PAUSES \
        PATH="$tmp/nosleep:$bin:$PATH" ATOOM_ARCHES=amd64 ATOOM_DRIVERS= ATOOM_RELEASE_TABLE= ATOOM_REGISTRY= \
        "${env[@]}" "$repo/tools/release/images.sh" "$@" 2>&1) || rc=$?
}
slept() { { [ ! -f "$FAKE/slept" ] || tr '\n' ' ' <"$FAKE/slept"; } | sed 's/ $//'; }
count() { grep -c -- "^$1\$" "$FAKE/log" || true; }
says() { grep -qF -- "$1" <<<"$out"; }
held() { # what condition...: the condition is true of the last run
    local what=$1
    shift
    if "$@"; then ok "$what"; else no "$what"; echo "$out" >&2; fi
}

list=$tmp/list
printf 'r.invalid/x/atoom-a-one:1.0.0@sha256:%064d\nr.invalid/x/atoom-b-two:1.0.0@sha256:%064d\n' 1 2 >"$list"

fresh
printf '404\n404\n' >"$FAKE/answers/atoom-b-two"
run -- check-public "$list"
held "check-public: an image that answers 404 twice is public" test "$rc" = 0
held "check-public: only the one that failed is asked again" test "$(count 'inspect atoom-a-one') $(count 'inspect atoom-b-two')" = "1 3"

fresh
echo 'always 404' >"$FAKE/answers/atoom-b-two"
run -- check-public "$list"
held "check-public: an image that always answers 404 fails the job" test "$rc" != 0
held "check-public: it is called not public" says "FAIL not public: r.invalid/x/atoom-b-two"
held "check-public: the error of the last try is shown" says "atoom-b-two:1.0.0@sha256:$(printf '%064d' 2): not found"
held "check-public: it was asked at every try" test "$(count 'inspect atoom-b-two')" = 4

fresh
echo 'always 403' >"$FAKE/answers/atoom-a-one"
run -- check-public "$list"
held "check-public: a private image (403) fails the job as not public" says "1 image(s) are not public"

fresh
echo 'always 503' >"$FAKE/answers/atoom-a-one"
run -- check-public "$list"
held "check-public: a registry that does not answer fails the job" test "$rc" != 0
held "check-public: and it is not called private" says "FAIL not read: r.invalid/x/atoom-a-one"
if says "are not public"; then no "check-public: a 503 was called not public"; else ok "check-public: a 503 is not called not public"; fi

fresh
run FAKE_PUSH_FAILS=1 -- push 1.0.0 r.invalid/x
held "push: a push that fails once is tried again" test "$rc" = 0
held "push: two builds of the first image, one of the second" test "$(count 'build atoom-a-one') $(count 'build atoom-b-two')" = "2 1"
held "push: both are listed" test "$(wc -l <"$repo/dist/release-images.txt")" = 2

fresh
run FAKE_PUSH_FAILS=1 FAKE_PUSH_HALF=1 -- push 1.0.0 r.invalid/x
held "push: a try that failed after the tag was written is kept after the check" says "atoom-a-one:1.0.0 is already there from this commit"
held "push: it is not built again" test "$rc $(count 'build atoom-a-one')" = "0 1"

fresh
run FAKE_PUSH_FAILS=1 FAKE_PUSH_HALF=1 FAKE_FORGED=1 -- push 1.0.0 r.invalid/x
held "push: a half-done tag with another executable is refused" says "a tag is never moved"
held "push: and nothing is pushed over it" test "$rc $(count 'build atoom-a-one')" = "1 1"

fresh
echo 0000000000000000000000000000000000000000 >"$FAKE/revision-atoom-a-one"
printf 'sha256:%064d\n' 7 >"$FAKE/tag-atoom-a-one"
run -- push 1.0.0 r.invalid/x
held "push: a tag of another commit is refused" says "was not built from"
held "push: and nothing is built" test "$rc $(count 'build atoom-a-one')" = "1 0"

fresh
run FAKE_PUSH_FAILS=99 -- push 1.0.0 r.invalid/x
held "push: a push that always fails fails the job" test "$rc" != 0
held "push: after three more tries" test "$(count 'build atoom-a-one')" = 4

fresh
printf '503\n503\n' >"$FAKE/answers/atoom-a-one"
run -- push 1.0.0 r.invalid/x
held "push: a tag that could not be read twice is read again" test "$rc $(count 'build atoom-a-one')" = "0 1"

fresh
echo 'always 503' >"$FAKE/answers/atoom-a-one"
run -- push 1.0.0 r.invalid/x
held "push: nothing is pushed when the tag cannot be read" test "$rc $(count 'build atoom-a-one')" = "1 0"

# After a failed push one "not found" is not enough. The first look finds nothing by itself; the next ones are told 404, though the failed
# try has written the tag.
fresh
printf 'ok\n404\n404\n' >"$FAKE/answers/atoom-a-one"
run FAKE_PUSH_FAILS=1 FAKE_PUSH_HALF=1 -- push 1.0.0 r.invalid/x
held "push: a false 404 after a failed push does not push again" test "$rc $(count 'build atoom-a-one')" = "0 1"
held "push: the image of the failed try is kept" says "atoom-a-one:1.0.0 is already there from this commit"

# An answer without a digest is not an answer.
fresh
echo 'always nodigest' >"$FAKE/answers/atoom-a-one"
run -- push 1.0.0 r.invalid/x
held "push: a look that gives no digest pushes nothing" test "$rc $(count 'build atoom-a-one')" = "1 0"
held "push: and says that nothing is pushed to the tag" says "nothing is pushed to this tag; run the failed job again (docs/release.md)"

fresh
echo 'always daemon' >"$FAKE/answers/atoom-a-one"
run -- push 1.0.0 r.invalid/x
held "push: a docker that may not reach its daemon is not 'no tag'" test "$rc $(count 'build atoom-a-one')" = "1 0"

for code in 401 unauthorized denied; do
    fresh
    echo "always $code" >"$FAKE/answers/atoom-a-one"
    run -- check-public "$list"
    held "check-public: $code is refused: not public" says "1 image(s) are not public"
    fresh
    echo "$code" >"$FAKE/answers/atoom-a-one"
    run -- push 1.0.0 r.invalid/x
    held "push: $code at the first look is no tag, and it is pushed" test "$rc $(count 'inspect atoom-a-one') $(count 'build atoom-a-one')" = "0 1 1"
done

# A kept image, when the registry fails for a moment or for good. The first push makes it; the second finds it.
there() { fresh; run -- push 1.0.0 r.invalid/x; : >"$FAKE/log"; }
for kind in FORMAT RAW PULL; do
    there
    run "FAKE_FAIL_$kind=1" -- push 1.0.0 r.invalid/x
    held "push: a kept image, $kind fails once: kept" test "$rc $(count 'build atoom-a-one')" = "0 0"
done
there
run FAKE_FAIL_FORMAT=99 -- push 1.0.0 r.invalid/x
held "push: a config that cannot be read is said so" says "its config could not be read"
if says "was not built from"; then no "push: an unread config was called another commit's"; else ok "push: an unread config is not called another commit's"; fi
held "push: and the job is to be run again" says "run the failed job again"
for kind in RAW PULL; do
    there
    run "FAKE_FAIL_$kind=99" -- push 1.0.0 r.invalid/x
    held "push: $kind always fails: not proven" says "could not be proven (above)"
    if says "is not this release's image"; then no "push: $kind: an unread image was called another one"; else ok "push: $kind: an unread image is not called another one"; fi
done

# The pauses of the script itself.
fresh
run_default -- push 1.0.0 r.invalid/x
held "default pauses: a release that goes well waits for nothing" test "$rc:$(slept)" = "0:"
fresh
echo 'always 404' >"$FAKE/answers/atoom-a-one"
run_default -- check-public "$list"
held "default pauses: the check that the images are public" test "$(slept)" = "10 20 40 60 80 90"
fresh
run_default FAKE_PUSH_FAILS=99 -- push 1.0.0 r.invalid/x
held "default pauses: a push, and the look before the next one" test "$(slept)" = "10 60 30 30 30 60 30 30 60 60 30 30"
fresh
echo 'always 503' >"$FAKE/answers/atoom-a-one"
run_default -- push 1.0.0 r.invalid/x
held "default pauses: a read" test "$(slept)" = "5 15 30"

fresh
run FAKE_SYFT_FAILS=2 -- sboms "$list" "$tmp/sboms"
held "sboms: a read that fails twice is tried again" test "$rc $(count scan)" = "0 4"

fresh
run FAKE_SYFT_FAILS=99 -- sboms "$list" "$tmp/sboms"
held "sboms: a read that always fails fails the job" test "$rc $(count scan)" = "1 4"
held "sboms: and shows the error" says "syft: 503 Service Unavailable"

[ "$fails" -eq 0 ] || exit 1
echo "test-images: all passed"
