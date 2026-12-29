package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/origincloudhq/cloud-provider-origincloud/internal/cloud"
	computev1beta1 "go.origincloud.eu/sdk/compute/v1beta1"
	networkv1beta1 "go.origincloud.eu/sdk/network/v1beta1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	cloudprovider "k8s.io/cloud-provider"
	"k8s.io/cloud-provider/api"
	"k8s.io/klog/v2"
)

// provisioningRetry is how soon EnsureLoadBalancer looks again at a load
// balancer that doesn't serve yet.
const provisioningRetry = 15 * time.Second

// GetLoadBalancerName returns the name the console shows for the Service's
// load balancer, `<cluster>/<namespace>/<name>`. The provider never finds
// a load balancer by it: it finds it by its tags.
func (p *Provider) GetLoadBalancerName(_ context.Context, clusterName string, svc *v1.Service) string {
	return truncate(clusterName+"/"+svc.Namespace+"/"+svc.Name, maxNameTag)
}

// GetLoadBalancer returns the status of the Service's load balancer, if it
// has one. Node rules without a load balancer, such as of one that could not
// be created, count as one: the service controller calls
// EnsureLoadBalancerDeleted only for a load balancer that exists.
func (p *Provider) GetLoadBalancer(ctx context.Context, clusterName string, svc *v1.Service) (*v1.LoadBalancerStatus, bool, error) {
	if err := ValidClusterName(clusterName); err != nil {
		return nil, false, err
	}
	lb, err := p.findLoadBalancer(ctx, clusterName, string(svc.UID))
	if err != nil {
		return nil, false, err
	}
	if lb == nil {
		left, err := p.hasNodeRules(ctx, clusterName, svc)
		if err != nil || !left {
			return nil, false, err
		}
		return &v1.LoadBalancerStatus{}, true, nil
	}
	return lbStatus(lb), true, nil
}

// EnsureLoadBalancer creates or updates the Service's network load
// balancer: the lb-member tag on the nodes' instances, the load balancer
// with its zonal parts, and a target group and a listener per Service
// port; and the node rules that admit the Service's clients. It returns the
// load balancer's status once it serves.
func (p *Provider) EnsureLoadBalancer(ctx context.Context, clusterName string, svc *v1.Service, nodes []*v1.Node) (*v1.LoadBalancerStatus, error) {
	if err := ValidClusterName(clusterName); err != nil {
		return nil, err
	}
	spec, err := parseService(clusterName, svc, p.openPorts())
	if refused := (*refusedError)(nil); errors.As(err, &refused) {
		return nil, p.refuse(ctx, clusterName, svc, refused)
	}
	if err != nil {
		return nil, err
	}
	// The rules go first, so that narrowed source ranges apply even while
	// the load balancer fails; and their failure doesn't keep it from being
	// brought up.
	rulesErr := p.syncNodeRules(ctx, clusterName, svc, spec, nodes)
	status, err := p.ensureLoadBalancer(ctx, clusterName, svc, spec, nodes)
	if rulesErr == nil {
		return status, err
	}
	// The service controller records no event for a RetryError, which would
	// hide the rules' failure.
	if retry := (*api.RetryError)(nil); err == nil || errors.As(err, &retry) {
		return nil, rulesErr
	}
	return nil, errors.Join(err, rulesErr)
}

// ensureLoadBalancer is EnsureLoadBalancer without the node rules.
func (p *Provider) ensureLoadBalancer(ctx context.Context, clusterName string, svc *v1.Service, spec *lbSpec, nodes []*v1.Node) (*v1.LoadBalancerStatus, error) {
	members, err := p.members(ctx, nodes)
	if err != nil {
		return nil, err
	}
	if err := p.syncMembers(ctx, clusterName, members); err != nil {
		return nil, err
	}
	lb, err := p.findLoadBalancer(ctx, clusterName, spec.uid)
	if err != nil {
		return nil, err
	}
	if lb == nil {
		if lb, err = p.createLoadBalancer(ctx, spec, members); err != nil {
			return nil, err
		}
	} else {
		p.warnImmutable(svc, spec, lb)
	}
	p.warnZonesWithoutPart(svc, lb, members)
	if err := p.ensurePorts(ctx, spec, lb); err != nil {
		return nil, err
	}
	if lb.GetState() == networkv1beta1.NetworkLoadBalancer_PROVISIONING {
		return nil, api.NewRetryError("network load balancer "+lb.GetName()+" is provisioning and serves nothing yet", provisioningRetry)
	}
	if err := p.annotateDNSName(ctx, svc, lb); err != nil {
		return nil, err
	}
	return lbStatus(lb), nil
}

// UpdateLoadBalancer brings the lb-member tag in line with nodes, and
// warns about nodes in zones where the Service's load balancer has no
// zonal part. The target groups select the tag, so nothing else changes.
func (p *Provider) UpdateLoadBalancer(ctx context.Context, clusterName string, svc *v1.Service, nodes []*v1.Node) error {
	if err := ValidClusterName(clusterName); err != nil {
		return err
	}
	members, err := p.members(ctx, nodes)
	if err != nil {
		return err
	}
	if err := p.syncMembers(ctx, clusterName, members); err != nil {
		return err
	}
	lb, err := p.findLoadBalancer(ctx, clusterName, string(svc.UID))
	if err != nil {
		return err
	}
	if lb != nil {
		p.warnZonesWithoutPart(svc, lb, members)
	}
	return nil
}

