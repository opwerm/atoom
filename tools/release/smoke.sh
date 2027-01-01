#!/usr/bin/env bash
# Installs the packages of the release in containers and runs them (`just release-smoke`), in the manner of sluis's repo-smoke
# (tools/release/repo-smoke.sh), with no repository: the files of dist/release are the only way a package gets in.
#
#   tools/release/smoke.sh <version> [ubuntu|rocky|al2023]...
#
# For each system (Ubuntu 24.04 with apt, Rocky Linux 10 and Amazon Linux 2023 with dnf; the first two on the architecture of this host,
# the packages of that architecture) it installs EVERY package of a driver or a block at once from the files, so that apt or dnf resolve the dependencies
# from the system's own repositories (the card driver pulls pcscd and libpcsclite), then for every driver it checks that:
#   - the package of a driver or a block puts its executable at /usr/bin/atoom-<id> and nothing outside /usr/bin and
#     /usr/share/{doc,licenses}: no unit, no user, no directory of state, no maintainer script. The package of a program (atoom-aws)
#     also puts its template unit and its empty settings directory, and has maintainer scripts; after the install nothing is enabled or
#     runs, `check` takes each example file, and a settings file put there stays after the removal. No container runs systemd, so what
#     the unit and the scripts do under it is not shown here;
#   - `atoom-<id> --version` runs and prints the version of the release;
# and then it removes the packages and checks that nothing of them is left. The images are smoked by tools/release/images.sh smoke.
# It needs docker, and it leaves no container behind. The images are pinned by digest of their multi-architecture index (checked 2026-11-20).
# shellcheck disable=SC2016 # the scripts that run in the containers are single-quoted on purpose
set -euo pipefail
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
# shellcheck source=tools/release/drivers.sh
. "$here/drivers.sh"
root=$(atoom_root)
cd "$root"

version=${1:?usage: smoke.sh <version> [ubuntu|rocky|al2023]...}
shift
declare -A image=(
    [ubuntu]='ubuntu:24.04@sha256:73b999393d07f2bf65a40373778a44dc9a6d54ad7718d29247d8ff9413c4d6a8'
    [rocky]='rockylinux/rockylinux:10@sha256:d24beedc58f79b9e0e9289fedaa4fcbcbe692b1438883a86f177fd7c51053ca8'
    [al2023]='amazonlinux:2023@sha256:9cf762f5099b606bcd851391317af7cd75b11363c4816ebcb5e91292dd5736a7'
)
platforms=("$@")
[ ${#platforms[@]} -gt 0 ] || platforms=(ubuntu rocky al2023)
for p in "${platforms[@]}"; do [ -n "${image[$p]:-}" ] || { echo "smoke: unknown system '$p'" >&2; exit 2; }; done

case "$(uname -m)" in
    x86_64) arch=amd64; rpmarch=x86_64 ;;
    aarch64 | arm64) arch=arm64; rpmarch=aarch64 ;;
    *) echo "smoke: unsupported machine $(uname -m)" >&2; exit 1 ;;
esac
dist=$root/dist/release
[ -d "$dist" ] || { echo "smoke: no dist/release: run release-build and release-packages first" >&2; exit 1; }
ids=$(driver_ids | tr '\n' ' ')
# The package of each id, in the same order: atoom-driver-<id> for a driver, atoom-<id> for a block or a program (drivers.sh, package_name).
programs=$(for i in $(ids_of_kind program); do ! has_unit "$i" || printf '%s ' "$i"; done) # those with a unit; the others are like a driver
pkgs=""
for id in $ids; do pkgs="$pkgs $(package_name "$id")"; done

