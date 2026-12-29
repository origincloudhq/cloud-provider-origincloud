// Package fake is an in-memory stand-in for the Origin Cloud API the cloud
// controller manager calls, for unit tests. It keeps the API's observable
// behavior the provider relies on: instances and floating IPs are listed by
// zone, load balancers and target groups by region, a missing resource is
// NOT_FOUND, a list's parent is checked, and errors carry the platform's
// reasons. A change takes effect only once its operation is waited on, and
// a request id is remembered as the API remembers it: a repeat returns the
// first request's result, even when that resource is gone since, and the
// same id with another request is CONFLICT.
package fake

import (
	"context"
	"crypto/sha256"
	"fmt"
	"iter"
	"slices"
	"strings"
	"sync"

	"github.com/origincloudhq/cloud-provider-origincloud/internal/cloud"
	computev1beta1 "go.origincloud.eu/sdk/compute/v1beta1"
	"go.origincloud.eu/sdk/core"
	locationv1beta1 "go.origincloud.eu/sdk/location/v1beta1"
	networkv1beta1 "go.origincloud.eu/sdk/network/v1beta1"
	"google.golang.org/protobuf/proto"
)

// Cloud is the fake API. The zero value is not usable; call New.
type Cloud struct {
	mu            sync.Mutex
	zones         []*locationv1beta1.Zone
	instances     map[string]*computev1beta1.Instance
	floatingIPs   map[string]*networkv1beta1.FloatingIp
	subnets       map[string]*networkv1beta1.Subnet
	vpcs          map[string]*networkv1beta1.Vpc
	nics          map[string]*networkv1beta1.NetworkInterface
	loadBalancers map[string]*networkv1beta1.NetworkLoadBalancer
	listeners     map[string]*networkv1beta1.Listener
	targetGroups  map[string]*networkv1beta1.TargetGroup
	groups        map[string]bool
	rules         map[string]*networkv1beta1.SecurityGroupRule
	requests      map[string]*request
	ids           int

	// Fail, when set, is asked before every call, by its kind, the
	// method's name without its package ("GetInstance", "ListInstances",
	// "CreateNetworkLoadBalancer", ...); a non-nil error refuses the call.
	// Waiting on an operation asks it too, as "Wait" and the method's
	// name ("WaitCreateListener"), after the change took effect: a
	// non-nil error then stands for an answer that got lost.
	Fail func(kind string) error

	// Requests are the changes asked for, in order, with their request
	// ids; a repeat is listed again.
	Requests []Request

	// HideFromLists, when set, is asked for every resource a list would
	// answer, by name; true leaves it out, as a list that lags behind a
	// change does.
	HideFromLists func(name string) bool

	// Provisioning makes new network load balancers PROVISIONING; else
	// they are ACTIVE at once.
	Provisioning bool

	ops []interface{ waited() bool }

	// Calls counts the calls, by kind.
	Calls map[string]int
}

// New returns a fake whose zones are eu-central1-az1, eu-central1-az2
// (both serve compute) and eu-north1-az1 (which serves none yet).
func New() *Cloud {
	return &Cloud{
		zones: []*locationv1beta1.Zone{
			{Name: "zones/eu-central1-az1", Region: "//location.origincloudapis.eu/regions/eu-central1", Services: []string{"compute", "network", "pvs"}},
			{Name: "zones/eu-central1-az2", Region: "//location.origincloudapis.eu/regions/eu-central1", Services: []string{"compute", "network", "pvs"}},
			{Name: "zones/eu-north1-az1", Region: "//location.origincloudapis.eu/regions/eu-north1"},
		},
		instances:     map[string]*computev1beta1.Instance{},
		floatingIPs:   map[string]*networkv1beta1.FloatingIp{},
		subnets:       map[string]*networkv1beta1.Subnet{},
		vpcs:          map[string]*networkv1beta1.Vpc{},
		nics:          map[string]*networkv1beta1.NetworkInterface{},
		loadBalancers: map[string]*networkv1beta1.NetworkLoadBalancer{},
		listeners:     map[string]*networkv1beta1.Listener{},
		targetGroups:  map[string]*networkv1beta1.TargetGroup{},
		requests:      map[string]*request{},
		groups:        map[string]bool{},
		rules:         map[string]*networkv1beta1.SecurityGroupRule{},
		Calls:         map[string]int{},
	}
}

// Cloud returns the fake as the provider's cloud.Cloud.
func (c *Cloud) Cloud() cloud.Cloud {
	return cloud.Cloud{
		SecurityGroupRules: securityGroupRules{c},
		Instances:          instances{c},
		FloatingIPs:        floatingIPs{c},
		LoadBalancers:      loadBalancers{c},
		Listeners:          listeners{c},
		TargetGroups:       targetGroups{c},
		Subnets:            subnets{c},
		VPCs:               vpcs{c},
		NetworkInterfaces:  nics{c},
		Zones:              zones{c},
	}
}

// PutInstance stores i as it is, replacing any instance of its name,
// `projects/{project}/zones/{zone}/instances/{instance}`.
func (c *Cloud) PutInstance(i *computev1beta1.Instance) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.instances[i.GetName()] = proto.Clone(i).(*computev1beta1.Instance)
}

// Instance returns the instance of name as the fake holds it, or nil.
func (c *Cloud) Instance(name string) *computev1beta1.Instance {
	c.mu.Lock()
	defer c.mu.Unlock()
	if i, ok := c.instances[name]; ok {
		return read(i)
	}
	return nil
}