// EnsureLoadBalancerDeleted deletes everything the provider created for
// the Service: its node rules, and then, in this order, the listeners, the
// target groups, the load balancer, and the floating IPs it created;
// floating IPs the Service named stay. Each step finds its resources by their tags, waits on every
// operation, and takes NOT_FOUND as done, so that it picks up where an
// earlier attempt stopped. When none of the cluster's load balancers is
// left, it removes the lb-member tag from the instances. Node rules that
// can't be deleted don't keep the rest.
func (p *Provider) EnsureLoadBalancerDeleted(ctx context.Context, clusterName string, svc *v1.Service) error {
	if err := ValidClusterName(clusterName); err != nil {
		return err
	}
	rulesErr := p.syncNodeRules(ctx, clusterName, svc, nil, nil)
	return errors.Join(rulesErr, p.deleteLoadBalancer(ctx, clusterName, svc))
}

// deleteLoadBalancer is EnsureLoadBalancerDeleted without the node rules.
func (p *Provider) deleteLoadBalancer(ctx context.Context, clusterName string, svc *v1.Service) error {
	uid := string(svc.UID)
	lbs, err := p.findLoadBalancers(ctx, clusterName, uid)
	if err != nil {
		return err
	}
	for _, lb := range lbs {
		if err := p.deleteListeners(ctx, lb); err != nil {
			return err
		}
	}
	regions, err := p.zones.computeRegions(ctx)
	if err != nil {
		return err
	}
	for _, region := range regions {
		parent := p.regionParent(region)
		for tg, err := range p.cloud.TargetGroups.AllTargetGroups(ctx, &networkv1beta1.ListTargetGroupsRequest{Parent: parent}) {
			if err != nil {
				return apiError(err, "listing the target groups of "+parent)
			}
			if owned(tg.GetTags(), clusterName, uid) {
				if err := p.deleteTargetGroup(ctx, tg); err != nil {
					return err
				}
			}
		}
	}
	for _, lb := range lbs {
		op, err := p.cloud.LoadBalancers.DeleteNetworkLoadBalancer(ctx, &networkv1beta1.DeleteNetworkLoadBalancerRequest{Name: lb.GetName()})
		if err := waitDeleted(ctx, "deleting network load balancer "+lb.GetName(), op, err); err != nil {
			return err
		}
		klog.InfoS("Deleted network load balancer", "service", klog.KObj(svc), "loadBalancer", lb.GetName())
	}
	zones, err := p.zones.computeZones(ctx)
	if err != nil {
		return err
	}
	for _, zone := range zones {
		parent := InstanceName{Project: p.project, Zone: zone}.zoneParent()
		for ip, err := range p.cloud.FloatingIPs.AllFloatingIps(ctx, &networkv1beta1.ListFloatingIpsRequest{Parent: parent}) {
			if err != nil {
				return apiError(err, "listing the floating IPs of "+parent)
			}
			if !owned(ip.GetTags(), clusterName, uid) {
				continue
			}
			op, err := p.cloud.FloatingIPs.DeleteFloatingIp(ctx, &networkv1beta1.DeleteFloatingIpRequest{Name: ip.GetName()})
			if err := waitDeleted(ctx, "deleting floating IP "+ip.GetName(), op, err); err != nil {
				return err
			}
			klog.InfoS("Deleted floating IP", "service", klog.KObj(svc), "floatingIP", ip.GetName())
		}
	}
	left, err := p.clusterHasLoadBalancers(ctx, clusterName)
	if err != nil || left {
		return err
	}
	return p.syncMembers(ctx, clusterName, nil)
}

// refuse takes away the listeners of a Service the provider doesn't
// serve, if it has a load balancer, so that it serves nothing it wasn't
// asked to, and its node rules; the load balancer and its addresses stay. It
// returns the refusal, which the service controller records as a Warning event.
func (p *Provider) refuse(ctx context.Context, clusterName string, svc *v1.Service, refused *refusedError) error {
	lb, err := p.findLoadBalancer(ctx, clusterName, string(svc.UID))
	if err == nil && lb != nil {
		err = p.deleteListeners(ctx, lb)
	}
	if err := errors.Join(err, p.syncNodeRules(ctx, clusterName, svc, nil, nil)); err != nil {
		return errors.Join(refused, err)
	}
	return refused
}

// member is a node the load balancers forward to, and its instance.
type member struct {
	node string
	inst *computev1beta1.Instance
	name InstanceName
}

