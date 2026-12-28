// Package cloud is the cloud controller manager's view of the Origin Cloud
// API: the calls it makes on compute instances, network load balancers,
// target groups, floating IPs, subnets, VPCs, network interfaces, security
// group rules and zones, as interfaces the provider depends on, and their
// implementation over go.origincloud.eu/sdk.
package cloud

import (
	"context"
	"iter"

	computev1beta1 "go.origincloud.eu/sdk/compute/v1beta1"
	"go.origincloud.eu/sdk/core"
	locationv1beta1 "go.origincloud.eu/sdk/location/v1beta1"
	networkv1beta1 "go.origincloud.eu/sdk/network/v1beta1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

// Operation is a change the API accepted. Wait waits until it is done and
// returns its result, or the error it failed with. Nothing that depends on
// the change may start before Wait returns.
type Operation[T any] interface {
	Wait(ctx context.Context) (T, error)
}

// Instances are compute instances. The node part reads them; the load
// balancer part changes their tags.
type Instances interface {
	GetInstance(ctx context.Context, req *computev1beta1.GetInstanceRequest) (*computev1beta1.Instance, error)
	// AllInstances lists the instances of one zone, every page.
	AllInstances(ctx context.Context, req *computev1beta1.ListInstancesRequest) iter.Seq2[*computev1beta1.Instance, error]
	UpdateInstance(ctx context.Context, req *computev1beta1.UpdateInstanceRequest) (Operation[*computev1beta1.Instance], error)
}

// FloatingIPs are public addresses: those associated with network
// interfaces, and those an internet-facing load balancer's zonal parts are
// reached on.
type FloatingIPs interface {
	GetFloatingIp(ctx context.Context, req *networkv1beta1.GetFloatingIpRequest) (*networkv1beta1.FloatingIp, error)
	// AllFloatingIps lists the floating IPs of one zone, every page.
	AllFloatingIps(ctx context.Context, req *networkv1beta1.ListFloatingIpsRequest) iter.Seq2[*networkv1beta1.FloatingIp, error]
	CreateFloatingIp(ctx context.Context, req *networkv1beta1.CreateFloatingIpRequest) (Operation[*networkv1beta1.FloatingIp], error)
	DeleteFloatingIp(ctx context.Context, req *networkv1beta1.DeleteFloatingIpRequest) (Operation[*emptypb.Empty], error)
}

// LoadBalancers are network load balancers, which are regional.
type LoadBalancers interface {
	GetNetworkLoadBalancer(ctx context.Context, req *networkv1beta1.GetNetworkLoadBalancerRequest) (*networkv1beta1.NetworkLoadBalancer, error)
	// AllNetworkLoadBalancers lists the network load balancers of one
	// region, every page.
	AllNetworkLoadBalancers(ctx context.Context, req *networkv1beta1.ListNetworkLoadBalancersRequest) iter.Seq2[*networkv1beta1.NetworkLoadBalancer, error]
	CreateNetworkLoadBalancer(ctx context.Context, req *networkv1beta1.CreateNetworkLoadBalancerRequest) (Operation[*networkv1beta1.NetworkLoadBalancer], error)
	DeleteNetworkLoadBalancer(ctx context.Context, req *networkv1beta1.DeleteNetworkLoadBalancerRequest) (Operation[*emptypb.Empty], error)
}

// Listeners are a network load balancer's protocols and ports, each
// forwarded to a target group.
type Listeners interface {
	GetListener(ctx context.Context, req *networkv1beta1.GetListenerRequest) (*networkv1beta1.Listener, error)
	// AllListeners lists the listeners of one network load balancer, every
	// page.
	AllListeners(ctx context.Context, req *networkv1beta1.ListListenersRequest) iter.Seq2[*networkv1beta1.Listener, error]
	CreateListener(ctx context.Context, req *networkv1beta1.CreateListenerRequest) (Operation[*networkv1beta1.Listener], error)
	UpdateListener(ctx context.Context, req *networkv1beta1.UpdateListenerRequest) (Operation[*networkv1beta1.Listener], error)
	DeleteListener(ctx context.Context, req *networkv1beta1.DeleteListenerRequest) (Operation[*emptypb.Empty], error)
}

// TargetGroups are regional groups of targets, chosen by instance tags.
type TargetGroups interface {
	GetTargetGroup(ctx context.Context, req *networkv1beta1.GetTargetGroupRequest) (*networkv1beta1.TargetGroup, error)
	// AllTargetGroups lists the target groups of one region, every page.
	AllTargetGroups(ctx context.Context, req *networkv1beta1.ListTargetGroupsRequest) iter.Seq2[*networkv1beta1.TargetGroup, error]
	CreateTargetGroup(ctx context.Context, req *networkv1beta1.CreateTargetGroupRequest) (Operation[*networkv1beta1.TargetGroup], error)
	UpdateTargetGroup(ctx context.Context, req *networkv1beta1.UpdateTargetGroupRequest) (Operation[*networkv1beta1.TargetGroup], error)
	DeleteTargetGroup(ctx context.Context, req *networkv1beta1.DeleteTargetGroupRequest) (Operation[*emptypb.Empty], error)
}

// Subnets are read for their VPC.
type Subnets interface {
	GetSubnet(ctx context.Context, req *networkv1beta1.GetSubnetRequest) (*networkv1beta1.Subnet, error)
}

// VPCs are read for their address range.
type VPCs interface {
	GetVpc(ctx context.Context, req *networkv1beta1.GetVpcRequest) (*networkv1beta1.Vpc, error)
}

// NetworkInterfaces are read for their subnet.
type NetworkInterfaces interface {
	GetNetworkInterface(ctx context.Context, req *networkv1beta1.GetNetworkInterfaceRequest) (*networkv1beta1.NetworkInterface, error)
}

// SecurityGroupRules are a security group's rules, which are created and
// deleted, never changed.
type SecurityGroupRules interface {
	// AllSecurityGroupRules lists the rules of one group, every page.
	AllSecurityGroupRules(ctx context.Context, req *networkv1beta1.ListSecurityGroupRulesRequest) iter.Seq2[*networkv1beta1.SecurityGroupRule, error]
	CreateSecurityGroupRule(ctx context.Context, req *networkv1beta1.CreateSecurityGroupRuleRequest) (Operation[*networkv1beta1.SecurityGroupRule], error)
	DeleteSecurityGroupRule(ctx context.Context, req *networkv1beta1.DeleteSecurityGroupRuleRequest) (Operation[*emptypb.Empty], error)
}

// Zones are the platform's zones, a catalog every caller may read.
type Zones interface {
	ListZones(ctx context.Context, req *locationv1beta1.ListZonesRequest) (*locationv1beta1.ListZonesResponse, error)
}

// Cloud bundles the APIs the provider calls.
type Cloud struct {
	Instances         Instances
	FloatingIPs       FloatingIPs
	LoadBalancers     LoadBalancers
	Listeners         Listeners
	TargetGroups      TargetGroups
	Subnets           Subnets
	VPCs              VPCs
	NetworkInterfaces NetworkInterfaces
	Zones             Zones
	// SecurityGroupRules are those of the node security groups.
	SecurityGroupRules SecurityGroupRules
}

// New returns the Cloud of client, which calls the public REST API.
func New(client *core.Client) Cloud {
	return Cloud{
		Instances:          instances{computev1beta1.NewInstanceClient(client)},
		FloatingIPs:        floatingIPs{networkv1beta1.NewFloatingIpClient(client)},
		LoadBalancers:      loadBalancers{networkv1beta1.NewNetworkLoadBalancerClient(client)},
		Listeners:          listeners{networkv1beta1.NewListenerClient(client)},
		TargetGroups:       targetGroups{networkv1beta1.NewTargetGroupClient(client)},
		Subnets:            networkv1beta1.NewSubnetClient(client),
		VPCs:               networkv1beta1.NewVpcClient(client),
		NetworkInterfaces:  networkv1beta1.NewNetworkInterfaceClient(client),
		Zones:              locationv1beta1.NewLocationClient(client),
		SecurityGroupRules: securityGroupRules{networkv1beta1.NewSecurityGroupRuleClient(client)},
	}
}

// operation returns the SDK's operation as an Operation, and a nil
// Operation, not a typed nil, with an error.
func operation[T proto.Message](op *core.Operation[T], err error) (Operation[T], error) {
	if err != nil {
		return nil, err
	}
	return op, nil
}

type instances struct {
	*computev1beta1.InstanceClient
}

func (c instances) UpdateInstance(ctx context.Context, req *computev1beta1.UpdateInstanceRequest) (Operation[*computev1beta1.Instance], error) {
	return operation(c.InstanceClient.UpdateInstance(ctx, req))
}

type floatingIPs struct {
	*networkv1beta1.FloatingIpClient
}

func (c floatingIPs) CreateFloatingIp(ctx context.Context, req *networkv1beta1.CreateFloatingIpRequest) (Operation[*networkv1beta1.FloatingIp], error) { //nolint:revive // the SDK names it so
	return operation(c.FloatingIpClient.CreateFloatingIp(ctx, req))
}

func (c floatingIPs) DeleteFloatingIp(ctx context.Context, req *networkv1beta1.DeleteFloatingIpRequest) (Operation[*emptypb.Empty], error) { //nolint:revive // the SDK names it so
	return operation(c.FloatingIpClient.DeleteFloatingIp(ctx, req))
}

type loadBalancers struct {
	*networkv1beta1.NetworkLoadBalancerClient
}

func (c loadBalancers) CreateNetworkLoadBalancer(ctx context.Context, req *networkv1beta1.CreateNetworkLoadBalancerRequest) (Operation[*networkv1beta1.NetworkLoadBalancer], error) {
	return operation(c.NetworkLoadBalancerClient.CreateNetworkLoadBalancer(ctx, req))
}

func (c loadBalancers) DeleteNetworkLoadBalancer(ctx context.Context, req *networkv1beta1.DeleteNetworkLoadBalancerRequest) (Operation[*emptypb.Empty], error) {
	return operation(c.NetworkLoadBalancerClient.DeleteNetworkLoadBalancer(ctx, req))
}

type listeners struct {
	*networkv1beta1.ListenerClient
}

func (c listeners) CreateListener(ctx context.Context, req *networkv1beta1.CreateListenerRequest) (Operation[*networkv1beta1.Listener], error) {
	return operation(c.ListenerClient.CreateListener(ctx, req))
}

func (c listeners) UpdateListener(ctx context.Context, req *networkv1beta1.UpdateListenerRequest) (Operation[*networkv1beta1.Listener], error) {
	return operation(c.ListenerClient.UpdateListener(ctx, req))
}

func (c listeners) DeleteListener(ctx context.Context, req *networkv1beta1.DeleteListenerRequest) (Operation[*emptypb.Empty], error) {
	return operation(c.ListenerClient.DeleteListener(ctx, req))
}

type targetGroups struct {
	*networkv1beta1.TargetGroupClient
}

func (c targetGroups) CreateTargetGroup(ctx context.Context, req *networkv1beta1.CreateTargetGroupRequest) (Operation[*networkv1beta1.TargetGroup], error) {
	return operation(c.TargetGroupClient.CreateTargetGroup(ctx, req))
}

func (c targetGroups) UpdateTargetGroup(ctx context.Context, req *networkv1beta1.UpdateTargetGroupRequest) (Operation[*networkv1beta1.TargetGroup], error) {
	return operation(c.TargetGroupClient.UpdateTargetGroup(ctx, req))
}

func (c targetGroups) DeleteTargetGroup(ctx context.Context, req *networkv1beta1.DeleteTargetGroupRequest) (Operation[*emptypb.Empty], error) {
	return operation(c.TargetGroupClient.DeleteTargetGroup(ctx, req))
}

type securityGroupRules struct {
	*networkv1beta1.SecurityGroupRuleClient
}

func (c securityGroupRules) CreateSecurityGroupRule(ctx context.Context, req *networkv1beta1.CreateSecurityGroupRuleRequest) (Operation[*networkv1beta1.SecurityGroupRule], error) {
	return operation(c.SecurityGroupRuleClient.CreateSecurityGroupRule(ctx, req))
}

func (c securityGroupRules) DeleteSecurityGroupRule(ctx context.Context, req *networkv1beta1.DeleteSecurityGroupRuleRequest) (Operation[*emptypb.Empty], error) {
	return operation(c.SecurityGroupRuleClient.DeleteSecurityGroupRule(ctx, req))
}
