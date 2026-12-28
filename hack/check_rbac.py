#!/usr/bin/env python3
"""Fails if rendered manifests don't grant the cloud controller manager the
Kubernetes permissions its controllers need.

Reads a multi-document YAML stream (rendered manifests) from the file given,
or stdin. Finds the cloud controller manager's Deployment and its service
account, follows every RoleBinding and ClusterRoleBinding to that service
account to the Role or ClusterRole in the manifests, and checks that their
rules grant every permission in REQUIRED: cluster-wide ones through a
ClusterRoleBinding, namespaced ones (the leader-election lease) in the
Deployment's namespace or cluster-wide.

A rule with "*" for its group, resource or verb grants all of them. A rule
with resourceNames grants a permission only where REQUIRED names one of them. Exits 1
when a permission is missing, 0 otherwise.
"""

import sys

import yaml

DEPLOYMENT = "origincloud-cloud-controller-manager"

# (API group, resource, verbs, scope), why, and the object's name when the
# permission is needed for one only. "cluster" is granted only through a
# ClusterRoleBinding; "namespace" in the Deployment's namespace.
REQUIRED = [
    ("", "nodes", ["get", "list", "watch", "update", "patch", "delete"], "cluster",
     "cloud-node initializes nodes; cloud-node-lifecycle deletes and taints them"),
    ("", "nodes/status", ["patch"], "cluster", "cloud-node sets a node's addresses"),
    ("", "services", ["get", "list", "watch", "patch", "update"], "cluster",
     "the service controller, and the dns-name annotation"),
    ("", "services/status", ["patch", "update"], "cluster",
     "the load balancer's address in a Service's status"),
    ("", "events", ["create", "patch"], "cluster", "Warning events on Services"),
    ("coordination.k8s.io", "leases", ["get", "create", "update"], "namespace",
     "leader election"),
    ("", "namespaces", ["get"], "cluster",
     "the cluster's UID, in the node security group rules", "kube-system"),
]


def grants(rules, group, resource, verb, name=None):
    for rule in rules or []:
        if not isinstance(rule, dict):
            continue
        groups = rule.get("apiGroups") or []
        resources = rule.get("resources") or []
        verbs = rule.get("verbs") or []
        names = rule.get("resourceNames")
        if names and name not in names:
            continue  # granted for some objects only
        if (group in groups or "*" in groups) and (resource in resources or "*" in resources) \
                and (verb in verbs or "*" in verbs):
            return True
    return False


def name_of(doc):
    return (doc.get("metadata") or {}).get("name")


def namespace_of(doc):
    return (doc.get("metadata") or {}).get("namespace")


def check(docs):
    docs = [d for d in docs if isinstance(d, dict)]
    deployments = [d for d in docs if d.get("kind") == "Deployment" and name_of(d) == DEPLOYMENT]
    if len(deployments) != 1:
        return [f"want one Deployment {DEPLOYMENT}, found {len(deployments)}"]
    deployment = deployments[0]
    namespace = namespace_of(deployment) or "default"
    pod_spec = ((deployment.get("spec") or {}).get("template") or {}).get("spec") or {}
    account = pod_spec.get("serviceAccountName") or "default"

    if not any(d.get("kind") == "ServiceAccount" and name_of(d) == account
               and (namespace_of(d) or "default") == namespace for d in docs):
        return [f"no ServiceAccount {namespace}/{account}, which the Deployment runs as"]

    roles = {("ClusterRole", name_of(d)): d.get("rules") for d in docs if d.get("kind") == "ClusterRole"}
    roles.update({("Role", namespace_of(d) or "default", name_of(d)): d.get("rules")
                  for d in docs if d.get("kind") == "Role"})

    def bound_to_account(binding):
        binding_ns = namespace_of(binding) or "default"
        for s in binding.get("subjects") or []:
            if s.get("kind") != "ServiceAccount" or s.get("name") != account:
                continue
            # A RoleBinding's subject without a namespace is in the binding's.
            if (s.get("namespace") or binding_ns) == namespace:
                return True
        return False

    cluster_rules, namespace_rules = [], []
    for b in docs:
        if b.get("kind") not in ("ClusterRoleBinding", "RoleBinding") or not bound_to_account(b):
            continue
        ref = b.get("roleRef") or {}
        if ref.get("kind") == "ClusterRole":
            rules = roles.get(("ClusterRole", ref.get("name")))
        else:
            rules = roles.get(("Role", namespace_of(b) or "default", ref.get("name")))
        if rules is None:
            continue  # a role from outside the manifests, such as system:auth-delegator
        if b.get("kind") == "ClusterRoleBinding":
            cluster_rules.extend(rules)
        elif (namespace_of(b) or "default") == namespace:
            namespace_rules.extend(rules)

    problems = []
    for group, resource, verbs, scope, why, *name in REQUIRED:
        available = cluster_rules + (namespace_rules if scope == "namespace" else [])
        missing = [v for v in verbs if not grants(available, group, resource, v, *name)]
        if missing:
            where = "cluster-wide" if scope == "cluster" else f"in namespace {namespace}"
            qualified = f"{resource}.{group}" if group else resource
            problems.append(f"{account} may not {', '.join(missing)} {qualified} {where} ({why})")
    return problems


def main():
    stream = open(sys.argv[1]) if len(sys.argv) > 1 else sys.stdin
    with stream:
        docs = list(yaml.safe_load_all(stream))
    problems = check(docs)
    for p in problems:
        print(p, file=sys.stderr)
    if problems:
        print(f"{len(problems)} permission(s) missing", file=sys.stderr)
        return 1
    print(f"the cloud controller manager has every permission it needs ({len(REQUIRED)} checked)")
    return 0


if __name__ == "__main__":
    sys.exit(main())