// members returns the instances of nodes, by node name, without the nodes
// labeled node.kubernetes.io/exclude-from-external-load-balancers, those
// whose instance is gone and those instanceOf refuses: one such node must not
// stop every Service. Of several nodes found on one instance, the one created
// first is the member. When no node is left and some were left out for an
// instance without the cluster's tag, it is an error, and the load balancers
// keep the members they have: the tag is likely missing from every instance,
// as on a cluster that hasn't tagged them yet.
func (p *Provider) members(ctx context.Context, nodes []*v1.Node) ([]member, error) {
	var members []member
	var untagged []string
	taken := map[string]string{}
	for _, node := range slices.SortedFunc(slices.Values(nodes), byAge) {
		if _, excluded := node.Labels[v1.LabelNodeExcludeBalancers]; excluded {
			continue
		}
		inst, name, err := p.instanceOf(ctx, node)
		if errors.Is(err, cloudprovider.InstanceNotFound) {
			klog.InfoS("Leaving out a node whose instance is gone", "node", node.GetName(), "err", err)
			continue
		}
		if errors.Is(err, errNotClusterInstance) {
			untagged = append(untagged, node.GetName())
		}
		if errors.Is(err, errForeignProject) || errors.Is(err, errNotClusterInstance) || errors.Is(err, errInstanceClaimed) || errors.Is(err, errUnusableNode) {
			klog.ErrorS(err, "Leaving out a node", "node", node.GetName())
			continue
		}
		if err != nil {
			return nil, err
		}
		// Two nodes without a provider ID can be found on one instance.
		if holder, ok := taken[inst.GetName()]; ok {
			klog.ErrorS(errInstanceClaimed, "Leaving out a node", "node", node.GetName(), "holder", holder, "instance", inst.GetName())
			continue
		}
		taken[inst.GetName()] = node.GetName()
		members = append(members, member{node: node.GetName(), inst: inst, name: name})
	}
	if len(members) == 0 && len(untagged) > 0 {
		return nil, fmt.Errorf("%w: no node's instance carries the tag %s=%s (nodes %s): tag the cluster's instances; the load balancers keep their members until then", errNotClusterInstance, TagCluster, p.clusterName, strings.Join(untagged, ", "))
	}
	slices.SortFunc(members, func(a, b member) int { return strings.Compare(a.node, b.node) })
	return members, nil
}

// syncMembers puts the tag lb-member=<cluster> on the instance of every
// member, and takes it off every other instance of the project that
// carries it.
func (p *Provider) syncMembers(ctx context.Context, clusterName string, members []member) error {
	want := map[string]bool{}
	for _, m := range members {
		want[m.inst.GetName()] = true
		if m.inst.GetTags()[TagLBMember] != clusterName {
			if err := p.setMemberTag(ctx, m.inst, clusterName, true); err != nil {
				return err
			}
		}
	}
	instances, err := p.projectInstances(ctx)
	if err != nil {
		return err
	}
	for _, inst := range instances {
		if inst.GetTags()[TagLBMember] == clusterName && !want[inst.GetName()] {
			if err := p.setMemberTag(ctx, inst, clusterName, false); err != nil {
				return err
			}
		}
	}
	return nil
}

// memberTagBackoff bounds the attempts to write an instance's member tag
// while the instance changes between the read and the write.
var memberTagBackoff = wait.Backoff{Duration: 100 * time.Millisecond, Factor: 2, Jitter: 0.1, Steps: 5}

// setMemberTag puts the member tag on inst, or takes it off. An update
// replaces all of the instance's tags, so it carries the etag of the read
// the tags come from: the API refuses it with CONFLICT when the instance has
// changed since, and another writer's change is never undone. Then the
// instance is read again, and the change applied to what it holds now.
func (p *Provider) setMemberTag(ctx context.Context, inst *computev1beta1.Instance, clusterName string, on bool) error {
	backoff := memberTagBackoff
	for {
		err := p.writeMemberTag(ctx, inst, clusterName, on)
		if !isConflict(err) || backoff.Steps <= 1 {
			return err
		}
		klog.V(2).InfoS("The instance changed since it was read, reading it again", "instance", inst.GetName(), "err", err)
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), err)
		case <-time.After(backoff.Step()):
		}
		inst, err = p.rereadMember(ctx, inst.GetName(), clusterName, on)
		if err != nil || inst == nil {
			return err
		}
	}
}

// rereadMember reads the instance of name again before another attempt to
// write its member tag. It returns nil when nothing is left to write: the
// instance is gone or terminated, or its member tag is as wanted already. An
// instance that no longer carries the cluster's tag is not made a member.
func (p *Provider) rereadMember(ctx context.Context, name, clusterName string, on bool) (*computev1beta1.Instance, error) {
	inst, err := p.cloud.Instances.GetInstance(ctx, &computev1beta1.GetInstanceRequest{Name: name})
	if err != nil {
		err = apiError(err, "getting instance "+name)
		if errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if inst.GetState() == computev1beta1.Instance_TERMINATED || (inst.GetTags()[TagLBMember] == clusterName) == on {
		return nil, nil
	}
	if on && inst.GetTags()[TagCluster] != p.clusterName {
		return nil, fmt.Errorf("%w: instance %s lost the tag %s=%s", errNotClusterInstance, name, TagCluster, p.clusterName)
	}
	return inst, nil
}

// writeMemberTag makes one attempt to write inst's tags with the member tag
// on or off, on condition that the instance is still as inst has it.
func (p *Provider) writeMemberTag(ctx context.Context, inst *computev1beta1.Instance, clusterName string, on bool) error {
	tags := maps.Clone(inst.GetTags())
	if tags == nil {
		tags = map[string]string{}
	}
	what := "taking the tag " + TagLBMember + " off instance " + inst.GetName()
	if on {
		tags[TagLBMember] = clusterName
		what = "tagging instance " + inst.GetName() + " " + TagLBMember + "=" + clusterName
	} else {
		delete(tags, TagLBMember)
	}
	op, err := p.cloud.Instances.UpdateInstance(ctx, &computev1beta1.UpdateInstanceRequest{
		Instance:   &computev1beta1.Instance{Name: inst.GetName(), Tags: tags, Etag: inst.GetEtag()},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"tags"}},
	})
	if err == nil {
		_, err = op.Wait(ctx)
	}
	if err != nil {
		return apiError(err, what)
	}
	klog.InfoS("Changed the load balancer member tag", "instance", inst.GetName(), "member", on)
	return nil
}

