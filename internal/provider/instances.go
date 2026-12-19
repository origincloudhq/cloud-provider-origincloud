package provider

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"

	computev1beta1 "go.origincloud.eu/sdk/compute/v1beta1"
	networkv1beta1 "go.origincloud.eu/sdk/network/v1beta1"
	v1 "k8s.io/api/core/v1"
	cloudprovider "k8s.io/cloud-provider"
)

// errForeignProject refuses a provider ID that names an instance of another
// project than the provider's. A node's kubelet writes its provider ID, so it
// never says which project the provider acts on.
var errForeignProject = errors.New("provider ID of another project")

// errNotClusterInstance refuses an instance that doesn't carry the cluster's
// tag. A node's kubelet writes its provider ID, name and addresses, so only
// the instance itself says which cluster it belongs to: its tags need the
// project's compute permissions, which a kubelet doesn't have.
var errNotClusterInstance = errors.New("instance is not the cluster's")

// errUnusableNode refuses a Node whose own fields name no single instance:
// a provider ID that doesn't parse, or addresses that match several
// instances. The kubelet writes those fields, so they are the Node's fault.
var errUnusableNode = errors.New("the node names no single instance")

// InstanceExists reports whether the node's instance exists. It is false
// only when the instance is gone: the API answers NOT_FOUND, or the
// instance is TERMINATED, which it stays for a day before it is NOT_FOUND
// and never leaves. Every other error is returned, so that a transient
// error never deletes a node.
func (p *Provider) InstanceExists(ctx context.Context, node *v1.Node) (bool, error) {
	_, _, err := p.instanceOf(ctx, node)
	if errors.Is(err, cloudprovider.InstanceNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// InstanceShutdown reports whether the node's instance is stopped or
// stopping. A stopped instance keeps its volumes and addresses and can be
// started again, so its Node stays and is marked as shut down.
func (p *Provider) InstanceShutdown(ctx context.Context, node *v1.Node) (bool, error) {
	inst, _, err := p.instanceOf(ctx, node)
	if err != nil {
		return false, err
	}
	switch inst.GetState() {
	case computev1beta1.Instance_STOPPING, computev1beta1.Instance_STOPPED:
		return true, nil
	}
	return false, nil
}

// InstanceMetadata returns what the node controller sets on the node: its
// provider ID, instance type, zone, region and addresses.
func (p *Provider) InstanceMetadata(ctx context.Context, node *v1.Node) (*cloudprovider.InstanceMetadata, error) {
	inst, name, err := p.instanceOf(ctx, node)
	if err != nil {
		return nil, err
	}
	region, err := p.zones.region(ctx, name.Zone)
	if err != nil {
		return nil, err
	}
	addresses, err := p.addresses(ctx, inst, name, node.GetName())
	if err != nil {
		return nil, err
	}
	return &cloudprovider.InstanceMetadata{
		ProviderID:    name.ProviderID(),
		InstanceType:  lastSegment(inst.GetInstanceType()),
		NodeAddresses: addresses,
		Zone:          name.Zone,
		Region:        region,
	}, nil
}

// instanceOf finds the node's instance: by its provider ID when it has
// one, else by the private IPv4 address its name carries, else by its
// InternalIP addresses. An instance that is gone is
// cloudprovider.InstanceNotFound. A provider ID of another project than the
// provider's is errForeignProject, before any call. An instance without the
// tag ccm.origincloud.eu/cluster=<cluster name> is errNotClusterInstance, and
// one that another Node holds is errInstanceClaimed; neither is
// cloudprovider.InstanceNotFound, so that the Node is never deleted for it.
func (p *Provider) instanceOf(ctx context.Context, node *v1.Node) (*computev1beta1.Instance, InstanceName, error) {
	inst, name, err := p.claimedInstance(ctx, node)
	if err != nil {
		return nil, InstanceName{}, err
	}
	if inst.GetTags()[TagCluster] != p.clusterName {
		return nil, InstanceName{}, fmt.Errorf("node %s: %w: instance %s lacks the tag %s=%s, which whatever provisions the cluster's nodes must set", node.GetName(), errNotClusterInstance, name, TagCluster, p.clusterName)
	}
	if err := p.checkClaim(node, name); err != nil {
		return nil, InstanceName{}, err
	}
	return inst, name, nil
}

// claimedInstance finds the instance the Node object claims to be. The claim
// is the kubelet's: instanceOf checks it.
func (p *Provider) claimedInstance(ctx context.Context, node *v1.Node) (*computev1beta1.Instance, InstanceName, error) {
	if node.Spec.ProviderID != "" {
		name, err := ParseProviderID(node.Spec.ProviderID)
		if err != nil {
			return nil, InstanceName{}, fmt.Errorf("node %s: %w: %w", node.GetName(), errUnusableNode, err)
		}
		if name.Project != p.project {
			return nil, InstanceName{}, fmt.Errorf("node %s: %w: it names project %s, the cluster's is %s", node.GetName(), errForeignProject, name.Project, p.project)
		}
		inst, err := p.cloud.Instances.GetInstance(ctx, &computev1beta1.GetInstanceRequest{Name: name.String()})
		if err != nil {
			err = apiError(err, "getting instance "+name.String())
			if errors.Is(err, ErrNotFound) {
				return nil, InstanceName{}, fmt.Errorf("node %s: %w: %w", node.GetName(), cloudprovider.InstanceNotFound, err)
			}
			return nil, InstanceName{}, err
		}
		if inst.GetState() == computev1beta1.Instance_TERMINATED {
			return nil, InstanceName{}, fmt.Errorf("node %s: %w: instance %s is terminated", node.GetName(), cloudprovider.InstanceNotFound, name)
		}
		return inst, name, nil
	}
	return p.findInstance(ctx, node)
}

// findInstance finds the instance of a node without a provider ID among
// the project's instances, in every zone that holds instances. It takes
// the private IPv4 address the node's name carries (`ip-a-b-c-d.internal`,
// which is the guest's hostname), else the node's InternalIP addresses. A
// terminated instance is no candidate: its address may be another's by
// now. The cluster's instances, those with its tag, are matched first, so
// that another instance with the same address, such as one in another VPC,
// is no second match.
func (p *Provider) findInstance(ctx context.Context, node *v1.Node) (*computev1beta1.Instance, InstanceName, error) {
	all, err := p.projectInstances(ctx)
	if err != nil {
		return nil, InstanceName{}, err
	}
	var cluster []*computev1beta1.Instance
	for _, inst := range all {
		if inst.GetTags()[TagCluster] == p.clusterName {
			cluster = append(cluster, inst)
		}
	}
	match := func(addrs []netip.Addr) (*computev1beta1.Instance, error) {
		found, err := matchAddresses(cluster, addrs, node.GetName())
		if err != nil || found != nil {
			return found, err
		}
		// Found among the others, instanceOf refuses it as not the cluster's.
		return matchAddresses(all, addrs, node.GetName())
	}
	if addr, ok := addressInNodeName(node.GetName()); ok {
		found, err := match([]netip.Addr{addr})
		if err != nil || found != nil {
			return foundInstance(found, err)
		}
	}
	var internal []netip.Addr
	for _, a := range node.Status.Addresses {
		if a.Type != v1.NodeInternalIP {
			continue
		}
		if addr, err := netip.ParseAddr(a.Address); err == nil {
			internal = append(internal, addr.Unmap())
		}
	}
	found, err := match(internal)
	if err != nil {
		return nil, InstanceName{}, err
	}
	if found == nil {
		return nil, InstanceName{}, fmt.Errorf("node %s: %w: no instance of project %s has the address its name or its InternalIP addresses give", node.GetName(), cloudprovider.InstanceNotFound, p.project)
	}
	return foundInstance(found, nil)
}

func foundInstance(inst *computev1beta1.Instance, err error) (*computev1beta1.Instance, InstanceName, error) {
	if err != nil {
		return nil, InstanceName{}, err
	}
	name, err := parseInstanceName(inst.GetName())
	if err != nil {
		return nil, InstanceName{}, err
	}
	return inst, name, nil
}

// projectInstances lists the project's instances that aren't terminated,
// in every zone that holds instances.
func (p *Provider) projectInstances(ctx context.Context) ([]*computev1beta1.Instance, error) {
	zones, err := p.zones.computeZones(ctx)
	if err != nil {
		return nil, err
	}
	var instances []*computev1beta1.Instance
	for _, zone := range zones {
		parent := InstanceName{Project: p.project, Zone: zone}.zoneParent()
		for inst, err := range p.cloud.Instances.AllInstances(ctx, &computev1beta1.ListInstancesRequest{Parent: parent}) {
			if err != nil {
				return nil, apiError(err, "listing the instances of "+parent)
			}
			if inst.GetState() != computev1beta1.Instance_TERMINATED {
				instances = append(instances, inst)
			}
		}
	}
	return instances, nil
}

// matchAddresses returns the one instance among candidates that has any of
// addrs on an interface, nil when none has, and an error when more than
// one has.
func matchAddresses(candidates []*computev1beta1.Instance, addrs []netip.Addr, node string) (*computev1beta1.Instance, error) {
	if len(addrs) == 0 {
		return nil, nil
	}
	var found []*computev1beta1.Instance
	for _, inst := range candidates {
		if slices.ContainsFunc(addrs, func(a netip.Addr) bool { return hasAddress(inst, a) }) {
			found = append(found, inst)
		}
	}
	switch len(found) {
	case 0:
		return nil, nil
	case 1:
		return found[0], nil
	}
	names := make([]string, len(found))
	for i, inst := range found {
		names[i] = inst.GetName()
	}
	return nil, fmt.Errorf("node %s: %w: its addresses %v match more than one instance: %s; set its provider ID", node, errUnusableNode, addrs, strings.Join(names, ", "))
}

func hasAddress(inst *computev1beta1.Instance, addr netip.Addr) bool {
	for _, ia := range inst.GetInterfaceAddresses() {
		for _, s := range []string{ia.GetIpv4Address(), ia.GetIpv6Address()} {
			if a, err := netip.ParseAddr(s); err == nil && a.Unmap() == addr {
				return true
			}
		}
	}
	return false
}

// nodeNameAddress matches the guest's hostname, `ip-a-b-c-d.internal`:
// its boot interface's private IPv4 address with dots as dashes. The
// domain is optional, as a cluster may name its nodes by the short name.
var nodeNameAddress = regexp.MustCompile(`^ip-([0-9]{1,3})-([0-9]{1,3})-([0-9]{1,3})-([0-9]{1,3})(\..+)?$`)

// addressInNodeName returns the private IPv4 address a node's name
// carries, if it does.
func addressInNodeName(node string) (netip.Addr, bool) {
	m := nodeNameAddress.FindStringSubmatch(node)
	if m == nil {
		return netip.Addr{}, false
	}
	addr, err := netip.ParseAddr(m[1] + "." + m[2] + "." + m[3] + "." + m[4])
	if err != nil {
		return netip.Addr{}, false
	}
	return addr, true
}

// addresses returns the node's addresses: an InternalIP for each
// interface's private IPv4 address and, if it has one, its IPv6 address,
// boot interface first; then an ExternalIP for the floating IP associated
// with each interface, in the same order; then the node's name as its
// Hostname.
func (p *Provider) addresses(ctx context.Context, inst *computev1beta1.Instance, name InstanceName, nodeName string) ([]v1.NodeAddress, error) {
	var addresses []v1.NodeAddress
	for _, ia := range inst.GetInterfaceAddresses() {
		if a := ia.GetIpv4Address(); a != "" {
			addresses = append(addresses, v1.NodeAddress{Type: v1.NodeInternalIP, Address: a})
		}
		if a := ia.GetIpv6Address(); a != "" {
			addresses = append(addresses, v1.NodeAddress{Type: v1.NodeInternalIP, Address: a})
		}
	}
	if len(inst.GetInterfaceAddresses()) > 0 {
		public, err := p.floatingIPs(ctx, name)
		if err != nil {
			return nil, err
		}
		for _, ia := range inst.GetInterfaceAddresses() {
			if a, ok := public[ia.GetNetworkInterface()]; ok {
				addresses = append(addresses, v1.NodeAddress{Type: v1.NodeExternalIP, Address: a})
			}
		}
	}
	if nodeName != "" {
		addresses = append(addresses, v1.NodeAddress{Type: v1.NodeHostName, Address: nodeName})
	}
	return addresses, nil
}

// floatingIPs returns the public address of each floating IP in the
// instance's project and zone that is associated with an interface, by the
// interface's full name. A floating IP reaches an interface in its own
// project and zone only.
func (p *Provider) floatingIPs(ctx context.Context, name InstanceName) (map[string]string, error) {
	parent := name.zoneParent()
	public := map[string]string{}
	for ip, err := range p.cloud.FloatingIPs.AllFloatingIps(ctx, &networkv1beta1.ListFloatingIpsRequest{Parent: parent}) {
		if err != nil {
			return nil, apiError(err, "listing the floating IPs of "+parent)
		}
		if ip.GetNetworkInterface() != "" && ip.GetAddress() != "" {
			public[ip.GetNetworkInterface()] = ip.GetAddress()
		}
	}
	return public, nil
}
