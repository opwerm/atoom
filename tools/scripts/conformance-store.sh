#!/usr/bin/env bash
# Runs the conformance kit of the item port (the binary store-conformance) against every item driver that is built on this machine, each
# through the socket of its own thin main: the memory driver; the DynamoDB driver (a Go thin main) against DynamoDB Local, which runs in a
# container (one at a time, removed at the end), when a container runtime is there; and the rqlite driver (both namespaces) when an rqlited
# is fetched (`just rqlite-fetch`; rqlite publishes no macOS build, so there the rqlite driver is skipped and the run says so). The Go tests of
# the DynamoDB driver that need DynamoDB Local run against the same container; the PostgreSQL driver (a Go thin main) against PostgreSQL in a
# container, on two schemas, then its Go tests against the same server, the last of which kills the container and starts it again (the crash
# test of strict); and the end-to-end test of the registry `driver` (record 0037), a host that binds this driver and the software key driver by
# name over the sockets of their thin mains with no AWS setting. Each run holds the driver to the durability its documentation gives it (record 0012): lossy for the memory driver
# (record 0017), strict for the DynamoDB, PostgreSQL and rqlite drivers. The memory and DynamoDB drivers, one PostgreSQL schema and one rqlite
# namespace serve with --allow-restore; the other schema and namespace do not, so that the kit holds a driver to both. At the end the kit
# moves a store from each engine that serves Restore to each other one and back (`store-conformance move`), so those engines run until then.
#
#   tools/scripts/conformance-store.sh
#
# ATOOM_REQUIRE_RQLITED=1 turns a missing rqlited into a failure, and ATOOM_REQUIRE_DYNAMODB_LOCAL=1 and ATOOM_REQUIRE_POSTGRES=1 a missing
# container runtime (CI sets them on Linux; the macOS runners have no container runtime, so there the DynamoDB and PostgreSQL drivers are
# skipped and the run says so).
set -euo pipefail
cd "$(dirname "$0")/../.."

cargo build --locked -p atoom-store-conformance -p atoom-store-memory -p atoom-store-rqlite
bin=${CARGO_TARGET_DIR:-$PWD/target}/debug

tmp=$(mktemp -d "${TMPDIR:-/tmp}/atoom-conf.XXXXXX")
pids=()
containers=()
cleanup() {
    for p in "${pids[@]}"; do kill "$p" 2>/dev/null || true; done
    for p in "${pids[@]}"; do wait "$p" 2>/dev/null || true; done
    for c in "${containers[@]}"; do docker rm --force --volumes "$c" >/dev/null 2>&1 || true; done
    rm -rf "$tmp"
}
trap cleanup EXIT

wait_for() { # description command...
    local what=$1
    shift
    for _ in $(seq 1 150); do
        if "$@" >/dev/null 2>&1; then return 0; fi
        sleep 0.2
    done
    echo "::error::conformance-store: $what did not come up in 30 seconds" >&2
    return 1
}

free_port() { # a loopback port that nothing listens on now
    local p
    while :; do
        p=$((20000 + RANDOM % 20000))
        if ! (exec 3<>"/dev/tcp/127.0.0.1/$p") 2>/dev/null; then echo "$p"; return; fi
    done
}

pull_image() { # image same-image-elsewhere: puts the one that came into $pulled
    # Pulled before docker run: a public registry refuses an anonymous shared address now and then, for longer than a few minutes, and two
    # registries seldom do so at once. Both names carry the same digest, so both are the same bytes.
    local i=0 pause image
    for pause in 10 20 30 40 60 80 0; do
        i=$((i + 1))
        for image in "$1" "$2"; do
            if docker pull --quiet "$image" >/dev/null; then
                pulled=$image
                return 0
            fi
            echo "conformance-store: the pull of $image failed (try $i of 7)" >&2
        done
        sleep "$pause"
    done
    echo "::error::conformance-store: the pull of $1 failed seven times, there and at $2" >&2
    return 1
}

# The engines that serve Restore, for the moves at the end: the name and the socket of each.
movers=()

run_kit() { # name socket durability export-guarantee [restore]
    echo "conformance-store: store-conformance against $1 (durability: $3, export: $4${5:+, restore})"
    "$bin/store-conformance" --socket "$2" --durability "$3" --export "$4" --counter-idempotent ${5:+--restore}
    if [ -n "${5:-}" ]; then movers+=("$1=$2"); fi
}

# The memory driver. Its sweeper runs once at the start and then not again during the run: a sweep that frees an item between its expiry
# and the create over it starts the item's version at 1 again, which version_never_decreases allows only now and then, and a sweeper
# on a short timer keeps the same phase against the kit's whole-second expiries on every run.
"$bin/store-memory" --socket "$tmp/memory.sock" --sweep-interval 1h --allow-restore &
pids+=($!)
wait_for "the memory driver" test -S "$tmp/memory.sock"
run_kit "store-memory" "$tmp/memory.sock" lossy snapshot restore