func (p *Provider) regionParent(region string) string {
	return "projects/" + p.project + "/regions/" + region
}

// findLoadBalancers returns the load balancers tagged for the Service, in
// every region that holds instances.
func (p *Provider) findLoadBalancers(ctx context.Context, clusterName, uid string) ([]*networkv1beta1.NetworkLoadBalancer, error) {
	return p.listLoadBalancers(ctx, func(tags map[string]string) bool { return owned(tags, clusterName, uid) })
}

// clusterHasLoadBalancers reports whether any load balancer of the cluster
// is left.
func (p *Provider) clusterHasLoadBalancers(ctx context.Context, clusterName string) (bool, error) {
	lbs, err := p.listLoadBalancers(ctx, func(tags map[string]string) bool { return tags[TagCluster] == clusterName })
	return len(lbs) > 0, err
}

func (p *Provider) listLoadBalancers(ctx context.Context, match func(map[string]string) bool) ([]*networkv1beta1.NetworkLoadBalancer, error) {
	regions, err := p.zones.computeRegions(ctx)
	if err != nil {
		return nil, err
	}
	var found []*networkv1beta1.NetworkLoadBalancer
	for _, region := range regions {
		parent := p.regionParent(region)
		for lb, err := range p.cloud.LoadBalancers.AllNetworkLoadBalancers(ctx, &networkv1beta1.ListNetworkLoadBalancersRequest{Parent: parent}) {
			if err != nil {
				return nil, apiError(err, "listing the network load balancers of "+parent)
			}
			if match(lb.GetTags()) {
				found = append(found, lb)
			}
		}
	}
	return found, nil
}

// findLoadBalancer returns the Service's load balancer, or nil.
func (p *Provider) findLoadBalancer(ctx context.Context, clusterName, uid string) (*networkv1beta1.NetworkLoadBalancer, error) {
	lbs, err := p.findLoadBalancers(ctx, clusterName, uid)
	switch {
	case err != nil:
		return nil, err
	case len(lbs) == 0:
		return nil, nil
	case len(lbs) > 1:
		names := make([]string, len(lbs))
		for i, lb := range lbs {
			names[i] = lb.GetName()
		}
		return nil, fmt.Errorf("more than one network load balancer is tagged for Service UID %s: %s; delete all but one", uid, strings.Join(names, ", "))
	}
	return lbs[0], nil
}

