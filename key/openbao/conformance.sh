#!/usr/bin/env bash
# Runs the conformance kit of the key port against the thin main of this driver, through its UNIX socket, and then the Go tests of this
# module, both against one OpenBao (just conformance): a throwaway server in dev mode that this script starts in a container, on a
# loopback port, and removes at the end. It never uses another server: it reads no address and no token from the environment. Without a
# container runtime it says so and does nothing, and fails under ATOOM_REQUIRE_OPENBAO=1.
#
#   key/openbao/conformance.sh PATH-TO-key-conformance
set -euo pipefail
kit=${1:?usage: conformance.sh PATH-TO-key-conformance}
unset BAO_ADDR VAULT_ADDR BAO_TOKEN VAULT_TOKEN ATOOM_OPENBAO_ADDR ATOOM_OPENBAO_TOKEN ATOOM_OPENBAO_SEALED
cd "$(dirname "$0")"
# shellcheck source=tools/scripts/images.sh
. ../../tools/scripts/images.sh
if ! { command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; }; then
    if [ -n "${ATOOM_REQUIRE_OPENBAO:-}" ]; then
        echo "::error::conformance: there is no container runtime and the run is required to use OpenBao" >&2
        exit 1
    fi
    echo "conformance: SKIP: the key kit against key/openbao (no container runtime for OpenBao)"
    exit 0
fi
# A UNIX socket path holds about 108 bytes: the temporary directory is a short one.
tmp=$(mktemp -d /tmp/atoom-key-openbao.XXXXXX)
pid="" container=""
cleanup() {
    if [ -n "$pid" ]; then kill "$pid" 2>/dev/null || true; wait "$pid" 2>/dev/null || true; fi
    if [ -n "$container" ]; then docker rm --force --volumes "$container" >/dev/null 2>&1 || true; fi
    rm -rf "$tmp"
}
trap cleanup EXIT
pull_image "${openbao_image[@]}"
# The root token of this throwaway server, which lives in its memory and on a loopback port.
root=conformance-$$-$RANDOM$RANDOM
container=$(docker run --detach --publish 127.0.0.1::8200 "$pulled" server -dev -dev-root-token-id="$root" -dev-listen-address=0.0.0.0:8200)
address="http://$(docker port "$container" 8200/tcp | head -n 1)"
printf 'X-Vault-Token: %s\n' "$root" >"$tmp/header"
bao() { # method path [body]
    curl --silent --show-error --fail-with-body --header @"$tmp/header" --request "$1" ${3:+--data "$3"} "$address/v1/$2" >"$tmp/answer" ||
        { echo "conformance: $1 $2: $(cat "$tmp/answer")" >&2; return 1; }
}
for _ in $(seq 1 150); do
    curl --silent --fail "$address/v1/sys/health" >/dev/null && break
    sleep 0.2
done
bao POST sys/mounts/transit '{"type":"transit"}'

# The kit's declaration, without the purposes that agree: Transit has no key agreement and the driver refuses them. The keys are made
# here, as a deployment makes them, because the driver never makes one. The driver's token has the smallest policy of the README.
"$kit" --print-declaration --root |
    jq '{purposes: [.purposes[] | select(.algorithm != "ECDH-P384")]}' >"$tmp/purposes.json"
policy=""
rule() { policy+="path \"transit/$1\" { capabilities = [\"$2\"] }"$'\n'; }
while read -r name algorithm operations; do
    case "$algorithm" in
        ES256) type=ecdsa-p256 ;;
        ES384) type=ecdsa-p384 ;;
        RS256) type=rsa-2048 ;;
        ROOT) type=aes256-gcm96 ;;
        *) echo "conformance: the kit declares the algorithm $algorithm, which this script does not know" >&2; exit 1 ;;
    esac
    bao POST "transit/keys/atoom-$name" "{\"type\":\"$type\"}"
    rule "keys/atoom-$name" read
    case ",$operations," in *,sign,*) rule "sign/atoom-$name" update ;; esac
    case ",$operations," in *,encrypt,*) rule "encrypt/atoom-$name" update && rule "datakey/plaintext/atoom-$name" update ;; esac
    case ",$operations," in *,data_key,*) rule "datakey/plaintext/atoom-$name" update ;; esac
    case ",$operations," in *,decrypt,*) rule "decrypt/atoom-$name" update ;; esac
done < <(jq -r '.purposes[] | "\(.name) \(.algorithm) \(.operations // [] | join(","))"' "$tmp/purposes.json")
bao PUT sys/policies/acl/kit "$(jq -n --arg p "$policy" '{policy: $p}')"
bao POST auth/token/create '{"policies":["kit"],"no_default_policy":true,"ttl":"1h"}'
(umask 077 && jq -r .auth.client_token "$tmp/answer" >"$tmp/token")

# The thin main hardens for a root (records 0049 and 0055), and that is Linux only: elsewhere only the Go tests run.
if [ "$(uname -s)" = Linux ]; then
    go build -o "$tmp/openbao" ./cmd/openbao
    "$tmp/openbao" serve --socket "$tmp/s" --address "$address" --token-file "$tmp/token" --purposes "$tmp/purposes.json" &
    pid=$!
    for _ in $(seq 1 200); do
        [ -S "$tmp/s" ] && break
        kill -0 "$pid" 2>/dev/null || { echo "conformance: the driver exited before it served" >&2; exit 1; }
        sleep 0.05
    done
    [ -S "$tmp/s" ] || { echo "conformance: the socket did not appear" >&2; exit 1; }
    "$kit" --socket "$tmp/s"
    echo "conformance: the same over HTTP/1.1"
    "$kit" --socket "$tmp/s" --http1
else
    echo "conformance: skipped: the key kit against the thin main of key/openbao, which hardens for a root and runs on Linux only (record 0049)"
fi

echo "conformance: the Go tests of key/openbao against the same OpenBao"
export ATOOM_OPENBAO_ADDR="$address" ATOOM_OPENBAO_TOKEN="$root" ATOOM_REQUIRE_OPENBAO=1
go test -count=1 ./...
# A block may not require a driver nor a driver a block, so this test is with the others that need both.
echo "conformance: the seal block over this driver, against the same OpenBao (tools/interop)"
(cd ../../tools/interop && go test -count=1 -run '^TestSealOverOpenBao' .)
echo "conformance: the Go test of a sealed OpenBao"
bao PUT sys/seal
ATOOM_OPENBAO_SEALED=1 go test -count=1 -run '^TestLiveSealedIsUnavailable$' .