# The same driver in Go, which a Go host links (cmd/memory is for this run and is not released).
(cd store/memory && CGO_ENABLED=0 go build -o "$tmp/store-memory-go" ./cmd/memory)
"$tmp/store-memory-go" serve --socket "$tmp/memory-go.sock" --sweep-interval 1h --allow-restore &
pids+=($!)
wait_for "the memory driver in Go" test -S "$tmp/memory-go.sock"
run_kit "store-memory-go" "$tmp/memory-go.sock" lossy snapshot restore

# The DynamoDB driver, against DynamoDB Local. The image is the multi-arch index of amazon/dynamodb-local 3.3.2, pinned by digest (it has
# linux/amd64 and linux/arm64 manifests, so each native runner pulls its own); it runs in memory, with no data volume, on a random loopback
# port, and is removed when the script ends. The credentials are placeholders that DynamoDB Local does not check. It is pulled from Amazon
# ECR Public or from Docker Hub: AWS publishes the same index under the same digest at both.
ddb_digest=sha256:6ada631ec7aa5fc83446855eb17233e3dad184fec47477e8140c6c569cfe0c86
if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then
    ddb_name=atoom-dynamodb-local-$$
    pull_image "public.ecr.aws/aws-dynamodb-local/aws-dynamodb-local@$ddb_digest" "docker.io/amazon/dynamodb-local@$ddb_digest"
    ddb_image=$pulled
    containers+=("$ddb_name")
    docker run --detach --rm --name "$ddb_name" --publish 127.0.0.1::8000 "$ddb_image" -jar DynamoDBLocal.jar -inMemory -port 8000 >/dev/null
    ddb_addr=$(docker port "$ddb_name" 8000/tcp | head -n 1)
    export ATOOM_DYNAMODB_ENDPOINT="http://${ddb_addr/0.0.0.0/127.0.0.1}"
    export AWS_ACCESS_KEY_ID=local AWS_SECRET_ACCESS_KEY=local AWS_REGION=us-east-1 AWS_ENDPOINT_URL_DYNAMODB=$ATOOM_DYNAMODB_ENDPOINT
    (cd programs/aws && CGO_ENABLED=0 go build -o "$tmp/atoom-aws" ./cmd/aws)
    printf '{"drivers":[{"name":"ready","driver":"store-dynamodb","socket":"%s","endpoint":"%s","settings":{"table":"atoom-ready"}}]}\n' "$tmp/ready.sock" "$ATOOM_DYNAMODB_ENDPOINT" >"$tmp/ready.json"
    printf '{"drivers":[{"name":"kit","driver":"store-dynamodb","socket":"%s","endpoint":"%s","settings":{"table":"atoom-conformance","createTable":true,"allowRestore":true}}]}\n' \
        "$tmp/dynamodb.sock" "$ATOOM_DYNAMODB_ENDPOINT" >"$tmp/dynamodb.json"
    # The container is up when the program can make a table.
    ddb_ready() { "$tmp/atoom-aws" create-table --config "$tmp/ready.json" --instance ready; }
    wait_for "DynamoDB Local" ddb_ready
    "$tmp/atoom-aws" serve --config "$tmp/dynamodb.json" &
    pids+=($!)
    wait_for "the DynamoDB driver" test -S "$tmp/dynamodb.sock"
    # The cases version_never_decreases and expiry are retried once on DynamoDB Local, which sweeps expired items in the background (issue #14); the kit
    # reads this variable, and it is set for this run and no other.
    ATOOM_CONFORMANCE_DYNAMODB_LOCAL=1 run_kit "store-dynamodb (DynamoDB Local)" "$tmp/dynamodb.sock" strict interval restore
    echo "conformance-store: the Go tests of the DynamoDB driver against DynamoDB Local"
    (cd store/dynamodb && ATOOM_REQUIRE_DYNAMODB_LOCAL=1 go test -count=1 ./...)
elif [ -n "${ATOOM_REQUIRE_DYNAMODB_LOCAL:-}" ]; then
    echo "::error::conformance-store: there is no container runtime and the run is required to use DynamoDB Local" >&2
    exit 1
else
    echo "conformance-store: SKIP: the DynamoDB driver (no container runtime for DynamoDB Local)"
fi

