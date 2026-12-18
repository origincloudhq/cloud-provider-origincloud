#!/usr/bin/env bash
# Checks a built image of the cloud controller manager by running it: it
# starts, runs as a user other than root, knows the provider's flags, and a
# Go program in it makes a TLS call to the Origin Cloud API, verifying the
# server's certificate against the image's own trust store.
#
#   hack/smoke-test-image.sh IMAGE [URL]
#
# URL is the HTTPS endpoint the TLS call goes to, the compute API by
# default; any HTTP answer will do. Needs docker and Go.
set -euo pipefail

cd "$(dirname "$0")/.."

image="${1:?usage: hack/smoke-test-image.sh IMAGE [URL]}"
url="${2:-https://compute.origincloudapis.eu/}"
fail() { echo "FAIL: $*" >&2; exit 1; }

echo "== help"
help="$(docker run --rm "${image}" --help 2>&1)" || fail "the image doesn't start: ${help}"
for flag in --cloud-provider --cluster-name --project --region \
  --credentials --federated-token-file; do
  grep -q -- "${flag} " <<<"${help}" || fail "--help doesn't list ${flag}"
done

echo "== user"
user="$(docker run --rm --entrypoint /usr/bin/id "${image}" -u)"
[[ "${user}" != "0" ]] || fail "the image runs as root"

echo "== CA certificates"
docker run --rm --entrypoint /usr/bin/test "${image}" -s /etc/ssl/certs/ca-certificates.crt \
  || fail "the image has no CA certificates"

# The cloud controller manager is a static Go binary, which reads the trust
# store from the image's /etc/ssl/certs. tlsprobe is one too, built for the
# image's architecture and run in the image, as its user: what it verifies,
# the cloud controller manager does.
echo "== TLS call to ${url}"
probe_dir="$(mktemp -d)"
trap 'rm -rf "${probe_dir}"' EXIT
arch="$(docker image inspect -f '{{.Architecture}}' "${image}")"
CGO_ENABLED=0 GOOS=linux GOARCH="${arch}" go build -o "${probe_dir}/tlsprobe" ./hack/tlsprobe
chmod 0755 "${probe_dir}" "${probe_dir}/tlsprobe"
probe=(docker run --rm -v "${probe_dir}:/probe:ro" --entrypoint /probe/tlsprobe)

"${probe[@]}" "${image}" "${url}" || fail "the image can't make a TLS call to ${url}"

# The same call with the trust store hidden must fail on the certificate,
# so that the call above passed because of the image's trust store, and
# not because the probe brings roots of its own or never verified.
if out="$("${probe[@]}" -e SSL_CERT_FILE=/dev/null -e SSL_CERT_DIR=/nonexistent "${image}" "${url}" 2>&1)"; then
  fail "the TLS call succeeded without a trust store: ${out}"
fi
grep -q "certificate signed by unknown authority" <<<"${out}" \
  || fail "without a trust store, the TLS call failed for another reason: ${out}"
echo "without the trust store, refused as it must be: ${out}"

echo "OK: ${image}"
