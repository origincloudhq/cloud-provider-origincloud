# Origin Cloud provider for Kubernetes

The cloud controller manager for Kubernetes clusters whose nodes are Origin
Cloud instances. It implements Kubernetes'
[cloud provider interface](https://github.com/kubernetes/cloud-provider) as
the provider `origincloud`: every node learns its provider ID, addresses,
instance type, zone and region from the platform, the `Node` of a deleted
instance is deleted, the `Node` of a stopped instance is marked as shut
down, and a `Service` of type `LoadBalancer` gets an Origin Cloud network
load balancer.

It runs on a node of the cluster, or
[outside it](#run-outside-the-cluster).

The cloud controller manager calls Origin Cloud's public REST API through
[`go.origincloud.eu/sdk`](https://github.com/origincloudhq/sdk-go). It is
built on the Kubernetes 1.37 libraries (`k8s.io/cloud-provider` and the
other `k8s.io/*` modules at `v0.37.4`).

## Status

| Part | State |
|---|---|
| Nodes (`InstancesV2`): provider ID, addresses, instance type, zone, region | Done |
| Node lifecycle: deleted instances, stopped instances | Done |
| Load balancers (`Service type=LoadBalancer`) on network load balancers | Done |
| NodePort rules in the nodes' security groups, `loadBalancerSourceRanges` through them | Done, with `--node-security-groups` |
| `loadBalancerSourceRanges` on the load balancer itself | Planned |
| Container image release, install manifests | Done |
| Routes, zones, clusters | Not offered |

Routes are not offered: pod networking is an overlay CNI's. `Zones` and
`Clusters` are not offered either; `InstancesV2` answers each node's zone
and region.

## Install

`deploy/` installs the cloud controller manager on a Kubernetes cluster
whose nodes are Origin Cloud instances, as plain YAML with a
`kustomization.yaml`. That includes a cluster you run yourself, with k3s or
kubeadm:

| Object | What it is |
|---|---|
| `Deployment` `origincloud-cloud-controller-manager` | One replica with leader election. It tolerates the `node.cloudprovider.kubernetes.io/uninitialized` taint, which every node carries until the cloud controller manager initializes it, and the control-plane taints. It prefers a control-plane node. |
| `ConfigMap` `origincloud-cloud-controller-manager` | `CLUSTER_NAME`, which becomes `--cluster-name`, `ORIGINCLOUD_REGION`, `ORIGINCLOUD_NODE_SECURITY_GROUPS` and `ORIGINCLOUD_NODE_PORT_RANGE`, generated from the kustomization |
| RBAC | A `ClusterRole` with upstream's `system:cloud-controller-manager` permissions for the controllers it runs; a `Role` for its leader-election lease; the bindings every Kubernetes component's secure port needs |

Everything goes to `kube-system`, and stays there: the secure port reads the
API server's client CA through the role `extension-apiserver-authentication-reader`,
which exists only in `kube-system`. The image is pinned to a release of
this repository.

The cloud controller manager runs the controllers `cloud-node-controller`,
`cloud-node-lifecycle-controller` and `service-lb-controller`, with
`--cloud-provider=origincloud`. Like the CSI driver's controller, it uses
the node's network (`hostNetwork`), because the metadata service it gets its
credentials from answers only an instance's own address. It uses the node's
DNS resolver, because the cluster's DNS can't run before the cloud
controller manager has initialized a node. Its secure port is `10258` on
the node, with `/healthz` for the liveness probe.

### Prerequisites

- **The cluster's tag on every node instance.** Each instance that is a node
  must carry the tag `ccm.origincloud.eu/cluster=<cluster name>`, with the
  value of `--cluster-name` (`CLUSTER_NAME` in the manifests). Without it the
  node is never initialized, and no load balancer forwards to it. Whatever
  provisions the node sets the tag: you, a launch template, Cluster API or a
  managed Kubernetes service. The cloud controller manager never sets it, and
  a kubelet can't: changing an instance's tags needs the project's compute
  permissions. On an instance that exists, with the
  [`origin` CLI](https://github.com/origincloudhq/cli):

  ```sh
  instance=projects/my-project/zones/eu-central1-az1/instances/i-0a1b2c3d
  # --tag replaces all of an instance's tags: read them first, and give
  # every one to keep as a --tag of its own.
  origin compute get-instance --instance "${instance}" -o json
  origin compute update-instance --instance "${instance}" \
    --tag ccm.origincloud.eu/cluster=my-cluster
  ```

  **Upgrading from a release without this check:** tag every node's
  instance first. An untagged node is left out of the load balancers. If
  every node is untagged, the load balancers keep their members, and each
  Service's sync fails until the instances are tagged.
- **The nodes' service account.** The cloud controller manager
  authenticates as the service account of the instance it runs on (see
  [Credentials](#credentials)). Bind `roles/compute.cloud-controller` on the
  cluster's project to the service account of every instance it may run on:
  the control-plane nodes, or every node if the control plane runs no pods.
  The manifests hold no credential and no `Secret`, and CI fails if one
  appears.
- **Kubelets with `--cloud-provider=external`**, on every node. A kubelet
  started this way registers its `Node` with the taint
  `node.cloudprovider.kubernetes.io/uninitialized`, and the cloud
  controller manager sets the node's provider ID, addresses, instance type,
  zone and region, then removes the taint. Kubernetes' cloud node
  controller initializes only nodes that carry the taint, so set the flag before a node
  registers. Pods other than the cloud controller manager and the
  DaemonSets that tolerate everything wait for it.
- **Optional: the kubelet's `--provider-id`.** Without it, the cloud
  controller manager finds a node's instance by the private address in the
  node's name, or its `InternalIP` (see [How it works](#how-it-works)). With
  it, the instance is named, and nothing needs to match. The metadata
  service answers the instance's full name, and the provider ID is its
  relative name after `origincloud://`:

  ```sh
  name="$(curl -fsS http://169.254.169.254/origin/v1/instance | jq -r .name)"
  provider_id="origincloud://${name#//compute.origincloudapis.eu/}"
  # origincloud://projects/my-project/zones/eu-central1-az1/instances/i-0a1b2c3d
  ```

  and the kubelet then runs with `--provider-id="${provider_id}"`.
- **kubeadm** sets the kubelet's flag through `nodeRegistration`, in the
  `InitConfiguration` and every `JoinConfiguration`:

  ```yaml
  nodeRegistration:
    kubeletExtraArgs:
      - name: cloud-provider
        value: external
  ```

### k3s

k3s brings its own cloud controller manager, which must be off, and the
kubelets need the flag. On every server:

```sh
k3s server \
  --disable-cloud-controller \
  --disable=servicelb \
  --kubelet-arg=cloud-provider=external \
  --kube-proxy-arg=healthz-bind-address=0.0.0.0
```

and on every agent:

```sh
k3s agent \
  --kubelet-arg=cloud-provider=external \
  --kube-proxy-arg=healthz-bind-address=0.0.0.0
```

Every server's and agent's instance also needs the cluster's name, the
`CLUSTER_NAME` you install with below, as a tag (see
[Prerequisites](#prerequisites)):

```sh
# For each instance. --tag replaces all of its tags, so repeat it for every
# tag to keep.
origin compute update-instance \
  --instance projects/my-project/zones/eu-central1-az1/instances/i-0a1b2c3d \
  --tag ccm.origincloud.eu/cluster=my-cluster
```

Add `--kubelet-arg=provider-id=...` to either, as above, to name each node's
instance. `--disable=servicelb` turns off k3s's own load balancer, which
would otherwise answer Services of type `LoadBalancer` too. k3s binds
kube-proxy's health endpoint to `127.0.0.1` only, and the load balancer's
health check of a UDP port calls it on the node's address, port 10256 (see
[Load balancers](#load-balancers)): without
`--kube-proxy-arg=healthz-bind-address=0.0.0.0`, every node of a UDP
Service with `externalTrafficPolicy: Cluster` stays unhealthy. The same
flags can go in `/etc/rancher/k3s/config.yaml` (`disable-cloud-controller:
true`, `disable: [servicelb]`, `kubelet-arg: [cloud-provider=external]`,
`kube-proxy-arg: [healthz-bind-address=0.0.0.0]`).

### Install with kustomize

The cloud controller manager needs the cluster's name, which tags
everything it creates and so must differ between two clusters in one
project (see [Tags](#tags)). Set it in an overlay, a directory with this
`kustomization.yaml`:

```yaml
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - https://github.com/origincloudhq/cloud-provider-origincloud/deploy?ref=v0.5.0
configMapGenerator:
  - name: origincloud-cloud-controller-manager
    namespace: kube-system
    behavior: merge
    literals:
      - CLUSTER_NAME=my-cluster
      # Optional: the region whose API to call. Empty, the regionless one.
      # - ORIGINCLOUD_REGION=eu-central1
      # Optional: the nodes' security groups, to keep NodePort rules in.
      # - ORIGINCLOUD_NODE_SECURITY_GROUPS=//network.origincloudapis.eu/projects/my-project/regions/eu-central1/securityGroups/my-group
      # Optional: the cluster's NodePort range, if not 30000-32767.
      # - ORIGINCLOUD_NODE_PORT_RANGE=30000-32767
```

```sh
kubectl apply -k ./my-overlay
kubectl -n kube-system rollout status deployment/origincloud-cloud-controller-manager
kubectl get nodes -o custom-columns='NAME:.metadata.name,PROVIDER-ID:.spec.providerID,ZONE:.metadata.labels.topology\.kubernetes\.io/zone'
```

Without the name, the cloud controller manager exits with `--cluster-name
must not be empty`. An overlay is also where to name the project
(`--project`, by a patch to the args) if the instances it runs on are in
another project than the nodes, or to change tolerations or resources.

Each release also carries `deploy/` rendered as one file,
`origincloud-cloud-controller-manager.yaml`, for a cluster without
kustomize; set `CLUSTER_NAME` in its `ConfigMap` before applying it.

### Check the manifests

```sh
hack/check-manifests.sh
```

renders `deploy/` and checks it as the `Manifests` workflow does: every
object against the Kubernetes schemas with
[kubeconform](https://github.com/yannh/kubeconform), no `Secret` and no
credential in any object (`hack/check_no_credentials.py`), every
Kubernetes permission the controllers need granted to the cloud controller
manager's service account (`hack/check_rbac.py`), the provider, the
cluster name's source, one replica with leader election, and every image
pinned. It needs `kubectl`, `kubeconform` and Python with PyYAML.

## Run outside the cluster

The cloud controller manager can run off the cluster's nodes, such as in a
provider-run control plane, where it has no instance and no metadata service.
It then reaches the cluster's API server with a kubeconfig, and gets its
Origin Cloud credential by exchanging a Kubernetes service account token at
the security token service (`https://sts.origincloudapis.eu`).
`ORIGINCLOUD_STS_ENDPOINT` moves the exchange to another service. It is an
override for tests and must be an https URL (plain http is taken for a
loopback address only, such as a local test server's), or the cloud
controller manager refuses to start:

```sh
origincloud-cloud-controller-manager \
  --cloud-provider=origincloud \
  --cluster-name=my-cluster \
  --credentials=federated-token-file \
  --federated-token-file=/var/run/secrets/origincloud/token \
  --project=my-project \
  --kubeconfig=/etc/origincloud-ccm/kubeconfig \
  --authentication-kubeconfig=/etc/origincloud-ccm/kubeconfig \
  --authorization-kubeconfig=/etc/origincloud-ccm/kubeconfig \
  --controllers=cloud-node-controller,cloud-node-lifecycle-controller,service-lb-controller \
  --configure-cloud-routes=false \
  --leader-elect=true \
  --leader-elect-resource-namespace=kube-system
```

- **The cluster** whose nodes it manages is the one `--kubeconfig` names. Its
  kubelets run with `--cloud-provider=external`, as in
  [Prerequisites](#prerequisites). Apply `deploy/rbac.yaml` to it, and make
  the kubeconfig's user the service account
  `kube-system/origincloud-cloud-controller-manager` that the file binds
  (create the `ServiceAccount` too), or bind the same roles to another user.
  `--authentication-kubeconfig` and `--authorization-kubeconfig` are what the
  secure port (`10258`) checks its callers with; without them it looks for an
  in-cluster configuration and fails to start.
- **The token** is a Kubernetes service account token with the audience
  `https://sts.origincloudapis.eu`. Where the cloud controller manager runs as
  a pod of another cluster, mount it as a projected volume, which the kubelet
  rotates; the file is read again at every exchange:

  ```yaml
  volumes:
    - name: origincloud-token
      projected:
        sources:
          - serviceAccountToken:
              path: token
              audience: https://sts.origincloudapis.eu
              expirationSeconds: 3600
  ```

  mounted at `/var/run/secrets/origincloud`, and readable by the user the
  image runs as (`65532`).
- **The service account** is a workload service account with a federated
  credential that trusts the token's issuer, audience and subject, bound to
  `roles/compute.cloud-controller` on `--project`.
- **The token file is the credential.** Whoever can read it, or create a token
  for the service account it belongs to, can act as the cloud controller
  manager. Keep both to the cloud controller manager.

## Image

The cloud controller manager ships as one multi-arch image (`linux/amd64`,
`linux/arm64`):

```
ghcr.io/origincloudhq/cloud-provider-origincloud:<version>
```

such as `ghcr.io/origincloudhq/cloud-provider-origincloud:v0.1.0`. There is
no `latest` tag: pin a version. The image holds the static binary as its
entrypoint, on a Debian slim base with the CA certificates for the TLS
calls to the Origin Cloud APIs, and runs as user `65532`.

## How it works

Run the cluster's kubelets with `--cloud-provider=external`, and the cloud
controller manager with `--cloud-provider=origincloud`. Kubernetes' node
controllers then ask the provider about each node.

- **Provider ID**: `origincloud://` followed by the instance's resource name,
  `origincloud://projects/{project}/zones/{zone}/instances/{instance}`. A
  provider ID is parsed strictly: any other form is an error, and nothing is
  completed from parts. One that names another project than `--project` is
  refused without a request, as a node's kubelet writes it: the `Node` is
  neither initialized nor deleted, and load balancers leave it out.
- **Which instances are nodes**: a kubelet writes its node's provider ID,
  name and addresses, so what the `Node` says isn't enough.
  - The instance must carry the tag
    `ccm.origincloud.eu/cluster=<cluster name>`, whether it is found by
    provider ID or by address.
  - Only one `Node` holds an instance: the one whose provider ID names it,
    and of several, the one created first. Another `Node` on that instance is
    refused. A `Node` left over from a renamed instance holds it too, until
    you delete it.

  - A `Node` whose provider ID doesn't parse, or whose addresses match more
    than one of the cluster's instances, is refused too. An instance
    without the tag doesn't count as a match.

  A refused `Node` is neither initialized nor deleted, load balancers leave
  it out, and the cloud controller manager logs why. When every node is
  refused for the missing tag, the load balancers keep the members they
  have and each Service's sync fails, naming the tag.

  Which `Node` holds an instance isn't bound to the kubelet that runs on
  it. A kubelet that registers a `Node` naming a tagged instance before
  that instance's own node is initialized holds the instance. The real
  node is then refused, and the error names both. Delete the `Node` that
  isn't the instance.
- **Finding a node's instance**: by its provider ID once it has one. A node
  without one, which the node controller is about to initialize, is found
  among the project's instances, in every zone that holds instances:
  - by the private IPv4 address in its name. The guest's hostname, and so
    the node's default name, is `ip-a-b-c-d.internal`: the boot interface's
    private IPv4 address with dots as dashes.
  - else by its `InternalIP` addresses.

  A terminated instance is no candidate. No match is
  `cloudprovider.InstanceNotFound`; more than one is an error, and the node
  needs its provider ID set by hand.
- **Instance type**: the instance type's id, such as `gp1.core.2`, the last
  segment of the instance's `instance_type`. It becomes the node's
  `node.kubernetes.io/instance-type` label.
- **Zone and region**: the instance's zone, such as `eu-central1-az1`, and
  its region from the platform's zone catalog, such as `eu-central1`. They
  become the node's `topology.kubernetes.io/zone` and
  `topology.kubernetes.io/region` labels.
- **Addresses**, in this order:
  - an `InternalIP` for each network interface's private IPv4 address, and
    for its IPv6 address if it has one, boot interface first;
  - an `ExternalIP` for the floating IP associated with each interface, in
    the same order;
  - the node's name as its `Hostname`.
- **A deleted instance**: the instance doesn't exist once the API answers
  `NOT_FOUND`, or once it is `TERMINATED`. A terminated instance stays
  readable for a day, but never comes back. The node lifecycle controller
  then deletes the `Node`. Any other error, such as the API being
  unavailable or refusing the credentials, is returned as an error, so that
  a transient error never deletes a node.
- **A stopped instance**: a `STOPPING` or `STOPPED` instance is shut down.
  The node lifecycle controller taints its `Node` with
  `node.cloudprovider.kubernetes.io/shutdown`. The `Node` stays: a stopped
  instance keeps its volumes and addresses, and can be started again.

## Load balancers

A `Service` of type `LoadBalancer` gets a network load balancer, regional,
with a zonal part per zone. Kubernetes' service controller calls the
provider whenever the Service or the set of nodes changes.

- **Zonal parts**: by default, one per zone that has a node when the load
  balancer is created, in the subnet of the boot interface of that zone's
  first node by name. The annotation `load-balancer.origincloud.eu/subnets`
  names the subnets instead. Zonal parts never change once the load balancer
  exists: a node in a zone without a part gets no traffic through that zone,
  and the Service gets the Warning event `ZoneWithoutLoadBalancerPart`. The
  provider doesn't recreate the load balancer, because that would change its
  addresses; recreate the Service to add a part.
- **Scheme**: internet-facing by default, on a floating IP per zonal part
  that the provider creates. The annotation
  `load-balancer.origincloud.eu/internal: "true"` makes it internal: each
  part gets an address of its subnet. The scheme never changes either: a
  Service that asks for another scheme, other subnets or other floating IPs
  than its load balancer has gets the Warning event `LoadBalancerImmutable`.
- **Ports**: each Service port gets a target group and a listener. The
  listener accepts the port's protocol (TCP or UDP) on the Service port and
  forwards to the target group, which sends it to the NodePort of every node.
  Mixed protocols in one Service are supported. A changed NodePort changes
  the target group in place; a changed protocol or Service port replaces the
  target group and the listener.
- **Targets**: the provider tags the instance of every node it is given with
  `ccm.origincloud.eu/lb-member=<cluster name>`, and takes the tag off the
  instances of nodes that left, such as those labeled
  `node.kubernetes.io/exclude-from-external-load-balancers`. Every target
  group selects exactly that tag, so a node change changes no target group.
  When the cluster has no load balancer left, the tag goes from every
  instance. Changing it never undoes another writer's tag change: each update
  carries the instance's `etag`, and when the instance has changed since it
  was read, the provider reads it again and retries.
- **Health checks**:

  | Service | Health check |
  |---|---|
  | `externalTrafficPolicy: Local` | HTTP `GET /healthz` on the Service's `healthCheckNodePort` |
  | `externalTrafficPolicy: Cluster`, TCP port | TCP on the NodePort |
  | `externalTrafficPolicy: Cluster`, UDP port | HTTP `GET /healthz` on port 10256, kube-proxy's health endpoint |

  A UDP NodePort can't be checked over TCP, so a UDP port with
  `externalTrafficPolicy: Cluster` relies on kube-proxy: it must listen on
  port 10256 on the node's address, not only on `127.0.0.1`. kubeadm's
  kube-proxy binds `0.0.0.0:10256` by default; k3s needs
  `--kube-proxy-arg=healthz-bind-address=0.0.0.0` (see [k3s](#k3s)).

- **Status**: `status.loadBalancer.ingress` lists an `ip` per zonal part, its
  address, by zone, once the load balancer serves. While it is
  `PROVISIONING`, the provider asks the service controller to look again in
  15 seconds. The load balancer's DNS name, which answers with the address
  of every zone that has a healthy target, goes in the Service's annotation
  `load-balancer.origincloud.eu/dns-name`.
- **Clients' addresses**: the load balancer rewrites only the destination, so
  the nodes see the client's address. The nodes' security groups must admit
  the clients on the NodePorts. The provider changes no security group unless
  you name them with `--node-security-groups` (see
  [Node security groups](#node-security-groups)).
- **Deletion**: deleting the Service, or changing its type, deletes the
  listeners, then the target groups, then the load balancer, then the
  floating IPs the provider created, each found by its tags. A step that
  finds its resource gone is done, so a deletion that was cut short picks up
  where it stopped. Floating IPs named with the annotation
  `load-balancer.origincloud.eu/floating-ips` stay.

### Node security groups

With `--node-security-groups`, or `ORIGINCLOUD_NODE_SECURITY_GROUPS` (in the
manifests' `ConfigMap`), the cloud controller manager keeps ingress rules in
those security groups that admit each `LoadBalancer` Service's clients on its
NodePorts. The value is a comma-separated list of full names,
`//network.origincloudapis.eu/projects/{project}/regions/{region}/securityGroups/{security_group}`.
The groups must be in `--project`, or the cloud controller manager refuses to
start. Name groups that the nodes' network interfaces are in: it doesn't check
that.

**With this flag, whoever can create a `LoadBalancer` Service can open its
NodePorts, within `--node-port-range`, on every node in those groups.** Grant
that Kubernetes permission accordingly.

- **Rules**: in every listed group, one ingress rule per Service port and
  source range, for the port's protocol and NodePort. The source ranges are
  `spec.loadBalancerSourceRanges`, else the annotation
  `service.beta.kubernetes.io/load-balancer-source-ranges`. Only IPv4 ranges
  are served: a Service with another value gets no load balancer.
- **Without source ranges**, an internet-facing load balancer's Service admits
  `0.0.0.0/0`, and an internal one's the IPv4 range of its VPC. Name source
  ranges for clients that reach an internal load balancer from elsewhere, such
  as over a VPN.
- **NodePort range**: rules are only made for NodePorts within
  `--node-port-range`, or `ORIGINCLOUD_NODE_PORT_RANGE`, `30000-32767` by
  default. A Service with a NodePort outside it gets no load balancer, and
  loses its rules. Set it to the API server's `--service-node-port-range` if
  that differs.
- **Ownership**: each rule's description names the cluster (by `--cluster-name`
  and by the UID of its `kube-system` namespace), the Service and the port,
  such as
  `ccm.origincloud.eu cluster="my-cluster" uid="0b8f…" service="default/web" port="TCP-443"`.
  A long `<namespace>/<name>` is cut short and ends in `~` and a digest. The
  cloud controller manager deletes only ingress rules with such a description
  of its own cluster and the Service at hand, so clusters can share a group,
  and changes no rule. Don't edit or copy these descriptions.
  `--cluster-name` can be at most about 120 characters with this flag.
- **When**: rules follow the Service when it changes and when the cloud
  controller manager starts, and are deleted with it. A rule you delete comes
  back at the next of these. A failure is a Warning event on the Service, and
  is retried.
- **Changes** add the new rules first and delete the old ones only once all of
  them exist in the group. While one can't be added, such as to a full group,
  the Service's old rules stay there, even ones that admit more than the
  Service now asks: see to the event.
- **Health checks** need no rule: they come from `169.254.169.254`, on the
  node's own host, which security groups don't filter.
- **Source ranges restrict clients only if no other rule admits them**:
  remove rules that open the NodePort range to more clients, from every group
  the nodes' interfaces are in. For an internal load balancer, clients in its
  own subnet arrive from the load balancer's address, so their Service's
  ranges have to include that subnet.
- **Limits**: a group holds 120 rules by default, both directions together.
- **Taking a group off the list**, or unsetting the flag, leaves its rules in
  it. Delete them yourself, found by their description.

#### Permissions

`roles/compute.cloud-controller` doesn't cover security groups. Also bind, to
the cloud controller manager's service account:

| What | Where | Why |
|---|---|---|
| `roles/network.security-group-rule-manager` | the project of the listed groups | `network.security_group.get` and `network.security_group_rule.{get,list,create,delete}`: listing, adding and deleting rules |
| a custom role with `network.vpc.get` | the project | reading an internal load balancer's VPC, for a Service without source ranges; not needed without internal load balancers |

A binding on the project lets the service account change the rules of **every**
security group in it, not only the listed ones. The cloud controller manager
only ever adds and removes its own ingress rules in the listed groups.

### Annotations

| Annotation | Set by | Meaning |
|---|---|---|
| `load-balancer.origincloud.eu/internal` | you | `"true"`: an internal load balancer, reached from inside its VPC on an address of each zonal part's subnet. Default `"false"`: internet-facing. |
| `load-balancer.origincloud.eu/subnets` | you | The zonal parts' subnets, as comma-separated full names (`//network.origincloudapis.eu/projects/{project}/zones/{zone}/subnets/{subnet}`), at most one per zone. Default: the subnet of the boot interface of each zone's first node. |
| `load-balancer.origincloud.eu/floating-ips` | you | Existing floating IPs for an internet-facing load balancer, as comma-separated full names (`//network.origincloudapis.eu/projects/{project}/zones/{zone}/floatingIps/{floating_ip}`), exactly one in the zone of each zonal part. Each must be unassociated and held by nothing else. The provider never deletes them. |
| `load-balancer.origincloud.eu/dns-name` | the provider | The load balancer's DNS name. |

The scheme, subnets and floating IPs are read when the load balancer is
created; changing them later has no effect but the `LoadBalancerImmutable`
event.

### Tags

The provider finds what it created by its tags, never by its name. It takes
an instance for a node only by its tag too.

| Tag | On | Value |
|---|---|---|
| `ccm.origincloud.eu/cluster` | load balancers, listeners, target groups, floating IPs it created | the cluster's name, `--cluster-name` |
| `ccm.origincloud.eu/cluster` | every node's instance, set by whatever provisions the node, never by the cloud controller manager (see [Prerequisites](#prerequisites)) | the same |
| `ccm.origincloud.eu/service-uid` | the same | the Service's UID |
| `ccm.origincloud.eu/service-port` | listeners, target groups | the Service port's protocol and port, such as `TCP-443` |
| `origin:name` | the same | `<cluster>/<namespace>/<service>`, and `-<port name or number>` on a listener and a target group; at most 128 characters |
| `ccm.origincloud.eu/lb-member` | instances of the nodes the load balancers forward to | the cluster's name |

`--cluster-name` (Kubernetes' flag, `kubernetes` by default) must be a valid
tag value: 1 to 256 characters, no control characters, no leading or
trailing spaces. The cloud controller manager refuses to start otherwise.
Two clusters in one project need different names.

Every create carries a request id derived from the Service's UID, the
resource's role (such as `target-group/TCP-443`) and the request. A create
retried after its answer was lost gets the first one's result instead of a
second resource, and a create that differs gets an id of its own rather than
being refused as a conflict. When the API answers a resource that was
deleted since, as it does for a repeated request id for a day, the provider
creates it again with a new id.

### Not supported yet

These Services get no load balancer. The service controller records the
reason as a Warning event (`SyncLoadBalancerFailed`), and a load balancer the
Service already has loses its listeners, so it serves nothing it wasn't asked
to; it keeps its addresses.

- `spec.loadBalancerSourceRanges`, and the annotation
  `service.beta.kubernetes.io/load-balancer-source-ranges`, without
  `--node-security-groups` (see [Node security groups](#node-security-groups)):
  the load balancer would admit every client.
- `spec.loadBalancerIP`: name existing floating IPs with
  `load-balancer.origincloud.eu/floating-ips` instead.
- Ports of a protocol other than TCP and UDP, and ports without a NodePort
  (`allocateLoadBalancerNodePorts: false`).

TLS listeners and anything else the network load balancer doesn't offer
aren't supported either.

### Kubernetes permissions

Beside what Kubernetes' cloud controller manager needs anyway, the provider
patches Services (the `dns-name` annotation) and creates events on them, and,
with `--node-security-groups`, reads the namespace `kube-system` for the
cluster's UID. `deploy/rbac.yaml` grants them, and `hack/check_rbac.py` fails
when one is missing.

### Errors

The API's error reasons map to errors the provider tells apart, which wrap
the API's error, so the log shows both:

| API reason | Provider error |
|---|---|
| `NOT_FOUND` | `ErrNotFound`; for an instance, `cloudprovider.InstanceNotFound` |
| `UNAUTHORIZED` | `ErrUnauthenticated` |
| `FORBIDDEN` | `ErrPermissionDenied`, naming the role to bind |
| `SERVICE_UNAVAILABLE` | `ErrUnavailable` |
| anything else | the API's error as it is |

A reason the provider doesn't know falls back on the canonical status the
API sends along. Kubernetes' controllers retry every error.

## Credentials

`--credentials` picks where the Origin Cloud credential comes from:

- `metadata`, the default: the service account of the instance the cloud
  controller manager runs on, through the instance's metadata service. Give
  the instances that run it a service account bound to the built-in role
  `roles/compute.cloud-controller` on the cluster's project.
- `federated-token-file`: the workload service account that the token in
  `--federated-token-file` is exchanged for (see
  [Run outside the cluster](#run-outside-the-cluster)). The metadata service
  is never called, so `--project` is required. `--federated-token-file` with
  `metadata` is refused at start. **The token file is the
  credential**: whoever can read it, or create a token for its Kubernetes
  service account, can act as the cloud controller manager.

It reads no other credentials: no flag or environment variable takes a static
key, the token and credentials-file variables of the SDK are ignored, neither
source falls back to the other, no service account is impersonated, and
`--cloud-config` is refused unless it is empty.

The role covers the node part and the load balancer part: instances (read, and
their tags), network load balancers and their listeners, target groups,
floating IPs, subnets and network interfaces. It doesn't cover security groups
or VPCs, which `--node-security-groups` needs permissions for (see
[Permissions](#permissions)).

## Metrics

The secure port (`10258`) serves Prometheus metrics at `/metrics`: the usual
ones of Kubernetes' components, and these for the calls to the Origin Cloud
API:

| Metric | Labels | What it is |
|---|---|---|
| `origincloud_ccm_api_requests_total` | `service`, `method`, `code` | Requests to the API |
| `origincloud_ccm_api_request_duration_seconds` | `service`, `method` | Histogram of their latency, until the answer has arrived |

- `service` is the API called: `compute`, `network` or `location`.
- `method` is the RPC, such as `ListInstances` or
  `UpdateNetworkLoadBalancer`.
- `code` is `OK` or the error's reason, such as `NOT_FOUND` or
  `RESOURCE_EXHAUSTED`. A change that fails after the API accepted it shows on
  the `WaitOperation` that reports it, with the failure's reason. A request
  that got no answer is `NO_RESPONSE`, `DEADLINE_EXCEEDED` or `CANCELLED`,
  and an answer that isn't the API's, such as a proxy's, `HTTP_<status>`.

Every request counts: each page of a list, each poll of an operation
(`WaitOperation`) and each attempt the SDK retries. Requests for access
tokens aren't counted. A series appears with its first request. Both metrics
are alpha, in Kubernetes' sense: they may still change.

`/metrics` needs a bearer token of a caller that may `get` the non-resource
URL `/metrics`. Bind such a role to the service account that scrapes, here
`monitoring/prometheus`:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: metrics-reader
rules:
  - nonResourceURLs: ["/metrics"]
    verbs: ["get"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: prometheus-reads-metrics
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: metrics-reader
subjects:
  - kind: ServiceAccount
    name: prometheus
    namespace: monitoring
```

Then, from a machine that reaches the node the cloud controller manager runs
on (its certificate is self-signed, hence `-k`):

```sh
curl -sk -H "Authorization: Bearer $(kubectl -n monitoring create token prometheus)" \
  https://<node address>:10258/metrics | grep origincloud_ccm
```

The rate of requests per method over a quiet window, in PromQL:

```promql
sum by (service, method) (rate(origincloud_ccm_api_requests_total[10m]))
```

## Flags

The cloud controller manager takes Kubernetes' usual flags
(`--cloud-provider`, `--kubeconfig`, `--leader-elect`, `--controllers`, ...)
and these of its own:

| Flag | Default | Meaning |
|---|---|---|
| `--credentials` | `metadata` | Where the credential comes from: `metadata` or `federated-token-file` |
| `--federated-token-file` | `$ORIGINCLOUD_OIDC_TOKEN_FILE` | With `federated-token-file`, the file holding the token to exchange |
| `--project` | with `metadata`, the project of the instance it runs on; otherwise required | The project whose instances are the cluster's nodes |
| `--region` | `$ORIGINCLOUD_REGION` | The region whose API to call; empty, the regionless one |
| `--node-security-groups` | `$ORIGINCLOUD_NODE_SECURITY_GROUPS` | The [node security groups](#node-security-groups) to keep NodePort rules in; empty, none |
| `--node-port-range` | `$ORIGINCLOUD_NODE_PORT_RANGE`, else `30000-32767` | With `--node-security-groups`, the NodePorts they may be opened on |

With `--credentials=metadata` and no `--project`, the project is the one in the
instance's name the metadata service answers (`GET /origin/v1/instance`). The
installed `Deployment` runs on the node's network (`hostNetwork`), because the
metadata service answers only an instance's own address.

## Development

```sh
go test -race ./...
```

The tests run the provider against an in-memory fake of the API
(`internal/cloud/fake`). The fake applies a change only once its operation
is waited on, and remembers request ids as the API does.

To build and check the image locally:

```sh
docker build --build-arg VERSION=v0.0.0-dev -t cloud-provider-origincloud:dev .
hack/smoke-test-image.sh cloud-provider-origincloud:dev
```

The smoke test runs the image: it starts and lists the provider's flags,
runs as a user other than root, and a Go program in it,
`hack/tlsprobe`, makes a TLS call to the compute API
(`https://compute.origincloudapis.eu/`, or the URL given as the second
argument) with the image's trust store, as the cloud controller manager
does. The same call with the trust store hidden must fail on the
certificate, so the check can't pass by accident. It needs Docker, Go and
the network.

`hack/check_no_credentials.py` fails when rendered manifests carry a
credential: a `Secret`, an env var or `ConfigMap` key named like one, or a
Secret read through the environment or a volume. `hack/check_rbac.py` fails
when the cloud controller manager's service account lacks a permission its
controllers need. The `Manifests` workflow holds each to its test data in
`hack/testdata/`, then runs `hack/check-manifests.sh`.

## Release

A maintainer releases by pushing a version tag, `vMAJOR.MINOR.PATCH` (or
with a pre-release suffix, `-rc.1`), on a commit of `main` whose
`deploy/deployment.yaml` pins that version:

1. Change the image in `deploy/deployment.yaml` and the `ref` in this
   README's install example to the new version, and merge that.
2. Tag the merge commit and push the tag:

   ```sh
   git tag v0.1.0 && git push origin v0.1.0
   ```

The `Image` workflow then builds and checks the image on both
architectures, publishes it to `ghcr.io/origincloudhq/cloud-provider-origincloud`,
checks the published image of each platform with the smoke test, and
creates the GitHub release, with generated notes and `deploy/` rendered as
`origincloud-cloud-controller-manager.yaml`. A tag that doesn't match
`deploy/` fails before anything is pushed. A tag with a suffix makes a
pre-release.

## License

Apache License 2.0; see [LICENSE](LICENSE).
