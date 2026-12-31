#!/usr/bin/env bash
# The OCI images of the drivers, built from the executables of the tarballs in dist/release (the bytes the candidate built), one image for
# each driver of tools/release/drivers.tsv, named ghcr.io/opwerm/atoom-<id> and tagged <version> (no `latest`, no floating tag):
#
#   tools/release/images.sh context <version>                 render the build contexts into dist/images/<id>/
#   tools/release/images.sh smoke <version>                   build each image for THIS host's architecture (not pushed), run it, check it
#   tools/release/images.sh push <version> [<registry>]       build each as a multi-architecture manifest (linux/amd64, linux/arm64) and push it
#   tools/release/images.sh check-public <list>               pull every image of the list by digest with no credential
#   tools/release/images.sh sboms <list> <directory>          an SPDX SBOM of every image of the list, from the registry (syft)
#
# `push` writes dist/release-images.txt, `<registry>/atoom-<id>:<version>@sha256:<digest>` one a line, and `dist/pushed.txt` as it goes.
# The registry is ghcr.io/opwerm unless ATOOM_REGISTRY or the argument says otherwise (the rehearsal pushes to a throw-away registry
# on a loopback port). An image that is already in the registry under this tag is kept if its revision label is this commit (a run of the
# same release that failed after the push, run again) AND it is an index of exactly the release's platforms whose every image has the
# config the release builds and the tarball's executable byte for byte (the label alone is the word of whoever pushed it); it is refused
# otherwise: a tag is never moved. Its other layers (the base, the libraries) are not proven. Each image carries a BuildKit
# provenance attestation (mode max). Nothing is built here from source: the context holds the executable of the tarball and the template
# of deploy/release (docs/packages.md, "Images").
set -euo pipefail
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
# shellcheck source=tools/release/drivers.sh
. "$here/drivers.sh"
root=$(atoom_root)
cd "$root"

cmd=${1:-}
[ -n "$cmd" ] || { sed -n '2,20p' "${BASH_SOURCE[0]}" >&2; exit 2; }
shift

dist=$root/dist/release
ctxroot=$root/dist/images

# context VERSION: dist/images/<id>/{Dockerfile, linux/amd64/<name>, linux/arm64/<name>}; the executable of each architecture is taken from
# its tarball, so the image holds the bytes that the sums of the release name.
context() {
    local version=$1 id arch tmp commit tmpl desc
    [ -d "$dist" ] || { echo "images: no dist/release: run release-build and release-packages first" >&2; return 1; }
    commit=$(git rev-parse HEAD)
    rm -rf "$ctxroot"
    for id in $(driver_ids); do
        read_driver "$id"
        local name
        name=$(binary_name "$id")
        case "$build" in portable) tmpl=static ;; native:*) tmpl=native ;; esac
        mkdir -p "$ctxroot/$id"
        for arch in $(release_arches); do
            tmp=$ctxroot/$id/linux/$arch
            mkdir -p "$tmp"
            tar -xzf "$dist/$(tarball_name "$id" "$version" linux "$arch")" -C "$tmp" "$name"
        done
        desc=${summary//|/\\|}
        desc=${desc//&/\\&}
        sed -e "s|@NAME@|$name|g" -e "s|@VERSION@|$version|g" -e "s|@REVISION@|$commit|g" -e "s|@DESCRIPTION@|$desc|g" \
            "deploy/release/Dockerfile.$tmpl.tmpl" >"$ctxroot/$id/Dockerfile"
        grep -q '@[A-Z]*@' "$ctxroot/$id/Dockerfile" && { echo "images: $id: a word of the template is not replaced" >&2; return 1; }
    done
    echo "images: contexts for $(driver_ids | wc -l) images in dist/images"
}

host_arch() { case "$(uname -m)" in x86_64) echo amd64 ;; aarch64 | arm64) echo arm64 ;; *) echo "images: unsupported machine $(uname -m)" >&2; return 1 ;; esac; }

