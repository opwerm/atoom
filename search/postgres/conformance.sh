#!/usr/bin/env bash
# Runs the conformance kit of the search port against the thin main of this driver, through its two UNIX sockets, and then the Go tests of
# this module, both against one PostgreSQL (just conformance): the server that ATOOM_POSTGRES_DSN names, which must be a throwaway one, or
# else one in a container, removed at the end. Without either it says so and does nothing, and fails under ATOOM_REQUIRE_POSTGRES=1.
#
#   search/postgres/conformance.sh PATH-TO-search-conformance
set -euo pipefail
kit=${1:?usage: conformance.sh PATH-TO-search-conformance}
cd "$(dirname "$0")"
# The multi-arch index of postgres 18.4-alpine, pinned by digest, from the Docker official images' mirror on Amazon ECR Public: the image of
# tools/scripts/conformance-store.sh.
image=public.ecr.aws/docker/library/postgres:18.4-alpine@sha256:9a8afca54e7861fd90fab5fdf4c42477a6b1cb7d293595148e674e0a3181de15
# A UNIX socket path holds about 108 bytes: the temporary directory is a short one.
tmp=$(mktemp -d /tmp/atoom-search-postgres.XXXXXX)
pid="" container=""
cleanup() {
    if [ -n "$pid" ]; then kill "$pid" 2>/dev/null || true; wait "$pid" 2>/dev/null || true; fi
    if [ -n "$container" ]; then docker rm --force --volumes "$container" >/dev/null 2>&1 || true; fi
    rm -rf "$tmp"
}
trap cleanup EXIT
if [ -z "${ATOOM_POSTGRES_DSN:-}" ]; then
    if ! { command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; }; then
        if [ -n "${ATOOM_REQUIRE_POSTGRES:-}" ]; then
            echo "::error::conformance: there is no container runtime and the run is required to use PostgreSQL" >&2
            exit 1
        fi
        echo "conformance: SKIP: the search kit against search/postgres (no container runtime for PostgreSQL)"
        exit 0
    fi
    for try in 1 2 3; do # a public registry refuses an anonymous runner now and then
        docker pull --quiet "$image" >/dev/null && break
        [ "$try" -lt 3 ] || { echo "::error::conformance: the pull of $image failed three times" >&2; exit 1; }
        sleep $((try * 10))
    done
    container=$(docker run --detach --env POSTGRES_PASSWORD=local --publish 127.0.0.1::5432 "$image")
    # The password is a placeholder for this throwaway server.
    ATOOM_POSTGRES_DSN="postgres://postgres:local@$(docker port "$container" 5432/tcp | head -n 1)/postgres?sslmode=disable"
fi
export ATOOM_POSTGRES_DSN
go build -o "$tmp/postgres" ./cmd/postgres
"$kit" --print-declaration >"$tmp/declaration.json"
"$tmp/postgres" serve --dsn "$ATOOM_POSTGRES_DSN" --schema "kit_$$" --declaration "$tmp/declaration.json" --socket "$tmp/w" --read-socket "$tmp/r" &
pid=$!
for _ in $(seq 1 600); do
    [ -S "$tmp/w" ] && [ -S "$tmp/r" ] && break
    kill -0 "$pid" 2>/dev/null || { echo "conformance: the driver exited before it served" >&2; exit 1; }
    sleep 0.1
done
[ -S "$tmp/w" ] && [ -S "$tmp/r" ] || { echo "conformance: the sockets did not appear" >&2; exit 1; }
"$kit" --socket "$tmp/w" --read-socket "$tmp/r"
echo "conformance: the Go tests of search/postgres against the same PostgreSQL"
ATOOM_REQUIRE_POSTGRES=1 go test -count=1 ./...