# What runs in a container: the packages are in /pkg (read only), the ids and the version in the environment. Both scripts print `ok` lines
# and exit 1 on the first failure.
common='
set -euo pipefail
ok() { echo "ok   $*"; }
die() { echo "FAIL $*" >&2; exit 1; }
check_installed() { # the executables work and print the version
    local id out
    for id in $SMOKE_IDS; do
        [ -x "/usr/bin/atoom-$id" ] || die "the package of $id: no /usr/bin/atoom-$id"
        out=$("/usr/bin/atoom-$id" --version 2>&1) || die "atoom-$id --version failed: $out"
        case "$out" in *"$SMOKE_VERSION"*) ;; *) die "atoom-$id --version says \"$out\", not $SMOKE_VERSION" ;; esac
        ok "atoom-$id --version: $out"
    done
}
check_programs() { # nothing enabled or running, the settings directory empty, the examples accepted; then settings to outlive the removal
    local id ex
    for id in $SMOKE_PROGRAMS; do
        [ -f "/usr/lib/systemd/system/atoom-$id@.service" ] || die "atoom-$id: no template unit"
        [ -z "$(find /etc/systemd/system -name "atoom-$id@*" 2>/dev/null)" ] || die "atoom-$id: something is enabled"
        ! grep -q -a "^/usr/bin/atoom-$id" /proc/[0-9]*/cmdline 2>/dev/null || die "atoom-$id: something is running"
        [ -d "/etc/atoom/$id" ] && [ -z "$(ls -A "/etc/atoom/$id")" ] || die "atoom-$id: /etc/atoom/$id is not an empty directory"
        ! "/usr/bin/atoom-$id" check --config "/etc/atoom/$id/none.json" >/dev/null 2>&1 || die "atoom-$id check passed with no settings file"
        for ex in /pkgroot/usr/share/doc/atoom-$id/examples/keys.json /pkgroot/usr/share/doc/atoom-$id/examples/data.json; do
            # The example of the keys names its declaration under /usr/share/doc, which a minimised system leaves out at install.
            mkdir -p "/usr/share/doc/atoom-$id" && cp -r "/pkgroot/usr/share/doc/atoom-$id/examples" "/usr/share/doc/atoom-$id/"
            out=$("/usr/bin/atoom-$id" check --config "$ex" 2>&1) || die "atoom-$id check refused $ex: $out"
            ok "atoom-$id check ${ex##*/}: $out"
        done
        rm -rf "/usr/share/doc/atoom-$id/examples"
        cp "/pkgroot/usr/share/doc/atoom-$id/examples/data.json" "/etc/atoom/$id/kept.json"
        ok "atoom-$id: installed disabled, not running, /etc/atoom/$id empty"
    done
}
check_kept() {
    local id
    for id in $SMOKE_PROGRAMS; do
        [ -f "/etc/atoom/$id/kept.json" ] || die "atoom-$id: the removal took a settings file"
        [ ! -e "/usr/lib/systemd/system/atoom-$id@.service" ] || die "atoom-$id: the unit is still there"
        ok "atoom-$id: the settings file stays after the removal, the unit is gone"
    done
}
is_program() { case " $SMOKE_PROGRAMS " in *" $1 "*) return 0 ;; *) return 1 ;; esac; }
check_gone() {
    local id
    for id in $SMOKE_IDS; do [ ! -e "/usr/bin/atoom-$id" ] || die "atoom-$id is still there after the removal"; done
    ok "the packages are removed and their executables are gone"
}
'
deb_script="$common"'
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq >/dev/null
files=""
for pkg in $SMOKE_PKGS; do files="$files /pkg/${pkg}_${SMOKE_VERSION}-1_${SMOKE_ARCH}.deb"; done
set -- $SMOKE_PKGS # in the order of the ids
for id in $SMOKE_IDS; do
    pkg=$1
    shift
    f=/pkg/${pkg}_${SMOKE_VERSION}-1_${SMOKE_ARCH}.deb
    [ -f "$f" ] || die "there is no $f"
    paths=$(dpkg-deb -c "$f" | awk "{ print \$NF }" | grep -v "/\$" | grep -v -e "^./usr/bin/atoom-" -e "^./usr/share/doc/" || true)
    if is_program "$id"; then
        [ "$paths" = "./usr/lib/systemd/system/atoom-$id@.service" ] || die "$f holds other files than its unit outside /usr/bin and /usr/share/doc: $paths"
        dpkg-deb -x "$f" /pkgroot
    else
        [ -z "$paths" ] || die "$f holds files outside /usr/bin and /usr/share/doc: $paths"
        [ -z "$(dpkg-deb -I "$f" | grep -E "^ (preinst|postinst|prerm|postrm)" || true)" ] || die "$f has a maintainer script"
    fi
