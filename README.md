# Origin Cloud provider for Kubernetes

The cloud controller manager for Kubernetes clusters whose nodes are Origin
Cloud instances. It implements Kubernetes'
[cloud provider interface](https://github.com/kubernetes/cloud-provider) as
the provider `origincloud`: every node learns its provider ID, addresses,
instance type, zone and region from the platform, the `Node` of a deleted
instance is deleted, the `Node` of a stopped instance is marked as shut
down, and a `Service` of type `LoadBalancer` gets an Origin Cloud network
load balancer.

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
| `loadBalancerSourceRanges`, node security groups kept in sync | Planned |
| Container image release, install manifests | Planned |
| Routes, zones, clusters | Not offered |

Routes are not offered: pod networking is an overlay CNI's. `Zones` and
`Clusters` are not offered either; `InstancesV2` answers each node's zone
and region.

## How it works

Run the cluster's kubelets with `--cloud-provider=external`, and the cloud
controller manager with `--cloud-provider=origincloud`. Kubernetes' node
controllers then ask the provider about each node.

- **Provider ID**: `origincloud://` followed by the instance's resource name,
  `origincloud://projects/{project}/zones/{zone}/instances/{instance}`. A
  provider ID is parsed strictly: any other form is an error, and nothing is
  completed from parts.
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
  instance.
- **Health checks**:

  | Service | Health check |
  |---|---|
  | `externalTrafficPolicy: Local` | HTTP `GET /healthz` on the Service's `healthCheckNodePort` |
  | `externalTrafficPolicy: Cluster`, TCP port | TCP on the NodePort |
  | `externalTrafficPolicy: Cluster`, UDP port | HTTP `GET /healthz` on port 10256, kube-proxy's health endpoint |

- **Status**: `status.loadBalancer.ingress` lists an `ip` per zonal part, its
  address, by zone, once the load balancer serves. While it is
  `PROVISIONING`, the provider asks the service controller to look again in
  15 seconds. The load balancer's DNS name, which answers with the address
  of every zone that has a healthy target, goes in the Service's annotation
  `load-balancer.origincloud.eu/dns-name`.
- **Clients' addresses**: the load balancer rewrites only the destination, so
  the nodes see the client's address. The nodes' security groups must admit
  the clients on the NodePorts; the provider doesn't change security groups.
- **Deletion**: deleting the Service, or changing its type, deletes the
  listeners, then the target groups, then the load balancer, then the
  floating IPs the provider created, each found by its tags. A step that
  finds its resource gone is done, so a deletion that was cut short picks up
  where it stopped. Floating IPs named with the annotation
  `load-balancer.origincloud.eu/floating-ips` stay.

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

The provider finds what it created by its tags, never by its name.

| Tag | On | Value |
|---|---|---|
| `ccm.origincloud.eu/cluster` | load balancers, listeners, target groups, floating IPs it created | the cluster's name, `--cluster-name` |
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
  `service.beta.kubernetes.io/load-balancer-source-ranges`: the load balancer
  would admit every client.
- `spec.loadBalancerIP`: name existing floating IPs with
  `load-balancer.origincloud.eu/floating-ips` instead.
- Ports of a protocol other than TCP and UDP, and ports without a NodePort
  (`allocateLoadBalancerNodePorts: false`).

TLS listeners and anything else the network load balancer doesn't offer
aren't supported either.

### Kubernetes permissions

Beside what Kubernetes' cloud controller manager needs anyway, the provider
patches Services (the `dns-name` annotation) and creates events on them.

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

The cloud controller manager authenticates as the service account of the
instance it runs on, through the instance's metadata service. It reads no
other credentials: no flag, file or environment variable takes a static
key, the token and credentials-file variables of the SDK are ignored, no
service account is impersonated, and `--cloud-config` is refused unless
it is empty. Give the instances that run it a service account bound to the
built-in role `roles/compute.cloud-controller` on the cluster's project. It
covers the node part and the load balancer part: instances (read, and their
tags), network load balancers and their listeners, target groups, floating
IPs, subnets and network interfaces.

## Flags

The cloud controller manager takes Kubernetes' usual flags
(`--cloud-provider`, `--kubeconfig`, `--leader-elect`, `--controllers`, ...)
and these of its own:

| Flag | Default | Meaning |
|---|---|---|
| `--project` | the project of the instance it runs on | The project whose instances are the cluster's nodes |
| `--region` | `$ORIGINCLOUD_REGION` | The region whose API to call; empty, the regionless one |

Without `--project`, the project is the one in the instance's name the
metadata service answers (`GET /origin/v1/instance`). It runs on the node's
network (`hostNetwork`), because the metadata service answers only an
instance's own address.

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

`hack/check_no_credentials.py` fails when rendered manifests carry a
credential: a `Secret`, an env var or `ConfigMap` key named like one, or a
Secret read through the environment or a volume. CI holds it to
`hack/testdata/credentials.yaml`; the install manifests will be checked with
it once they exist.

## License

Apache License 2.0; see [LICENSE](LICENSE).
