#!/usr/bin/env bash
# Checks a built image of the cloud controller manager by running it: it
# starts, runs as a user other than root, holds the CA certificates its TLS
# calls need, and knows the provider's flags.
#
#   hack/smoke-test-image.sh IMAGE
set -euo pipefail

image="${1:?usage: hack/smoke-test-image.sh IMAGE}"
fail() { echo "FAIL: $*" >&2; exit 1; }

echo "== help"
help="$(docker run --rm "${image}" --help 2>&1)" || fail "the image doesn't start: ${help}"
for flag in --cloud-provider --project --region; do
  grep -q -- "${flag} " <<<"${help}" || fail "--help doesn't list ${flag}"
done

echo "== user"
user="$(docker run --rm --entrypoint /usr/bin/id "${image}" -u)"
[[ "${user}" != "0" ]] || fail "the image runs as root"

echo "== CA certificates"
docker run --rm --entrypoint /usr/bin/test "${image}" -s /etc/ssl/certs/ca-certificates.crt \
  || fail "the image has no CA certificates"

echo "OK: ${image}"