// createLoadBalancer creates the Service's load balancer: a zonal part per
// subnet the Service names, else per zone that has a member, in the subnet
// of the boot interface of its first member by node name; on a floating IP
// the Service names or the provider creates, if it is internet-facing.
func (p *Provider) createLoadBalancer(ctx context.Context, spec *lbSpec, members []member) (*networkv1beta1.NetworkLoadBalancer, error) {
	subnets := map[string]string{}
	if spec.subnets != nil {
		for _, s := range spec.subnets {
			subnets[zoneOf(s)] = s
		}
	} else {
		if len(members) == 0 {
			return nil, fmt.Errorf("the Service %s has no node to place its load balancer's zonal parts by; name their subnets with the annotation %s", spec.display, AnnotationSubnets)
		}
		for _, m := range members {
			if _, ok := subnets[m.name.Zone]; ok {
				continue
			}
			subnet, err := p.bootSubnet(ctx, m.inst)
			if err != nil {
				return nil, err
			}
			subnets[m.name.Zone] = subnet
		}
	}
	zones := slices.Sorted(maps.Keys(subnets))
	region := ""
	for _, zone := range zones {
		r, err := p.zones.region(ctx, zone)
		if err != nil {
			return nil, err
		}
		if region != "" && r != region {
			return nil, fmt.Errorf("the load balancer of Service %s would have zonal parts in regions %s and %s; a network load balancer is in one region", spec.display, region, r)
		}
		region = r
	}
	if spec.floatingIPs != nil {
		for zone, ip := range spec.floatingIPs {
			if _, ok := subnets[zone]; !ok {
				return nil, fmt.Errorf("annotation %s: floating IP %s is in zone %s, where the load balancer has no zonal part", AnnotationFloatingIPs, ip, zone)
			}
		}
	}
	want := &networkv1beta1.NetworkLoadBalancer{Scheme: spec.scheme, Tags: spec.tags(spec.display)}
	for _, zone := range zones {
		part := &networkv1beta1.ZonalPart{Subnet: subnets[zone]}
		if spec.scheme == networkv1beta1.NetworkLoadBalancer_INTERNET_FACING {
			if spec.floatingIPs != nil {
				ip, ok := spec.floatingIPs[zone]
				if !ok {
					return nil, fmt.Errorf("annotation %s names no floating IP in zone %s, where the load balancer has a zonal part", AnnotationFloatingIPs, zone)
				}
				part.FloatingIp = ip
			} else {
				ip, err := p.ensureFloatingIP(ctx, spec, zone)
				if err != nil {
					return nil, err
				}
				part.FloatingIp = ip
			}
		}
		want.ZonalParts = append(want.ZonalParts, part)
	}
	req := &networkv1beta1.CreateNetworkLoadBalancerRequest{Parent: p.regionParent(region), NetworkLoadBalancer: want}
	lb, err := createOnce(ctx, spec.uid, "load-balancer", req, func(id string) { req.RequestId = id },
		func() (cloud.Operation[*networkv1beta1.NetworkLoadBalancer], error) {
			return p.cloud.LoadBalancers.CreateNetworkLoadBalancer(ctx, req)
		},
		func(name string) error {
			_, err := p.cloud.LoadBalancers.GetNetworkLoadBalancer(ctx, &networkv1beta1.GetNetworkLoadBalancerRequest{Name: name})
			return apiError(err, "getting network load balancer "+name)
		},
		"creating the network load balancer of Service "+spec.display)
	if err != nil {
		return nil, err
	}
	klog.InfoS("Created network load balancer", "service", spec.display, "loadBalancer", lb.GetName(), "zones", zones)
	return lb, nil
}

// bootSubnet returns the full name of the subnet of inst's boot
// interface.
func (p *Provider) bootSubnet(ctx context.Context, inst *computev1beta1.Instance) (string, error) {
	if len(inst.GetNetworkInterfaces()) == 0 {
		return "", fmt.Errorf("instance %s has no network interface", inst.GetName())
	}
	name := inst.GetNetworkInterfaces()[0]
	nic, err := p.cloud.NetworkInterfaces.GetNetworkInterface(ctx, &networkv1beta1.GetNetworkInterfaceRequest{Name: name})
	if err != nil {
		return "", apiError(err, "getting network interface "+name)
	}
	if nic.GetSubnet() == "" {
		return "", fmt.Errorf("network interface %s has no subnet", name)
	}
	return fullNetworkName(nic.GetSubnet()), nil
}

func fullNetworkName(name string) string {
	if strings.HasPrefix(name, "//") {
		return name
	}
	return networkHost + name
}

// ensureFloatingIP returns the full name of the floating IP the provider
// created for the Service's zonal part in zone, and creates it first if
// there is none.
func (p *Provider) ensureFloatingIP(ctx context.Context, spec *lbSpec, zone string) (string, error) {
	parent := InstanceName{Project: p.project, Zone: zone}.zoneParent()
	for ip, err := range p.cloud.FloatingIPs.AllFloatingIps(ctx, &networkv1beta1.ListFloatingIpsRequest{Parent: parent}) {
		if err != nil {
			return "", apiError(err, "listing the floating IPs of "+parent)
		}
		if spec.owns(ip.GetTags()) {
			return fullNetworkName(ip.GetName()), nil
		}
	}
	req := &networkv1beta1.CreateFloatingIpRequest{Parent: parent, FloatingIp: &networkv1beta1.FloatingIp{Tags: spec.tags(spec.display)}}
	ip, err := createOnce(ctx, spec.uid, "floating-ip/"+zone, req, func(id string) { req.RequestId = id },
		func() (cloud.Operation[*networkv1beta1.FloatingIp], error) {
			return p.cloud.FloatingIPs.CreateFloatingIp(ctx, req)
		},
		func(name string) error {
			_, err := p.cloud.FloatingIPs.GetFloatingIp(ctx, &networkv1beta1.GetFloatingIpRequest{Name: name})
			return apiError(err, "getting floating IP "+name)
		},
		"creating a floating IP in "+parent+" for Service "+spec.display)
	if err != nil {
		return "", err
	}
	klog.InfoS("Created floating IP", "service", spec.display, "floatingIP", ip.GetName())
	return fullNetworkName(ip.GetName()), nil
}