smoke() {
    local version=$1 arch id tag out user
    arch=$(host_arch)
    context "$version"
    for id in $(driver_ids); do
        read_driver "$id"
        tag=atoom-smoke/$(image_name "$id"):$version
        docker buildx build --quiet --platform "linux/$arch" --load --tag "$tag" "$ctxroot/$id" >/dev/null
        out=$(docker run --rm "$tag" --version 2>&1) || { echo "FAIL $id: the image does not run --version: $out" >&2; return 1; }
        case "$out" in *"$version"*) ;; *) echo "FAIL $id: the image says \"$out\", not $version" >&2; return 1 ;; esac
        user=$(docker inspect --format '{{.Config.User}}' "$tag")
        [ "$user" = 65532:65532 ] || { echo "FAIL $id: the image runs as '$user', not 65532:65532" >&2; return 1; }
        [ "$(docker inspect --format '{{json .Config.Entrypoint}}' "$tag")" = "[\"/usr/bin/$(binary_name "$id")\"]" ] ||
            { echo "FAIL $id: the entrypoint is not the executable" >&2; return 1; }
        for l in title description version revision source licenses; do
            [ -n "$(docker inspect --format "{{index .Config.Labels \"org.opencontainers.image.$l\"}}" "$tag")" ] ||
                { echo "FAIL $id: the label org.opencontainers.image.$l is missing" >&2; return 1; }
        done
        echo "ok   $id: $(binary_name "$id") --version: $out (uid 65532, labels)"
        docker image rm "$tag" >/dev/null 2>&1 || true
    done
    echo "images: every image runs on linux/$arch"
}

# A builder that can make a multi-architecture manifest with attestations: the docker driver cannot (without the containerd image store).
builder() {
    local name=atoom-release
    if ! docker buildx inspect "$name" >/dev/null 2>&1; then
        docker buildx create --name "$name" --driver docker-container --driver-opt network=host >/dev/null
    fi
    echo "$name"
}

# A registry fails for a moment now and then, so a call to one is tried again after each of these pauses, in seconds (none when the list
# is empty; the tests set them to 0): a read, a push (three more tries at most) and the question whether the images are public.
read_pauses=${ATOOM_REGISTRY_PAUSES-5 15 30}
push_pauses=${ATOOM_PUSH_PAUSES-10 30 60}
confirm_pauses=${ATOOM_CONFIRM_PAUSES-60 30 30} # before a push again, while the tag of a failed one is not seen
public_pauses=${ATOOM_PUBLIC_PAUSES-10 20 40 60 80 90}

# is_refusal TEXT: the error of docker says that the registry refused: 401, 403 or no such thing. Anything else (a 5xx, no connection, a
# time-out) is a registry that did not answer properly. So is a docker that may not reach its own daemon or files, which says "permission
# denied" and has asked no registry.
is_refusal() {
    ! grep -qiE 'permission denied|docker daemon|docker\.sock' <<<"$1" || return 1
    grep -qiE '401 Unauthorized|403 Forbidden|404 Not Found|unauthorized|denied|: not found|manifest unknown|name unknown' <<<"$1"
}

# registry_read COMMAND...: a command that only reads a registry, tried again after each of read_pauses. Its standard output is that of
# the try that worked; the error of the last try is shown when none did.
registry_read() {
    local pause out err
    err=$(mktemp)
    for pause in $read_pauses ""; do
        if out=$("$@" 2>"$err"); then
            rm -f "$err"
            [ -z "$out" ] || printf '%s\n' "$out"
            return 0
        fi
        [ -n "$pause" ] || break
        echo "images: a read of a registry failed, trying again in $pause s: $(tail -n 1 "$err")" >&2
        sleep "$pause"
    done
    cat "$err" >&2
    rm -f "$err"
    return 1
}

# tag_digest REF: the digest the tag holds, or nothing when the registry says that there is no such image (or refuses: ghcr.io answers 403
# for a package that does not exist yet). A registry that did not answer properly is asked again, and after the last try this fails: a tag
# that could not be read is not pushed over.
tag_digest() {
    local ref=$1 pause out digest
    for pause in $read_pauses ""; do
        if out=$(docker buildx imagetools inspect "$ref" 2>&1); then
            # An answer without a digest says nothing about the tag: it is asked again, and is never a reason to push.
            digest=$(awk '/^Digest:/ { print $2; exit }' <<<"$out")
            [ -z "$digest" ] || { echo "$digest"; return 0; }
        elif is_refusal "$out"; then
            return 0
        fi
        [ -n "$pause" ] || break
        echo "images: $ref: the registry did not answer properly, trying again in $pause s: $(tail -n 1 <<<"$out")" >&2
        sleep "$pause"
    done
    echo "images: $ref: the registry did not answer properly: nothing is pushed to this tag; run the failed job again (docs/release.md): $out" >&2
    return 1
}

# revision_of REF: the revision label of the first platform's config of the image, or nothing when it has none. Fails when the config
# could not be read, which says nothing about where the image is from.
revision_of() {
    local json
    json=$(registry_read docker buildx imagetools inspect --format '{{json .Image}}' "$1") && [ -n "$json" ] || return 1
    jq -r 'if type == "object" and has("config") then . else (to_entries[0].value // {}) end | .config.Labels["org.opencontainers.image.revision"] // empty' <<<"$json" 2>/dev/null
}

# this_release REPO DIGEST ID: the image REPO@DIGEST (the index the push read, so every check reads the same bytes) is this release's
# image of ID, as far as this can tell without building it. The revision label is the image's own word, and anyone who can push to the
# package can write it, so it proves nothing; this holds the image to what the release builds:
#   - an index whose platforms are exactly the release's architectures (attestations aside), none more and none missing;
#   - for each platform, the config the rendered Dockerfile of the context makes: its ENTRYPOINT exactly, its USER, no Cmd, and the Env and
#     WorkingDir of the base image the Dockerfile names (pinned by digest) for that platform (a template that sets ENV, WORKDIR or CMD is
#     refused here, since this does not compute them);
#   - for each platform, /usr/bin/<name> byte for byte the executable of the context (dist/images/<id>/linux/<arch>/<name>, the tarball's).
# The other layers (the base, a library such as libpcsclite1) are NOT proven: an image that holds the right executable and config over
# another base passes. Each platform's image is pulled by digest and read from a container that is created and never started, so nothing
# of it runs. Says why and returns 1 when anything differs, and 2 when a read of the registry or a pull failed, so nothing is proven.
this_release() {
    local repo=$1 have=$2 id=$3 name raw arch arches digest img cid got want dockerfile entry user base basecfg cfg extra
    name=$(binary_name "$id")
    dockerfile=$ctxroot/$id/Dockerfile
    arches=$(release_arches)
    [ -n "$arches" ] || { echo "images: the release has no architecture: nothing to hold $repo@$have to" >&2; return 1; }
    if grep -qE '^(ENV|WORKDIR|CMD)[[:space:]]' "$dockerfile"; then
        echo "images: $dockerfile sets ENV, WORKDIR or CMD, which the check of a kept image does not compute" >&2
        return 1
    fi
    entry=$(sed -n 's/^ENTRYPOINT[[:space:]]*//p' "$dockerfile" | tail -n 1 | jq -c . 2>/dev/null) || entry=
    user=$(sed -n 's/^USER[[:space:]]*//p' "$dockerfile" | tail -n 1)
    base=$(awk '$1 == "FROM" { for (i = 2; i <= NF; i++) if ($i !~ /^--/) { ref = $i; break } } END { print ref }' "$dockerfile")
    [ -n "$entry" ] && [ -n "$user" ] && [[ "$base" == *@sha256:* ]] ||
        { echo "images: $dockerfile: no ENTRYPOINT, USER or digest-pinned base to hold the image to" >&2; return 1; }
    basecfg=$(registry_read docker buildx imagetools inspect --format '{{json .Image}}' "$base") || { echo "images: the base $base cannot be read" >&2; return 2; }

    raw=$(registry_read docker buildx imagetools inspect --raw "$repo@$have") || { echo "images: $repo@$have: the index cannot be read" >&2; return 2; }
    jq -e '.manifests | type == "array"' <<<"$raw" >/dev/null 2>&1 || { echo "images: $repo@$have is not an index of platforms" >&2; return 1; }
    extra=$(jq -r --arg want "$(for a in $arches; do printf 'linux/%s ' "$a"; done)" '
        [.manifests[] | select((.annotations["vnd.docker.reference.type"] // "") != "attestation-manifest")
         | "\(.platform.os)/\(.platform.architecture)" | select(. as $p | ($want | split(" ") | index($p)) == null)] | join(" ")' <<<"$raw")
    [ -z "$extra" ] || { echo "images: $repo@$have holds platforms the release does not build: $extra" >&2; return 1; }

    for arch in $arches; do
        digest=$(jq -r --arg a "$arch" '[.manifests[] | select(.platform.os == "linux" and .platform.architecture == $a) | .digest] | if length == 1 then .[0] else empty end' <<<"$raw")
        [[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]] || { echo "images: $repo@$have has no single linux/$arch image" >&2; return 1; }
        img=$repo@$digest
        registry_read docker pull --quiet --platform "linux/$arch" "$img" >/dev/null || { echo "images: $img cannot be pulled" >&2; return 2; }
        cfg=$(docker image inspect --format '{{json .Config}}' "$img") || cfg='{}'
        if ! jq -e --argjson entry "$entry" --arg user "$user" --arg a "linux/$arch" --argjson base "$basecfg" '
                ($base | if type == "object" and has("config") then . else (to_entries | map(select(.key == $a or (.key | startswith($a + "/")))) | .[0].value // {}) end | .config // {}) as $b
                | (.Entrypoint == $entry)
                  and ((.Cmd // []) | length == 0)
                  and (((.Env // []) | sort) == (($b.Env // []) | sort))
                  and (.User == $user)
                  and (((.WorkingDir // "") | if . == "" then "/" else . end) == (($b.WorkingDir // "") | if . == "" then "/" else . end))' <<<"$cfg" >/dev/null; then
            echo "images: $img: the config is not the one the release builds (entrypoint $entry, user $user, no Cmd, the Env and WorkingDir of $base); it has: $(jq -c '{Entrypoint, Cmd, Env, User, WorkingDir}' <<<"$cfg")" >&2
            docker image rm "$img" >/dev/null 2>&1 || true
            return 1
        fi
        cid=$(docker create --platform "linux/$arch" "$img") || { echo "images: $img: no container can be created to read it" >&2; return 1; }
        got=$(docker cp "$cid:/usr/bin/$name" - 2>/dev/null | tar -xOf - "$name" 2>/dev/null | sha256sum | cut -d' ' -f1) || got=
        docker rm "$cid" >/dev/null 2>&1 || true
        docker image rm "$img" >/dev/null 2>&1 || true
        want=$(sha256sum <"$ctxroot/$id/linux/$arch/$name" | cut -d' ' -f1)
        if [ -z "$got" ] || [ "$got" != "$want" ]; then
            echo "images: $img: /usr/bin/$name has sha256 ${got:-(unreadable)}, the tarball's executable has $want" >&2
            return 1
        fi
    done
}

push() {
    local version=$1 registry=${2:-${ATOOM_REGISTRY:-ghcr.io/opwerm}} id ref bld meta digest commit have platforms pause pauses failed built proven
    platforms=$(for a in $(release_arches); do printf 'linux/%s,' "$a"; done)
    platforms=${platforms%,}
    commit=$(git rev-parse HEAD)
    context "$version"
    bld=$(builder)
    : >"$root/dist/release-images.txt"
    : >"$root/dist/pushed.txt"
    for id in $(driver_ids); do
        ref=$registry/$(image_name "$id"):$version
        pauses=$push_pauses
        failed=
        # Every try begins with a look at the tag, so a try that failed after the tag was written is held to the same rule as any image
        # that is already there: kept only when it is this commit's and this release's.
        while :; do
            have=$(tag_digest "$ref") || return 1
            # After a try that failed, one "not found" is not enough: the try may have written the tag, and a registry answers 404 for a
            # moment now and then. A first look, before any try, is not doubted, so a release that goes well waits for nothing.
            if [ -z "$have" ] && [ -n "$failed" ]; then
                for pause in $confirm_pauses; do
                    echo "images: $ref: not seen after a failed push; asking again in $pause s before it is pushed again" >&2
                    sleep "$pause"
                    have=$(tag_digest "$ref") || return 1
                    [ -z "$have" ] || break
                done
            fi
            if [ -n "$have" ]; then
                [[ "$have" =~ ^sha256:[0-9a-f]{64}$ ]] || { echo "images: refused: $ref has the digest '$have', which is not one" >&2; return 1; }
                # Every check below reads the index by this digest, not the tag, so a tag moved meanwhile is not mixed in.
                built=$(revision_of "${ref%:*}@$have") ||
                    { echo "images: refused: $ref exists and its config could not be read (above): nothing is pushed to this tag; run the failed job again (docs/release.md)" >&2; return 1; }
                [ "$built" = "$commit" ] ||
                    { echo "images: refused: $ref exists and was not built from $commit; a tag is never moved" >&2; return 1; }
                proven=0
                this_release "${ref%:*}" "$have" "$id" || proven=$?
                [ "$proven" != 2 ] ||
                    { echo "images: refused: $ref says it is from $commit but could not be proven (above): nothing is pushed to this tag; run the failed job again (docs/release.md)" >&2; return 1; }
                [ "$proven" = 0 ] ||
                    { echo "images: refused: $ref says it is from $commit but is not this release's image (above); a tag is never moved" >&2; return 1; }
                echo "images: $ref is already there from this commit, with this release's platforms, config and executable: kept ($have)"
                digest=$have
                break
            fi
            meta=$(mktemp)
            if docker buildx build --builder "$bld" --platform "$platforms" --provenance=mode=max --sbom=false \
                --tag "$ref" --push --metadata-file "$meta" "$ctxroot/$id"; then
                digest=$(jq -r '."containerimage.digest"' "$meta")
                rm -f "$meta"
                break
            fi
            rm -f "$meta"
            failed=1
            read -r pause pauses <<<"$pauses"
            [ -n "$pause" ] || { echo "images: $ref: the push failed at every try (above)" >&2; return 1; }
            echo "images: $ref: the push failed (above); trying again in $pause s" >&2
            sleep "$pause"
        done
        [[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]] || { echo "images: no digest for $ref" >&2; return 1; }
        echo "$ref@$digest" >>"$root/dist/release-images.txt"
        echo "$ref@$digest" >>"$root/dist/pushed.txt"
    done
    echo "images: pushed $(wc -l <"$root/dist/release-images.txt") images, listed in dist/release-images.txt"
}

# check_public LIST: every image of the list is pullable by digest with no credential. A package on ghcr.io is private until someone makes
# it public (the first push of a package by a workflow comes out public for a public repository in practice, observed, not guaranteed),
# so the release asks the registry the way a stranger does. A registry answers 404 for a moment after a push, so every image that could not
# be read is asked for again, after each of the pauses in ATOOM_PUBLIC_PAUSES (five minutes together, for the whole list), and only what
# fails to the last try fails the job: refused (401, 403, not found) as private or missing, anything else as a registry that did not answer.
check_public() {
    local list=$1 ref cfg out pause total refused=0 unanswered=0
    local -a left=() still=()
    local -A why=()
    [ -s "$list" ] || { echo "images: $list is missing or empty" >&2; return 1; }
    while IFS= read -r ref; do
        [ -z "$ref" ] || left+=("$ref")
    done <"$list"
    total=${#left[@]}
    cfg=$(mktemp -d)
    for pause in $public_pauses ""; do
        still=()
        for ref in "${left[@]}"; do
            if out=$(DOCKER_CONFIG=$cfg docker buildx imagetools inspect "$ref" 2>&1); then
                echo "ok   public: $ref"
            else
                still+=("$ref")
                why[$ref]=$out
                echo "wait $ref: $(tail -n 1 <<<"$out")" >&2
            fi
        done
        { [ "${#still[@]}" -gt 0 ] && [ -n "$pause" ]; } || break
        echo "images: ${#still[@]} of $total image(s) not read yet; trying them again in $pause s" >&2
        sleep "$pause"
        left=("${still[@]}")
    done
    rm -rf "$cfg"
    for ref in "${still[@]}"; do
        if is_refusal "${why[$ref]}"; then
            echo "FAIL not public: $ref was refused to the last try (private or missing): ${why[$ref]}" >&2
            refused=$((refused + 1))
        else
            echo "FAIL not read: $ref: the registry did not answer properly: ${why[$ref]}" >&2
            unanswered=$((unanswered + 1))
        fi
    done
    [ "$refused" -eq 0 ] || echo "images: $refused image(s) are not public: an owner of the organisation sets the package's visibility to public (docs/release.md)" >&2
    [ "$unanswered" -eq 0 ] || echo "images: $unanswered image(s) could not be read: the registry did not answer properly; run the failed job again (docs/release.md)" >&2
    [ $((refused + unanswered)) -eq 0 ]
}

sboms() {
    local list=$1 out=$2 n=0 ref path name
    [ -s "$list" ] || { echo "images: $list is missing or empty" >&2; return 1; }
    mkdir -p "$out"
    if [ "${ATOOM_SBOM_INSECURE:-}" = 1 ]; then export SYFT_REGISTRY_INSECURE_USE_HTTP=true; fi
    while IFS= read -r ref; do
        [ -n "$ref" ] || continue
        case "$ref" in *@sha256:*) ;; *) echo "images: $ref has no digest" >&2; return 1 ;; esac
        # repository:tag@digest: the name is the last path element of the repository (host:port has a colon of its own).
        path=${ref%@*}
        path=${path%:*}
        name=${path##*/}
        registry_read syft scan "registry:${path}@${ref#*@}" --source-name "$name" --quiet --output "spdx-json=$out/$name.sbom.spdx.json"
        [ -s "$out/$name.sbom.spdx.json" ] || { echo "images: syft wrote nothing for $ref" >&2; return 1; }
        n=$((n + 1))
    done <"$list"
    [ "$n" -gt 0 ] || { echo "images: no image in $list" >&2; return 1; }
    echo "images: $n SBOMs in $out"
}

case "$cmd" in
    context) context "${1:?usage: images.sh context <version>}" ;;
    smoke) smoke "${1:?usage: images.sh smoke <version>}" ;;
    push) push "${1:?usage: images.sh push <version> [<registry>]}" "${2:-}" ;;
    check-public) check_public "${1:?usage: images.sh check-public <list>}" ;;
    sboms) sboms "${1:?usage: images.sh sboms <list> <directory>}" "${2:?usage: images.sh sboms <list> <directory>}" ;;
    *) echo "images: unknown command '$cmd'" >&2; exit 2 ;;
esac