# The PostgreSQL driver, against PostgreSQL in a container. The image is the multi-arch index of postgres 18.4-alpine, pinned by digest (it
# has linux/amd64 and linux/arm64 manifests); it runs on a loopback port chosen here, which stays the same when the crash test starts the
# container again, and is removed with its volume when the script ends. The password is a placeholder for this throwaway server. It is
# pulled from the Docker official images' mirror on Amazon ECR Public or from Docker Hub: the same index under the same digest.
pg_version=18.4-alpine@sha256:9a8afca54e7861fd90fab5fdf4c42477a6b1cb7d293595148e674e0a3181de15
if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then
    pg_name=atoom-postgres-$$
    pull_image "public.ecr.aws/docker/library/postgres:$pg_version" "docker.io/library/postgres:$pg_version"
    pg_image=$pulled
    pg_port=$(free_port)
    containers+=("$pg_name")
    docker run --detach --name "$pg_name" --env POSTGRES_PASSWORD=local --publish "127.0.0.1:$pg_port:5432" "$pg_image" >/dev/null
    export ATOOM_POSTGRES_DSN="postgres://postgres:local@127.0.0.1:$pg_port/postgres?sslmode=disable"
    (cd store/postgres && go build -o "$tmp/store-postgres" ./cmd/postgres)
    # The server is up when the thin main can make the tables of a store.
    pg_ready() { "$tmp/store-postgres" create-schema --dsn "$ATOOM_POSTGRES_DSN" --schema atoom_ready; }
    wait_for "PostgreSQL" pg_ready
    for schema in atoom_store_a atoom_store_b; do
        restore=
        if [ "$schema" = atoom_store_a ]; then restore=restore; fi
        "$tmp/store-postgres" serve --socket "$tmp/postgres-$schema.sock" --dsn "$ATOOM_POSTGRES_DSN" --schema "$schema" ${restore:+--allow-restore} &
        pids+=($!)
        wait_for "store-postgres ($schema)" test -S "$tmp/postgres-$schema.sock"
        run_kit "store-postgres ($schema)" "$tmp/postgres-$schema.sock" strict snapshot "$restore"
    done
    echo "conformance-store: the Go tests of the PostgreSQL driver against PostgreSQL"
    (cd store/postgres && ATOOM_REQUIRE_POSTGRES=1 go test -count=1 ./...)
    echo "conformance-store: a host that binds the PostgreSQL driver and the software key driver by name, over the sockets of their thin mains (driver, record 0037)"
    (cd driver && ATOOM_REQUIRE_POSTGRES=1 go test -count=1 -run '^TestAHostStartsOnPostgreSQL' .)
    echo "conformance-store: the crash test of the PostgreSQL driver (the container is killed and started again)"
    (cd store/postgres && ATOOM_REQUIRE_POSTGRES=1 ATOOM_POSTGRES_CONTAINER=$pg_name go test -count=1 -run '^TestACrashKeepsEveryAcknowledgedWrite$' .)
    wait_for "PostgreSQL after the crash test" pg_ready
elif [ -n "${ATOOM_REQUIRE_POSTGRES:-}" ]; then
    echo "::error::conformance-store: there is no container runtime and the run is required to use PostgreSQL" >&2
    exit 1
else
    echo "conformance-store: SKIP: the PostgreSQL driver (no container runtime for PostgreSQL)"
fi

# The moves between the engines that serve Restore, each ordered pair of them, there and back. It is the last step, with or without rqlite.
run_moves() {
    local from to
    for from in "${movers[@]}"; do
        for to in "${movers[@]}"; do
            if [ "$from" = "$to" ]; then continue; fi
            echo "conformance-store: a store moved from ${from%%=*} to ${to%%=*} and back"
            "$bin/store-conformance" move --from "${from#*=}" --to "${to#*=}"
        done
    done
    echo "conformance-store: done"
}

# The rqlite driver.
case "$(uname -m)" in
    x86_64) arch=amd64 ;;
    aarch64 | arm64) arch=arm64 ;;
    *) arch=unknown ;;
esac
rqlited=.cache/rqlite/linux-$arch/rqlited
if [ "$(uname -s)" != Linux ] || [ ! -x "$rqlited" ]; then
    if [ -n "${ATOOM_REQUIRE_RQLITED:-}" ]; then
        echo "::error::conformance-store: $rqlited is not there and the run is required to use it: run just rqlite-fetch" >&2
        exit 1
    fi
    echo "conformance-store: SKIP: the rqlite driver (no rqlited for this machine; run just rqlite-fetch on Linux)"
    run_moves
    exit 0
fi

http=$(free_port)
raft=$(free_port)
"$rqlited" -node-id n1 -http-addr "127.0.0.1:$http" -raft-addr "127.0.0.1:$raft" "$tmp/data" >"$tmp/rqlited.log" 2>&1 &
pids+=($!)
wait_for "rqlited (a leader)" curl --silent --fail "http://127.0.0.1:$http/readyz"
# As for the memory driver, the leader's sweeper does not run again during the run, so it cannot free an item between its expiry and the
# create over it in version_never_decreases.
for ns in durable temp; do
    restore=
    if [ "$ns" = durable ]; then restore=restore; fi
    "$bin/store-rqlite" serve --socket "$tmp/rqlite-$ns.sock" --rqlite-url "http://127.0.0.1:$http" --namespace "$ns" --sweep-interval 1h ${restore:+--allow-restore} &
    pids+=($!)
    wait_for "store-rqlite ($ns)" test -S "$tmp/rqlite-$ns.sock"
    run_kit "store-rqlite ($ns)" "$tmp/rqlite-$ns.sock" strict snapshot "$restore"
done
run_moves