// ensurePorts brings the load balancer's target groups and listeners in
// line with the Service's ports. It creates and updates the target groups
// first, then deletes the listeners no port asks for, then creates and
// updates the others, and deletes the target groups no port asks for
// last, when no listener forwards to them any more.
func (p *Provider) ensurePorts(ctx context.Context, spec *lbSpec, lb *networkv1beta1.NetworkLoadBalancer) error {
	parent := "projects/" + p.project + "/regions/" + regionOf(lb.GetName())
	wanted := map[string]portSpec{}
	for _, port := range spec.ports {
		wanted[port.key] = port
	}

	groups := map[string]*networkv1beta1.TargetGroup{}
	var obsolete []*networkv1beta1.TargetGroup
	for tg, err := range p.cloud.TargetGroups.AllTargetGroups(ctx, &networkv1beta1.ListTargetGroupsRequest{Parent: parent}) {
		if err != nil {
			return apiError(err, "listing the target groups of "+parent)
		}
		if !spec.owns(tg.GetTags()) {
			continue
		}
		key := tg.GetTags()[TagServicePort]
		if _, ok := wanted[key]; ok && groups[key] == nil {
			groups[key] = tg
		} else {
			obsolete = append(obsolete, tg)
		}
	}
	for _, port := range spec.ports {
		tg, err := p.ensureTargetGroup(ctx, spec, port, lb, parent, groups[port.key])
		if err != nil {
			return err
		}
		groups[port.key] = tg
	}

	kept := map[string]*networkv1beta1.Listener{}
	for ln, err := range p.cloud.Listeners.AllListeners(ctx, &networkv1beta1.ListListenersRequest{Parent: lb.GetName()}) {
		if err != nil {
			return apiError(err, "listing the listeners of "+lb.GetName())
		}
		key := ln.GetProtocol().String() + "-" + fmt.Sprint(ln.GetPort())
		if _, ok := wanted[key]; ok && kept[key] == nil {
			kept[key] = ln
			continue
		}
		if err := p.deleteListener(ctx, ln); err != nil {
			return err
		}
	}
	for _, port := range spec.ports {
		if err := p.ensureListener(ctx, spec, port, lb, groups[port.key], kept[port.key]); err != nil {
			return err
		}
	}

	for _, tg := range obsolete {
		if err := p.deleteTargetGroup(ctx, tg); err != nil {
			return err
		}
	}
	return nil
}

// ensureTargetGroup creates the target group of port, or updates have, the
// one there is, in place: its port, health check, target selector and
// tags change; its protocol and VPC don't, and a protocol of its own makes
// another port's key.
func (p *Provider) ensureTargetGroup(ctx context.Context, spec *lbSpec, port portSpec, lb *networkv1beta1.NetworkLoadBalancer, parent string, have *networkv1beta1.TargetGroup) (*networkv1beta1.TargetGroup, error) {
	tags := spec.tags(spec.display + "-" + port.label)
	tags[TagServicePort] = port.key
	want := &networkv1beta1.TargetGroup{
		Vpc:            lb.GetVpc(),
		Protocol:       port.targetGroupProtocol(),
		Port:           port.nodePort,
		HealthCheck:    port.health,
		TargetSelector: map[string]string{TagLBMember: spec.cluster},
		Tags:           tags,
	}
	if have == nil {
		req := &networkv1beta1.CreateTargetGroupRequest{Parent: parent, TargetGroup: want}
		tg, err := createOnce(ctx, spec.uid, "target-group/"+port.key, req, func(id string) { req.RequestId = id },
			func() (cloud.Operation[*networkv1beta1.TargetGroup], error) {
				return p.cloud.TargetGroups.CreateTargetGroup(ctx, req)
			},
			func(name string) error {
				_, err := p.cloud.TargetGroups.GetTargetGroup(ctx, &networkv1beta1.GetTargetGroupRequest{Name: name})
				return apiError(err, "getting target group "+name)
			},
			"creating the target group of port "+port.label+" of Service "+spec.display)
		if err != nil {
			return nil, err
		}
		klog.InfoS("Created target group", "service", spec.display, "port", port.key, "targetGroup", tg.GetName())
		return tg, nil
	}
	var mask []string
	if have.GetPort() != want.GetPort() {
		mask = append(mask, "port")
	}
	if !sameHealthCheck(have.GetHealthCheck(), want.GetHealthCheck()) {
		mask = append(mask, "health_check")
	}
	if !maps.Equal(have.GetTargetSelector(), want.GetTargetSelector()) {
		mask = append(mask, "target_selector")
	}
	if merged, changed := mergeTags(have.GetTags(), tags); changed {
		want.Tags = merged
		mask = append(mask, "tags")
	}
	if len(mask) == 0 {
		return have, nil
	}
	want.Name = have.GetName()
	op, err := p.cloud.TargetGroups.UpdateTargetGroup(ctx, &networkv1beta1.UpdateTargetGroupRequest{TargetGroup: want, UpdateMask: &fieldmaskpb.FieldMask{Paths: mask}})
	var tg *networkv1beta1.TargetGroup
	if err == nil {
		tg, err = op.Wait(ctx)
	}
	if err != nil {
		return nil, apiError(err, "updating target group "+have.GetName())
	}
	klog.InfoS("Updated target group", "service", spec.display, "targetGroup", tg.GetName(), "fields", mask)
	return tg, nil
}

// sameHealthCheck compares what the provider sets of a health check.
func sameHealthCheck(a, b *networkv1beta1.HealthCheck) bool {
	return a.GetProtocol() == b.GetProtocol() && a.GetPort() == b.GetPort() && a.GetPath() == b.GetPath()
}

