#!/usr/bin/env bash
# Builds the image of this driver from the release recipe (deploy/release/Dockerfile.static.tmpl), runs it with a read-only root, no
# network, no capabilities, no new privileges and limits on memory and processes, and runs the conformance kit against its socket.
# Run it by hand; it needs docker and Go.
#
#   convert/pdf/container-test.sh
#
# The container runs as the user who runs this script, so that the script can open the socket. The script removes the container and
# the image that it made.
set -euo pipefail
cd "$(dirname "$0")"
root=$(git rev-parse --show-toplevel)
[ "$(id -u)" != 0 ] || { echo "container-test: run it as a user that is not root" >&2; exit 2; }
arch=$(go env GOARCH)
name=atoom-convert-pdf
tag=$name-test-$$
# A UNIX socket path holds about 108 bytes: the temporary directory is a short one.
tmp=$(mktemp -d /tmp/atoom-pdf-ct.XXXXXX)
cleanup() {
    docker rm --force "$tag" >/dev/null 2>&1 || true
    docker image rm --force "$tag" >/dev/null 2>&1 || true
    rm -rf "$tmp"
}
trap cleanup EXIT

mkdir -p "$tmp/context/linux/$arch" "$tmp/socket"
CGO_ENABLED=0 go build -trimpath -ldflags '-X main.version=0.0.0-test' -o "$tmp/context/linux/$arch/$name" ./cmd/pdf
sed -e "s|@NAME@|$name|g" -e 's|@DESCRIPTION@|container test|' -e 's|@VERSION@|0.0.0-test|' -e 's|@REVISION@|test|' \
    "$root/deploy/release/Dockerfile.static.tmpl" >"$tmp/Dockerfile"
docker build --quiet --platform "linux/$arch" --tag "$tag" --file "$tmp/Dockerfile" "$tmp/context" >/dev/null

# The command of README.md: the driver with no setting, and 1,280 MiB for 2 files x (400 MiB + 25 MiB + 3 x 32 MiB) and the driver.
docker run --detach --name "$tag" \
    --read-only --network none --cap-drop ALL --security-opt no-new-privileges \
    --user "$(id -u):$(id -g)" --tmpfs /tmp:size=64m,mode=1777 --memory 1280m --memory-swap 1280m --pids-limit 256 \
    --volume "$tmp/socket:/run/atoom" \
    "$tag" serve --socket /run/atoom/s >/dev/null
for _ in $(seq 300); do
    [ -S "$tmp/socket/s" ] && break
    sleep 0.1
done
[ -S "$tmp/socket/s" ] || { echo "container-test: no socket" >&2; docker logs "$tag" >&2; exit 1; }

docker inspect --format 'read-only={{.HostConfig.ReadonlyRootfs}} network={{.HostConfig.NetworkMode}} cap-drop={{.HostConfig.CapDrop}} security={{.HostConfig.SecurityOpt}} user={{.Config.User}}' "$tag"
# The interfaces that the driver's process sees: the loopback alone.
pid=$(docker inspect --format '{{.State.Pid}}' "$tag")
interfaces=$(awk 'NR > 2 { sub(/:.*/, "", $1); print $1 }' "/proc/$pid/net/dev" | tr '\n' ' ')
echo "interfaces: $interfaces"
[ "$interfaces" = "lo " ] || { echo "container-test: the container has a network" >&2; exit 1; }

if ! ATOOM_PDF_SOCKET=$tmp/socket/s go test -count=1 -v -run '^TestContainer$' . | grep -v '^ *=== '; then
    docker logs "$tag" 2>&1 | grep -E 'ERROR|Landlock' | sed -n '1,20p'
    docker inspect --format 'running={{.State.Running}} oom-killed={{.State.OOMKilled}}' "$tag"
    exit 1
fi

# sed reads to the end, so that the writer is not stopped half way.
docker logs "$tag" >"$tmp/log" 2>&1
for part in Landlock seccomp; do
    if grep -q "no $part" "$tmp/log"; then echo "children: no $part"; else echo "children: confined with $part"; fi
done
echo "the log of the driver (first lines):"
sed -n '1,5p' "$tmp/log"
docker inspect --format 'running={{.State.Running}} oom-killed={{.State.OOMKilled}}' "$tag"
docker exec "$tag" "/usr/bin/$name" licenses | sed -n '1,3p'
docker stats --no-stream --format 'memory now: {{.MemUsage}}' "$tag"
