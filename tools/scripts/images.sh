# shellcheck shell=bash disable=SC2034
# The container images of the conformance scripts, for `.`: each an image and the same image elsewhere, pinned by the digest of its multi-arch
# index, so that an amd64 and an arm64 machine pull their own.

dynamodb_digest=sha256:6ada631ec7aa5fc83446855eb17233e3dad184fec47477e8140c6c569cfe0c86 # 3.3.2
dynamodb_image=("public.ecr.aws/aws-dynamodb-local/aws-dynamodb-local@$dynamodb_digest" "docker.io/amazon/dynamodb-local@$dynamodb_digest")
openbao_digest=sha256:6e7c059d654591ae0bc342e9d86d7f8e8c63ecc3353d1b7ea9087da302969908 # 2.7.4
openbao_image=("quay.io/openbao/openbao@$openbao_digest" "docker.io/openbao/openbao@$openbao_digest")
postgres_version=18.4-alpine@sha256:9a8afca54e7861fd90fab5fdf4c42477a6b1cb7d293595148e674e0a3181de15
postgres_image=("public.ecr.aws/docker/library/postgres:$postgres_version" "docker.io/library/postgres:$postgres_version")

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
            echo "the pull of $image failed (try $i of 7)" >&2
        done
        sleep "$pause"
    done
    echo "::error::the pull of $1 failed seven times, there and at $2" >&2
    return 1
}