// mergeTags returns have with want's tags set over it, and whether that
// changes anything. Tags someone else set stay.
func mergeTags(have, want map[string]string) (map[string]string, bool) {
	merged := maps.Clone(have)
	if merged == nil {
		merged = map[string]string{}
	}
	changed := false
	for k, v := range want {
		if old, ok := merged[k]; !ok || old != v {
			merged[k] = v
			changed = true
		}
	}
	return merged, changed
}

// ensureListener creates the listener of port, forwarding to tg, or
// points have, the one there is, at tg.
func (p *Provider) ensureListener(ctx context.Context, spec *lbSpec, port portSpec, lb *networkv1beta1.NetworkLoadBalancer, tg *networkv1beta1.TargetGroup, have *networkv1beta1.Listener) error {
	tags := spec.tags(spec.display + "-" + port.label)
	tags[TagServicePort] = port.key
	want := &networkv1beta1.Listener{
		Protocol:    port.listenerProtocol(),
		Port:        port.port,
		TargetGroup: fullNetworkName(tg.GetName()),
		Tags:        tags,
	}
	if have == nil {
		req := &networkv1beta1.CreateListenerRequest{Parent: lb.GetName(), Listener: want}
		ln, err := createOnce(ctx, spec.uid, "listener/"+port.key, req, func(id string) { req.RequestId = id },
			func() (cloud.Operation[*networkv1beta1.Listener], error) {
				return p.cloud.Listeners.CreateListener(ctx, req)
			},
			func(name string) error {
				_, err := p.cloud.Listeners.GetListener(ctx, &networkv1beta1.GetListenerRequest{Name: name})
				return apiError(err, "getting listener "+name)
			},
			"creating the listener of port "+port.label+" of Service "+spec.display)
		if err != nil {
			return err
		}
		klog.InfoS("Created listener", "service", spec.display, "listener", ln.GetName())
		return nil
	}
	var mask []string
	if relativeName(have.GetTargetGroup()) != tg.GetName() {
		mask = append(mask, "target_group")
	}
	if merged, changed := mergeTags(have.GetTags(), tags); changed {
		want.Tags = merged
		mask = append(mask, "tags")
	}
	if len(mask) == 0 {
		return nil
	}
	want.Name = have.GetName()
	op, err := p.cloud.Listeners.UpdateListener(ctx, &networkv1beta1.UpdateListenerRequest{Listener: want, UpdateMask: &fieldmaskpb.FieldMask{Paths: mask}})
	if err == nil {
		_, err = op.Wait(ctx)
	}
	if err != nil {
		return apiError(err, "updating listener "+have.GetName())
	}
	klog.InfoS("Updated listener", "service", spec.display, "listener", have.GetName(), "fields", mask)
	return nil
}

func (p *Provider) deleteListeners(ctx context.Context, lb *networkv1beta1.NetworkLoadBalancer) error {
	for ln, err := range p.cloud.Listeners.AllListeners(ctx, &networkv1beta1.ListListenersRequest{Parent: lb.GetName()}) {
		if err != nil {
			err = apiError(err, "listing the listeners of "+lb.GetName())
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			return err
		}
		if err := p.deleteListener(ctx, ln); err != nil {
			return err
		}
	}
	return nil
}

func (p *Provider) deleteListener(ctx context.Context, ln *networkv1beta1.Listener) error {
	op, err := p.cloud.Listeners.DeleteListener(ctx, &networkv1beta1.DeleteListenerRequest{Name: ln.GetName()})
	if err := waitDeleted(ctx, "deleting listener "+ln.GetName(), op, err); err != nil {
		return err
	}
	klog.InfoS("Deleted listener", "listener", ln.GetName())
	return nil
}

func (p *Provider) deleteTargetGroup(ctx context.Context, tg *networkv1beta1.TargetGroup) error {
	op, err := p.cloud.TargetGroups.DeleteTargetGroup(ctx, &networkv1beta1.DeleteTargetGroupRequest{Name: tg.GetName()})
	if err := waitDeleted(ctx, "deleting target group "+tg.GetName(), op, err); err != nil {
		return err
	}
	klog.InfoS("Deleted target group", "targetGroup", tg.GetName())
	return nil
}

