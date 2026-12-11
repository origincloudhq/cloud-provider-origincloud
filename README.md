# Origin Cloud provider for Kubernetes

The cloud controller manager for Kubernetes clusters whose nodes are Origin
Cloud instances. It implements Kubernetes'
[cloud provider interface](https://github.com/kubernetes/cloud-provider) as
the provider `origincloud`: every node learns its provider ID, addresses,
instance type, zone and region from the platform, the `Node` of a deleted
instance is deleted, and the `Node` of a stopped instance is marked as shut
down.

The cloud controller manager calls Origin Cloud's public REST API through
[`go.origincloud.eu/sdk`](https://github.com/origincloudhq/sdk-go). It is
built on the Kubernetes 1.37 libraries (`k8s.io/cloud-provider` and the
other `k8s.io/*` modules at `v0.37.4`).

## Status

| Part | State |
|---|---|
| Nodes (`InstancesV2`): provider ID, addresses, instance type, zone, region | Done |
| Node lifecycle: deleted instances, stopped instances | Done |
| Load balancers (`Service type=LoadBalancer`) | Planned |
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
built-in role `roles/compute.cloud-controller` on the cluster's project.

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
(`internal/cloud/fake`).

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
