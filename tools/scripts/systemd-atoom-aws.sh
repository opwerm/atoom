#!/usr/bin/env bash
# What the package of atoom-aws and its template unit do under a real systemd (record 0072, section 4). It INSTALLS the package, makes
# users and files under /etc and removes them again only in part: run it on a machine that is thrown away (a hosted CI runner, a virtual
# machine of your own), never on a machine you keep. AWS is not called: the drivers' stand-in endpoints listen on 127.0.0.1.
#
# By hand, on such a machine (Debian or Ubuntu, amd64 or arm64), from the root of the tree:
#
#   (cd key/awskms && CGO_ENABLED=0 go build -o /tmp/kmsserver ./internal/kmsfake/cmd/kmsserver)
#   (cd source/ssm && CGO_ENABLED=0 go build -o /tmp/ssmfake ./internal/ssmfake/cmd/ssmfake)
#   sudo env ATOOM_SYSTEMD_TEST=disposable-machine tools/scripts/systemd-atoom-aws.sh atoom-aws_V-1_ARCH.deb /tmp/kmsserver /tmp/ssmfake
set -euo pipefail

die() {
    echo "::error::systemd-atoom-aws: $*" >&2
    exit 1
}
[ "${ATOOM_SYSTEMD_TEST:-}" = disposable-machine ] ||
    die "it changes this machine: set ATOOM_SYSTEMD_TEST=disposable-machine on a machine that is thrown away, and only there"