// DeleteInstance removes an instance: from now on it is NOT_FOUND.
func (c *Cloud) DeleteInstance(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.instances, name)
}

// PutFloatingIP stores f as it is, replacing any floating IP of its name,
// `projects/{project}/zones/{zone}/floatingIps/{floating_ip}`.
func (c *Cloud) PutFloatingIP(f *networkv1beta1.FloatingIp) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.floatingIPs[f.GetName()] = proto.Clone(f).(*networkv1beta1.FloatingIp)
}

// APIError returns the error the API answers with reason.
func APIError(reason, format string, args ...any) error {
	return &core.Error{Reason: reason, Status: reason, Message: fmt.Sprintf(format, args...)}
}

func (c *Cloud) hidden(name string) bool {
	return c.HideFromLists != nil && c.HideFromLists(name)
}

func (c *Cloud) call(kind string) error {
	c.Calls[kind]++
	if c.Fail != nil {
		return c.Fail(kind)
	}
	return nil
}

// zoneParent checks a list's parent, `projects/{project}/zones/{zone}`,
// and returns it with a trailing slash, the prefix of its children's names.
func zoneParent(parent string) (string, error) {
	parts := strings.Split(parent, "/")
	if len(parts) != 4 || parts[0] != "projects" || parts[1] == "" || parts[2] != "zones" || parts[3] == "" || parts[3] == "-" {
		return "", APIError("BAD_REQUEST", "parent %q must be projects/{project}/zones/{zone}", parent)
	}
	return parent + "/", nil
}

// read returns a copy of i as the API answers a read, with its etag.
func read(i *computev1beta1.Instance) *computev1beta1.Instance {
	out := proto.Clone(i).(*computev1beta1.Instance)
	out.Etag = etagOf(i)
	return out
}

// etagOf is the version of i: it changes with the fields the API's etag
// follows.
func etagOf(i *computev1beta1.Instance) string {
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(&computev1beta1.Instance{
		State:            i.GetState(),
		StateReason:      i.GetStateReason(),
		InstanceType:     i.GetInstanceType(),
		Tags:             i.GetTags(),
		ServiceAccount:   i.GetServiceAccount(),
		ShutdownBehavior: i.GetShutdownBehavior(),
	})
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

type instances struct{ c *Cloud }

func (i instances) GetInstance(_ context.Context, req *computev1beta1.GetInstanceRequest) (*computev1beta1.Instance, error) {
	i.c.mu.Lock()
	defer i.c.mu.Unlock()
	if err := i.c.call("GetInstance"); err != nil {
		return nil, err
	}
	inst, ok := i.c.instances[relative(req.GetName())]
	if !ok {
		return nil, APIError("NOT_FOUND", "instance %s not found", req.GetName())
	}
	return read(inst), nil
}

func (i instances) AllInstances(_ context.Context, req *computev1beta1.ListInstancesRequest) iter.Seq2[*computev1beta1.Instance, error] {
	return func(yield func(*computev1beta1.Instance, error) bool) {
		i.c.mu.Lock()
		err := i.c.call("ListInstances")
		var found []*computev1beta1.Instance
		if err == nil {
			var prefix string
			if prefix, err = zoneParent(req.GetParent()); err == nil {
				for name, inst := range i.c.instances {
					if strings.HasPrefix(name, prefix+"instances/") && !i.c.hidden(name) {
						found = append(found, read(inst))
					}
				}
			}
		}
		i.c.mu.Unlock()
		if err != nil {
			yield(nil, err)
			return
		}
		slices.SortFunc(found, func(a, b *computev1beta1.Instance) int { return strings.Compare(a.GetName(), b.GetName()) })
		for _, inst := range found {
			if !yield(inst, nil) {
				return
			}
		}
	}
}

type floatingIPs struct{ c *Cloud }

func (f floatingIPs) AllFloatingIps(_ context.Context, req *networkv1beta1.ListFloatingIpsRequest) iter.Seq2[*networkv1beta1.FloatingIp, error] {
	return func(yield func(*networkv1beta1.FloatingIp, error) bool) {
		f.c.mu.Lock()
		err := f.c.call("ListFloatingIps")
		var found []*networkv1beta1.FloatingIp
		if err == nil {
			var prefix string
			if prefix, err = zoneParent(req.GetParent()); err == nil {
				for name, ip := range f.c.floatingIPs {
					if strings.HasPrefix(name, prefix+"floatingIps/") && !f.c.hidden(name) {
						found = append(found, proto.Clone(ip).(*networkv1beta1.FloatingIp))
					}
				}
			}
		}
		f.c.mu.Unlock()
		if err != nil {
			yield(nil, err)
			return
		}
		slices.SortFunc(found, func(a, b *networkv1beta1.FloatingIp) int { return strings.Compare(a.GetName(), b.GetName()) })
		for _, ip := range found {
			if !yield(ip, nil) {
				return
			}
		}
	}
}

type zones struct{ c *Cloud }

func (z zones) ListZones(context.Context, *locationv1beta1.ListZonesRequest) (*locationv1beta1.ListZonesResponse, error) {
	z.c.mu.Lock()
	defer z.c.mu.Unlock()
	if err := z.c.call("ListZones"); err != nil {
		return nil, err
	}
	resp := &locationv1beta1.ListZonesResponse{}
	for _, zone := range z.c.zones {
		resp.Zones = append(resp.Zones, proto.Clone(zone).(*locationv1beta1.Zone))
	}
	return resp, nil
}