done
ok "only a program'\''s deb has a unit and maintainer scripts"
apt-get install -y -qq --no-install-recommends $files >/dev/null
ok "apt installed every package of the drivers, blocks and programs"
check_installed
check_programs
for pkg in $SMOKE_PKGS; do apt-get remove -y -qq "$pkg" >/dev/null; done
check_gone
check_kept
'
rpm_script="$common"'
files=""
for pkg in $SMOKE_PKGS; do files="$files /pkg/${pkg}-${SMOKE_VERSION}-1.${SMOKE_RPMARCH}.rpm"; done
set -- $SMOKE_PKGS # in the order of the ids
for id in $SMOKE_IDS; do
    pkg=$1
    shift
    f=/pkg/${pkg}-${SMOKE_VERSION}-1.${SMOKE_RPMARCH}.rpm
    [ -f "$f" ] || die "there is no $f"
    paths=$(rpm -qpl "$f" | grep -v -e "^/usr/bin/atoom-" -e "^/usr/share/doc/" -e "^/usr/share/licenses/" || true)
    if is_program "$id"; then
        [ "$paths" = "$(printf "/etc/atoom/$id\n/usr/lib/systemd/system/atoom-$id@.service")" ] || die "$f holds other paths than its unit and settings directory: $paths"
        mkdir -p /pkgroot/usr/share/doc
    else
        [ -z "$paths" ] || die "$f holds files outside /usr/bin, /usr/share/doc and /usr/share/licenses: $paths"
        [ -z "$(rpm -qp --scripts "$f" | grep -v "^$" || true)" ] || die "$f has a scriptlet"
    fi
done
ok "only a program'\''s rpm has a unit and scriptlets"
# The list of mirrors of Rocky Linux can be empty for a while: then its packages come from the first server of the project, over https. The
# signatures are checked either way.
if [ -f /etc/yum.repos.d/rocky.repo ] && ! dnf -q makecache >/dev/null 2>&1; then
    sed -i -e "s|^mirrorlist=|#&|" -e "s|^#baseurl=http://dl.rockylinux.org/|baseurl=https://dl.rockylinux.org/|" /etc/yum.repos.d/rocky*.repo
    echo "note the list of mirrors does not answer: the packages of the system come from dl.rockylinux.org"
fi
dnf install -y -q --setopt=install_weak_deps=False $files >/dev/null
ok "dnf installed every package of the drivers, blocks and programs"
for id in $SMOKE_PROGRAMS; do mkdir -p /pkgroot/usr/share/doc; cp -r "/usr/share/doc/atoom-$id" /pkgroot/usr/share/doc/; done
check_installed
check_programs
for pkg in $SMOKE_PKGS; do dnf remove -y -q "$pkg" >/dev/null; done
check_gone
check_kept
'

names=()
cleanup() {
    local rc=$?
    for n in "${names[@]}"; do docker rm --force "$n" >/dev/null 2>&1 || true; done
    exit "$rc"
}
trap cleanup EXIT

fails=0
for p in "${platforms[@]}"; do
    case "$p" in ubuntu) script=$deb_script ;; *) script=$rpm_script ;; esac
    name=atoom-smoke-$p-$$
    names+=("$name")
    echo "smoke: $p ($arch)"
    if docker run --name "$name" --rm \
        --volume "$dist:/pkg:ro" \
        --env "SMOKE_IDS=$ids" --env "SMOKE_PROGRAMS=$programs" --env "SMOKE_PKGS=$pkgs" --env "SMOKE_VERSION=$version" --env "SMOKE_ARCH=$arch" --env "SMOKE_RPMARCH=$rpmarch" \
        "${image[$p]}" bash -c "$script"; then
        echo "smoke: $p: passed"
    else
        echo "smoke: $p: FAILED" >&2
        fails=$((fails + 1))
    fi
done
[ "$fails" -eq 0 ] || { echo "smoke: $fails system(s) failed" >&2; exit 1; }
echo "smoke: the packages install and run on ${platforms[*]}"