// waitDeleted waits on a delete; a resource that is gone already is
// deleted.
func waitDeleted[T any](ctx context.Context, what string, op cloud.Operation[T], err error) error {
	if err == nil {
		_, err = op.Wait(ctx)
	}
	err = apiError(err, what)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// createOnce creates a resource with a request id derived from the
// Service's UID, the resource's role for it and the request, and waits on
// the operation. When the API answers a resource that is gone since, as it
// does for a day for a repeated request id, it creates it again with an id
// derived from that one too.
func createOnce[T interface {
	proto.Message
	GetName() string
}](ctx context.Context, uid, role string, req proto.Message, setID func(string), create func() (cloud.Operation[T], error), exists func(name string) error, what string) (T, error) {
	var zero T
	after := ""
	for range 3 {
		setID(requestID(uid, role, req, after))
		op, err := create()
		if err != nil {
			return zero, apiError(err, what)
		}
		res, err := op.Wait(ctx)
		if err != nil {
			return zero, apiError(err, what)
		}
		err = exists(res.GetName())
		if err == nil {
			return res, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return zero, err
		}
		after = res.GetName()
	}
	return zero, fmt.Errorf("%s: the API keeps answering a resource that is gone", what)
}

// regionOf returns the region of a regional resource by its name, or "".
func regionOf(name string) string {
	parts := strings.Split(relativeName(name), "/")
	for i := 0; i+1 < len(parts); i += 2 {
		if parts[i] == "regions" {
			return parts[i+1]
		}
	}
	return ""
}

// warnImmutable warns when the Service asks for a scheme, subnets or
// floating IPs other than its load balancer's.
func (p *Provider) warnImmutable(svc *v1.Service, spec *lbSpec, lb *networkv1beta1.NetworkLoadBalancer) {
	var diffs []string
	if lb.GetScheme() != spec.scheme {
		diffs = append(diffs, fmt.Sprintf("it is %s, the Service asks for %s", lb.GetScheme(), spec.scheme))
	}
	var subnets []string
	ips := map[string]string{}
	for _, part := range lb.GetZonalParts() {
		subnets = append(subnets, relativeName(part.GetSubnet()))
		if part.GetFloatingIp() != "" {
			ips[zoneOf(part.GetSubnet())] = relativeName(part.GetFloatingIp())
		}
	}
	slices.Sort(subnets)
	if spec.subnets != nil {
		want := make([]string, len(spec.subnets))
		for i, s := range spec.subnets {
			want[i] = relativeName(s)
		}
		slices.Sort(want)
		if !slices.Equal(subnets, want) {
			diffs = append(diffs, "its zonal parts are in subnets "+strings.Join(subnets, ", ")+", the Service names "+strings.Join(want, ", "))
		}
	}
	if spec.floatingIPs != nil && lb.GetScheme() == networkv1beta1.NetworkLoadBalancer_INTERNET_FACING {
		want := map[string]string{}
		for zone, ip := range spec.floatingIPs {
			want[zone] = relativeName(ip)
		}
		if !maps.Equal(ips, want) {
			diffs = append(diffs, "its zonal parts' floating IPs aren't those the Service names")
		}
	}
	if len(diffs) > 0 && p.services != nil {
		p.services.Warn(svc, EventImmutable, "Network load balancer "+lb.GetName()+" stays as it is: "+strings.Join(diffs, "; ")+
			". Its scheme and zonal parts never change, and a new load balancer would have other addresses; recreate the Service to apply this.")
	}
}

// warnZonesWithoutPart warns about members in zones where the load
// balancer has no zonal part. Zonal parts never change, and recreating
// the load balancer would change its addresses, so nothing is recreated.
func (p *Provider) warnZonesWithoutPart(svc *v1.Service, lb *networkv1beta1.NetworkLoadBalancer, members []member) {
	parts := map[string]bool{}
	for _, part := range lb.GetZonalParts() {
		parts[zoneOf(part.GetSubnet())] = true
	}
	missing := map[string][]string{}
	for _, m := range members {
		if !parts[m.name.Zone] {
			missing[m.name.Zone] = append(missing[m.name.Zone], m.node)
		}
	}
	if len(missing) == 0 || p.services == nil {
		return
	}
	var zones []string
	for _, zone := range slices.Sorted(maps.Keys(missing)) {
		zones = append(zones, zone+" ("+strings.Join(missing[zone], ", ")+")")
	}
	p.services.Warn(svc, EventZoneWithoutPart, "Network load balancer "+lb.GetName()+" has no zonal part in zone "+strings.Join(zones, ", ")+
		", so clients reach those nodes only through other zones. Zonal parts never change; recreate the Service to add one, which changes its addresses.")
}

// annotateDNSName sets the annotation load-balancer.origincloud.eu/dns-name
// to the load balancer's DNS name, once it has one.
func (p *Provider) annotateDNSName(ctx context.Context, svc *v1.Service, lb *networkv1beta1.NetworkLoadBalancer) error {
	name := lb.GetDnsName()
	if name == "" || svc.Annotations[AnnotationDNSName] == name {
		return nil
	}
	if p.services == nil {
		klog.InfoS("Can't set the DNS name annotation before Initialize", "service", klog.KObj(svc))
		return nil
	}
	return p.services.Annotate(ctx, svc, AnnotationDNSName, name)
}

// lbStatus is an ingress entry per zonal part, its address as its IP, by
// zone.
func lbStatus(lb *networkv1beta1.NetworkLoadBalancer) *v1.LoadBalancerStatus {
	parts := slices.Clone(lb.GetZonalParts())
	slices.SortFunc(parts, func(a, b *networkv1beta1.ZonalPart) int {
		return cmp.Compare(zoneOf(a.GetSubnet()), zoneOf(b.GetSubnet()))
	})
	status := &v1.LoadBalancerStatus{}
	for _, part := range parts {
		if part.GetAddress() != "" {
			status.Ingress = append(status.Ingress, v1.LoadBalancerIngress{IP: part.GetAddress()})
		}
	}
	return status
}