[ "$(id -u)" = 0 ] || die "it runs as root"
[ -d /run/systemd/system ] || die "no systemd runs here"
[ $# = 3 ] || die "usage: systemd-atoom-aws.sh PACKAGE.deb KMSSERVER SSMFAKE"
deb=$(realpath "$1") kmsserver=$(realpath "$2") ssmfake=$(realpath "$3")
! command -v atoom-aws >/dev/null || die "atoom-aws is installed already"
for c in curl python3 setpriv dpkg-deb jq; do command -v "$c" >/dev/null || die "$c is missing"; done

umask 022
tmp=$(mktemp -d /tmp/atoom-systemd.XXXXXX)
chmod 0755 "$tmp"
pids=()
finish() {
    status=$?
    if [ "$status" != 0 ]; then
        systemctl list-units --all 'atoom-aws@*' --no-pager || true
        journalctl --no-pager -n 200 -u 'atoom-aws@*' || true
    fi
    systemctl stop 'atoom-aws@*.service' 2>/dev/null || true
    for p in "${pids[@]}"; do kill "$p" 2>/dev/null || true; done
    rm -rf "$tmp"
}
trap finish EXIT

ok() { echo "ok: $*"; }
show() { systemctl show -p "$2" --value "atoom-aws@$1"; }
wait_for() { # description command...
    local what=$1
    shift
    for _ in $(seq 1 150); do
        if "$@" >/dev/null 2>&1; then return 0; fi
        sleep 0.2
    done
    die "$what did not come up in 30 seconds"
}
active() { [ "$(show "$1" ActiveState)" = active ]; }
# The real uid of the running process of an instance.
uid_of() { awk '/^Uid:/{print $2}' "/proc/$(show "$1" MainPID)/status"; }
# as UID GID command...: with no group but the one given.
as() {
    local uid=$1 gid=$2
    shift 2
    setpriv --reuid="$uid" --regid="$gid" --clear-groups -- "$@"
}
connect='import socket,sys; s=socket.socket(socket.AF_UNIX); s.connect(sys.argv[1])'
# What the data instance serves under the name boundary, asked over its socket (Connect, JSON); fails when the call fails.
data_socket=/run/atoom/aws-data/source.sock
read_data() { # command prefix...
    "$@" curl --silent --fail-with-body --max-time 60 --unix-socket "$data_socket" -H 'Content-Type: application/json' \
        -d '{"name":"boundary"}' http://source/atoom.source.v1alpha1.SourceService/Read | jq -er .data | base64 -d
}

echo "=== the stand-in endpoints"
printf 'the bytes of the boundary' >"$tmp/bytes"
"$kmsserver" --url-file "$tmp/kms.url" &
pids+=($!)
"$ssmfake" --url-file "$tmp/ssm.url" --type SecureString --put "/ci/boundary=$tmp/bytes" &
pids+=($!)
wait_for "the KMS stand-in" test -s "$tmp/kms.url"
wait_for "the Parameter Store stand-in" test -s "$tmp/ssm.url"
kms=$(cat "$tmp/kms.url") ssm=$(cat "$tmp/ssm.url")

echo "=== install"
dpkg -i "$deb"
[ -z "$(systemctl list-units --all --no-legend 'atoom-aws@*')" ] || die "the install started an instance"
[ -z "$(find /etc/systemd/system -name 'atoom-aws@*')" ] || die "the install enabled an instance"
ok "the install enables and starts nothing"

echo "=== without settings"
systemctl start atoom-aws@absent
[ "$(show absent ConditionResult)" = no ] || die "an instance without settings was not skipped"
[ "$(show absent ActiveState)" = inactive ] || die "an instance without settings is $(show absent ActiveState)"
ok "an instance without settings is skipped, not failed"

echo "=== two instances"
# keys holds a ROOT key that decrypts, so it hardens itself; data reads one document. Their credentials are placeholders that the
# stand-ins do not check, given to each unit by LoadCredential.
cat >/etc/atoom/aws/purposes.json <<'JSON'
{"purposes": [{"name": "root", "algorithm": "ROOT", "operations": ["decrypt"]}]}
JSON
keys_json() {
    cat <<JSON
{"drivers": [{"name": "keys", "driver": "key-awskms", "region": "eu-west-1", "endpoint": "$kms",
  "socket": "/run/atoom/aws-keys/keys.sock",
  "settings": {"purposes": "/etc/atoom/aws/purposes.json", "createKeys": true, "aliasPrefix": "ci"}}]}
JSON
}
data_json() { # extra members of the instance
    cat <<JSON
{"drivers": [{"name": "data", "driver": "source-ssm", "region": "eu-west-1", "endpoint": "$ssm",
  "socket": "$data_socket", "allowUids": [0]$1, "settings": {"path": "/ci"}}]}
JSON
}
keys_json >/etc/atoom/aws/keys.json
data_json '' >/etc/atoom/aws/data.json
atoom-aws check --config /etc/atoom/aws/keys.json
atoom-aws check --config /etc/atoom/aws/data.json

# Before data has credentials: nothing on this machine gives it any, so a read fails.
systemctl start atoom-aws@data
wait_for "data" test -S "$data_socket"
if read_data env >/dev/null 2>&1; then die "data read without credentials: LoadCredential would prove nothing"; fi

for i in keys data; do
    printf '[default]\naws_access_key_id = placeholder-%s\naws_secret_access_key = placeholder\n' "$i" >"/etc/atoom/aws-$i.credentials"
    chmod 0600 "/etc/atoom/aws-$i.credentials"
    mkdir -p "/etc/systemd/system/atoom-aws@$i.service.d"
    cat >"/etc/systemd/system/atoom-aws@$i.service.d/credentials.conf" <<CONF
[Service]
LoadCredential=aws:/etc/atoom/aws-$i.credentials
Environment=AWS_SHARED_CREDENTIALS_FILE=/run/credentials/%n/aws
CONF
done
systemctl daemon-reload
systemctl restart atoom-aws@data
systemctl start atoom-aws@keys
wait_for "data" test -S "$data_socket"
wait_for "keys" atoom-aws ready --config /etc/atoom/aws/keys.json
[ "$(read_data env)" = "$(cat "$tmp/bytes")" ] || die "data did not serve the document"
ok "LoadCredential gives a unit its login, and the call goes to the settings' endpoint"

keys_pid=$(show keys MainPID) data_pid=$(show data MainPID)
keys_uid=$(uid_of keys) data_uid=$(uid_of data)
[ "$keys_uid" != 0 ] && [ "$data_uid" != 0 ] || die "an instance runs as root"
[ "$keys_uid" != "$data_uid" ] || die "both instances run as uid $keys_uid"
ok "the instances have their own users (keys $keys_uid, data $data_uid)"

keys_socket=/run/atoom/aws-keys/keys.sock
as "$keys_uid" "$keys_uid" python3 -c "$connect" "$keys_socket" || die "control: keys' own uid cannot connect to its socket"
if as "$data_uid" "$data_uid" python3 -c "$connect" "$keys_socket" 2>/dev/null; then die "data's user connects to keys' socket"; fi
ok "data's user cannot connect to keys' socket"

for unit in keys data; do
    test -r "/run/credentials/atoom-aws@$unit.service/aws" || die "control: the credentials of $unit are not where they are looked for"
done
as "$data_uid" "$data_uid" cat /run/credentials/atoom-aws@data.service/aws >/dev/null ||
    die "control: data's own uid cannot read its credentials"
for f in /run/credentials/atoom-aws@keys.service/aws "/proc/$keys_pid/root/run/credentials/atoom-aws@keys.service/aws" "/proc/$keys_pid/environ"; do
    if as "$data_uid" "$data_uid" cat "$f" >/dev/null 2>&1; then die "data's user reads $f"; fi
done
for f in /run/credentials/atoom-aws@data.service/aws "/proc/$data_pid/root/run/credentials/atoom-aws@data.service/aws" "/proc/$data_pid/environ"; do
    if as "$keys_uid" "$keys_uid" cat "$f" >/dev/null 2>&1; then die "keys' user reads $f"; fi
done
ok "neither user reads the other's credentials or environment"

# (no grep -q: it would end the pipe early, and pipefail would fail the line)
hardened() { journalctl --no-pager -o cat -u atoom-aws@keys | grep 'process hardened:'; }
wait_for "keys' line that it hardened itself" hardened
[ "$(awk '/^VmLck:/{print $2}' "/proc/$keys_pid/status")" -gt 0 ] || die "keys locked no memory"
ok "keys, with a decrypting key, locks its memory inside the sandbox ($(hardened | tail -n 1))"

echo "=== a socket group"
groupadd --system atoom-ci-callers
gid=$(getent group atoom-ci-callers | cut -d: -f3)
caller=64999
data_json ", \"socketGid\": $gid" | sed "s/\"allowUids\": \[0\]/\"allowUids\": [0, $caller]/" >/etc/atoom/aws/data.json
printf '[Service]\nSupplementaryGroups=atoom-ci-callers\n' >/etc/systemd/system/atoom-aws@data.service.d/callers.conf
systemctl daemon-reload
systemctl restart atoom-aws@data
wait_for "data" test -S "$data_socket"
[ "$(stat -c '%g %a' "$data_socket")" = "$gid 660" ] || die "the socket is $(stat -c '%g %a' "$data_socket")"
[ "$(read_data as "$caller" "$gid")" = "$(cat "$tmp/bytes")" ] || die "a caller of the group was not served"
if read_data as "$caller" "$caller" >/dev/null 2>&1; then die "a caller outside the group was served"; fi
if as "$keys_uid" "$keys_uid" python3 -c "$connect" "$data_socket" 2>/dev/null; then die "keys' user connects to data's socket"; fi
ok "socketGid with SupplementaryGroups admits the group and no other"

echo "=== a refused configuration"
echo '{"drivers": []}' >/etc/atoom/aws/refused.json
systemctl start atoom-aws@refused || true
sleep 25
[ "$(show refused ActiveState)" = failed ] || die "a refused configuration is $(show refused ActiveState)"
[ "$(show refused ExecMainStatus)" = 2 ] || die "a refused configuration ends with status $(show refused ExecMainStatus)"
[ "$(show refused NRestarts)" = 0 ] || die "a refused configuration was restarted $(show refused NRestarts) times"
ok "a refused configuration fails once, with status 2, and is not restarted"

echo "=== the length of a name"
long=abcdefghijklmnopqrstu # 21: the longest
data_json '' | sed "s|$data_socket|/run/atoom/aws-$long/s.sock|" >"/etc/atoom/aws/$long.json"
data_json '' | sed "s|$data_socket|/run/atoom/aws-${long}v/s.sock|" >"/etc/atoom/aws/${long}v.json"
atoom-aws check --config "/etc/atoom/aws/$long.json"
if atoom-aws check --config "/etc/atoom/aws/${long}v.json" 2>"$tmp/long.err"; then die "check takes a name of 22"; fi
grep -q 'at most 21' "$tmp/long.err" || die "check says: $(cat "$tmp/long.err")"
systemctl start "atoom-aws@$long"
wait_for "the longest name" test -S "/run/atoom/aws-$long/s.sock"
[ "$(uid_of "$long")" != "$data_uid" ] || die "the longest name shares data's user"
if systemctl start "atoom-aws@${long}v" && sleep 2 && active "${long}v"; then die "systemd ran a user name of 32 characters"; fi
[ ! -S "/run/atoom/aws-${long}v/s.sock" ] || die "the instance with the too long name bound its socket"
ok "a name of 21 runs as a user of its own, one of 22 does not start, and check says why"
systemctl stop "atoom-aws@$long" "atoom-aws@${long}v"
systemctl reset-failed

echo "=== a start that always fails"
# The settings are accepted and the bind fails: /usr is read-only to the unit. It is tried again without an end, after 5, about 10,
# 20 and 40 seconds and so on.
data_json '' | sed "s|$data_socket|/usr/atoom-nowhere.sock|" >/etc/atoom/aws/always.json
atoom-aws check --config /etc/atoom/aws/always.json
systemctl start atoom-aws@always || true
for _ in $(seq 1 60); do
    [ "$(show always NRestarts)" -ge 4 ] && break
    sleep 3
done
restarts=$(show always NRestarts)
[ "$restarts" -ge 4 ] || die "a start that always fails was tried again only $restarts times in 180 seconds"
[ "$(show always ActiveState)" != failed ] || die "a start that always fails is given up after $restarts restarts"
# The times at which systemd started it again, in whole seconds, and the pauses between them.
mapfile -t times < <(journalctl --no-pager -o short-unix -u atoom-aws@always | awk '/Scheduled restart job/{print int($1)}')
[ "${#times[@]}" -ge 4 ] || die "the journal has ${#times[@]} restarts"
first=$((times[1] - times[0])) last=$((times[${#times[@]} - 1] - times[${#times[@]} - 2]))
[ "$last" -ge $((2 * first)) ] || die "the pause did not grow: $first seconds, then $last"
ok "a start that always fails is still tried after $restarts restarts, and the pause grew from $first to $last seconds"
systemctl stop atoom-aws@always
systemctl reset-failed

echo "=== update"
keys_json | sed 's|"name": "keys"|"name": "idle"|; s|aws-keys/keys.sock|aws-idle/s.sock|' >/etc/atoom/aws/idle.json
keys_pid=$(show keys MainPID) data_pid=$(show data MainPID)
dpkg-deb -R "$deb" "$tmp/newer"
sed -i 's/^Version: .*/Version: 9999.0.0-1/' "$tmp/newer/DEBIAN/control"
dpkg-deb -b "$tmp/newer" "$tmp/newer.deb" >/dev/null
dpkg -i "$tmp/newer.deb"
wait_for "keys after the update" active keys
wait_for "data after the update" active data
[ "$(show keys MainPID)" != "$keys_pid" ] || die "the update did not restart keys"
[ "$(show data MainPID)" != "$data_pid" ] || die "the update did not restart data"
[ "$(show idle ActiveState)" = inactive ] || die "the update started an instance that did not run"
ok "an update restarts the running instances and no other"

echo "=== removal"
keys_pid=$(show keys MainPID) data_pid=$(show data MainPID)
dpkg -r atoom-aws
for p in "$keys_pid" "$data_pid"; do
    [ ! -e "/proc/$p" ] || die "process $p outlives the package"
done
[ -z "$(systemctl list-units --no-legend --state=active 'atoom-aws@*')" ] || die "an instance is still active"
[ -f /etc/atoom/aws/keys.json ] && [ -f /etc/atoom/aws/data.json ] || die "the removal took the settings"
ok "a removal stops the instances and leaves the settings"
echo "systemd-atoom-aws: all checks passed"
