#!/usr/bin/env bash
# Renders deploy/ and checks it:
#
# - kubeconform validates every object, strictly, against the Kubernetes
#   schemas of each version in KUBERNETES_VERSIONS;
# - hack/check_no_credentials.py fails on a Secret or a credential;
# - hack/check_rbac.py fails when the cloud controller manager lacks a
#   permission its controllers need (Services, their status, events, nodes,
#   the leader-election lease);
# - the cloud controller manager runs as the provider `origincloud`, with
#   --cluster-name from the kustomization's ConfigMap and leader election;
# - every image is pinned to a version tag.
#
# Needs kubectl (or kustomize), kubeconform and python3 with PyYAML.
set -euo pipefail

cd "$(dirname "$0")/.."

KUBERNETES_VERSIONS="${KUBERNETES_VERSIONS:-1.34.0 1.37.0}"

# kubeconform reads only files named .yaml, .yml or .json.
rendered="$(mktemp --suffix=.yaml)"
trap 'rm -f "${rendered}"' EXIT

if command -v kustomize >/dev/null; then
  kustomize build deploy/ >"${rendered}"
else
  kubectl kustomize deploy/ >"${rendered}"
fi
objects="$(grep -c '^kind:' "${rendered}")"
echo "rendered ${objects} objects"

for version in ${KUBERNETES_VERSIONS}; do
  echo "kubeconform, Kubernetes ${version}"
  status=0
  summary="$(kubeconform -strict -summary \
    -kubernetes-version "${version}" \
    -schema-location default \
    "${rendered}")" || status=$?
  echo "${summary}"
  [[ "${status}" -eq 0 ]] || exit "${status}"
  # Every object rendered was validated, none skipped.
  grep -q "^Summary: ${objects} resources found in 1 file - Valid: ${objects}," <<<"${summary}" \
    || { echo "kubeconform didn't validate all ${objects} objects"; exit 1; }
done

python3 hack/check_no_credentials.py "${rendered}"
python3 hack/check_rbac.py "${rendered}"

python3 - "${rendered}" <<'EOF'
import sys
import yaml

docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if isinstance(d, dict)]
deployment = next(d for d in docs if d["kind"] == "Deployment")
config = next(d for d in docs if d["kind"] == "ConfigMap")
spec = deployment["spec"]
container = spec["template"]["spec"]["containers"][0]
args = container["args"]
problems = []
if spec.get("replicas") != 1:
    problems.append(f"replicas is {spec.get('replicas')}, want 1")
for want in ("--cloud-provider=origincloud", "--cluster-name=$(CLUSTER_NAME)", "--leader-elect=true"):
    if want not in args:
        problems.append(f"the args lack {want}")
env = {e["name"]: e for e in container.get("env") or []}
ref = env.get("CLUSTER_NAME", {}).get("valueFrom", {}).get("configMapKeyRef", {})
if ref.get("name") != config["metadata"]["name"] or ref.get("key") != "CLUSTER_NAME":
    problems.append(f"CLUSTER_NAME doesn't come from the ConfigMap {config['metadata']['name']}")
tolerated = {t.get("key") for t in spec["template"]["spec"].get("tolerations") or []}
for key in ("node.cloudprovider.kubernetes.io/uninitialized", "node-role.kubernetes.io/control-plane"):
    if key not in tolerated:
        problems.append(f"the pod doesn't tolerate {key}")
for p in problems:
    print(p, file=sys.stderr)
if problems:
    sys.exit(1)
print("one replica with leader election, the provider origincloud, --cluster-name from the ConfigMap")
EOF

unpinned="$(grep -E '^\s+image:' "${rendered}" | grep -vE ':v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$' || true)"
if [[ -n "${unpinned}" ]]; then
  echo "images not pinned to a version:"; echo "${unpinned}"; exit 1
fi
echo "every image is pinned"
