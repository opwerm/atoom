#!/usr/bin/env bash
# What a .deb or an .rpm of the release may do to a host (docs/packages.md), by its file list and its maintainer scripts:
#
#   tools/release/check-package.sh <package file> <id>
#
# No package ships a unit, a configuration, a state or a maintainer script: how a driver runs is its consumer's (record 0007). The one
# exception is the program atoom-aws (record 0072, section 4), and it is exactly this: its template unit
# /usr/lib/systemd/system/atoom-aws@.service (a file, installed disabled), the empty directory /etc/atoom/aws with its parents, and the
# three scripts of programs/aws/packaging, byte for byte. A second unit, a link (an enabled instance, a wants directory), a file below
# /etc and another script are refused in it as in every package. tools/release/check-dist.sh runs it for every package of a release,
# tools/release/test-candidate.sh on fixtures. It needs dpkg-deb for a .deb and python3 for an .rpm.
set -euo pipefail
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
root=$(cd "$here/../.." && pwd)

file=${1:?usage: check-package.sh <package file> <id>}
id=${2:?usage: check-package.sh <package file> <id>}
name=$(basename "$file")
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
fail=0
bad() { echo "check-package: $name $*" >&2; fail=1; }

# listing: "<type> <absolute path>" per entry, a directory without its closing slash. scripts: the maintainer scripts, one per line.
case $file in
    *.deb)
        dpkg-deb --fsys-tarfile "$file" | tar -tvf - >"$work/tar"
        awk '{ t = substr($1, 1, 1); p = $6; sub(/^\./, "", p); sub(/\/$/, "", p); if (p != "") print t, p }' "$work/tar" >"$work/listing"
        dpkg-deb --ctrl-tarfile "$file" | tar -tf - | sed -e 's#^\./##' | grep -v -x -e '' -e control -e md5sums | LC_ALL=C sort >"$work/scripts" || true
        script() { dpkg-deb --ctrl-tarfile "$file" | tar -xOf - "./$1"; }
        allowed_scripts=(postinst:postinstall prerm:preremove postrm:postremove)
        ;;
    *.rpm)
        python3 -I "$here/rpm-contents.py" "$file" >"$work/all"
        grep -v '^s ' "$work/all" >"$work/listing" || true
        sed -n 's/^s //p' "$work/all" | LC_ALL=C sort >"$work/scripts"
        script() { python3 -I "$here/rpm-contents.py" "$file" --script "$1"; }
        allowed_scripts=(POSTIN:postinstall PREUN:preremove POSTUN:postremove)
        ;;
    *) echo "check-package: $name is neither a .deb nor an .rpm" >&2; exit 2 ;;
esac
[ -s "$work/listing" ] || bad "holds nothing that can be listed"

# The paths of a host that a package could configure or run something by.
restricted='^[^ ]+ (/etc(/|$)|/var(/|$)|/run(/|$)|.*/lib/systemd(/|$))'
: >"$work/allowed"
: >"$work/allowed-scripts"
if [ "$id" = aws ]; then
    unit="- /usr/lib/systemd/system/atoom-aws@.service"
    printf '%s\n' "$unit" "d /usr/lib/systemd" "d /usr/lib/systemd/system" "d /etc" "d /etc/atoom" "d /etc/atoom/aws" >"$work/allowed"
    grep -q -x -F -e "$unit" "$work/listing" || bad "does not hold the template unit atoom-aws@.service"
    printf '%s\n' "${allowed_scripts[@]%%:*}" | LC_ALL=C sort >"$work/allowed-scripts"
    for s in "${allowed_scripts[@]}"; do
        if grep -q -x -F -e "${s%%:*}" "$work/scripts"; then
            # An .rpm keeps a scriptlet without its closing newline: both sides are read without it.
            [ "$(script "${s%%:*}")" = "$(cat "$root/programs/aws/packaging/${s##*:}.sh")" ] || bad "has a ${s%%:*} that is not programs/aws/packaging/${s##*:}.sh"
        fi
    done
fi

extra=$(grep -E "$restricted" "$work/listing" | grep -v -x -F -f "$work/allowed" || true)
[ -z "$extra" ] || bad "ships a unit, a configuration or state: the consumer owns them: $(tr '\n' ',' <<<"$extra")"
if ! cmp -s "$work/scripts" "$work/allowed-scripts"; then
    bad "has the maintainer scripts '$(tr '\n' ' ' <"$work/scripts")', not '$(tr '\n' ' ' <"$work/allowed-scripts")'"
fi
[ "$fail" -eq 0 ]
