package fake

import (
	"bytes"
	"context"
	"fmt"
	"iter"
	"maps"
	"slices"
	"strings"

	"github.com/origincloudhq/cloud-provider-origincloud/internal/cloud"
	computev1beta1 "go.origincloud.eu/sdk/compute/v1beta1"
	networkv1beta1 "go.origincloud.eu/sdk/network/v1beta1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

// Request is a change asked of the fake.
type Request struct {
	// Kind is the method, such as "CreateNetworkLoadBalancer".
	Kind string
	// RequestID is the request id it carried.
	RequestID string
}

// request is a request id the fake remembers: the request it came with
// and the operation it answered.
type request struct {
	fingerprint []byte
	op          any
}

// op is an operation of the fake: its change takes effect when it is
// first waited on.
type op[T proto.Message] struct {
	c      *Cloud
	kind   string
	apply  func() (T, error)
	done   bool
	result T
	err    error
}

func (o *op[T]) waited() bool {
	o.c.mu.Lock()
	defer o.c.mu.Unlock()
	return o.done
}

// Unwaited returns how many operations the fake answered that nobody
// waited on.
func (c *Cloud) Unwaited() int {
	c.mu.Lock()
	ops := slices.Clone(c.ops)
	c.mu.Unlock()
	n := 0
	for _, o := range ops {
		if !o.waited() {
			n++
		}
	}
	return n
}

// SetLoadBalancerState sets the state of the network load balancer name
// and its zonal parts.
func (c *Cloud) SetLoadBalancerState(name string, state networkv1beta1.NetworkLoadBalancer_State) {
	c.mu.Lock()
	defer c.mu.Unlock()
	lb := c.loadBalancers[name]
	lb.State = state
	for _, part := range lb.GetZonalParts() {
		part.State = state
	}
}

func (o *op[T]) Wait(context.Context) (T, error) {
	o.c.mu.Lock()
	defer o.c.mu.Unlock()
	var zero T
	if !o.done {
		o.result, o.err = o.apply()
		o.done = true
	}
	if o.err != nil {
		return zero, o.err
	}
	if err := o.c.call("Wait" + o.kind); err != nil {
		return zero, err
	}
	return proto.Clone(o.result).(T), nil
}

// start answers a change, with c.mu held. A request id seen before
// returns that request's operation, or CONFLICT when the request differs.
// A request that is refused at once, by Fail or by check, is not
// remembered, so that a retry with its id applies.
func start[T proto.Message](c *Cloud, kind string, req proto.Message, requestID string, check func() error, apply func() (T, error)) (cloud.Operation[T], error) {
	if err := c.call(kind); err != nil {
		return nil, err
	}
	c.Requests = append(c.Requests, Request{Kind: kind, RequestID: requestID})
	fp := fingerprint(req)
	if requestID != "" {
		if r, ok := c.requests[requestID]; ok {
			if !bytes.Equal(r.fingerprint, fp) {
				return nil, APIError("CONFLICT", "request id %s was sent with another request", requestID)
			}
			return r.op.(cloud.Operation[T]), nil
		}
	}
	if err := check(); err != nil {
		return nil, err
	}
	o := &op[T]{c: c, kind: kind, apply: apply}
	c.ops = append(c.ops, o)
	if requestID != "" {
		c.requests[requestID] = &request{fingerprint: fp, op: o}
	}
	return o, nil
}

// fingerprint is req without its request id, as bytes.
func fingerprint(req proto.Message) []byte {
	m := proto.Clone(req)
	if f := m.ProtoReflect().Descriptor().Fields().ByName("request_id"); f != nil {
		m.ProtoReflect().Clear(f)
	}
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	if err != nil {
		panic(err)
	}
	return b
}

// relative returns a full name's relative part, and a relative name as it
// is.
func relative(name string) string {
	if rest, ok := strings.CutPrefix(name, "//"); ok {
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			return rest[i+1:]
		}
	}
	return name
}

const networkHost = "//network.origincloudapis.eu/"

func (c *Cloud) newID(prefix string) string {
	c.ids++
	return fmt.Sprintf("%s-%d", prefix, c.ids)
}

// regionOf returns the region of zone, from the zone catalog.
func (c *Cloud) regionOf(zone string) string {
	for _, z := range c.zones {
		if strings.TrimPrefix(z.GetName(), "zones/") == zone {
			return z.GetRegion()[strings.LastIndexByte(z.GetRegion(), '/')+1:]
		}
	}
	return ""
}

// segment returns the value after key in a relative name, such as the
// zone of `projects/p/zones/z/subnets/s` for "zones".
func segment(name, key string) string {
	parts := strings.Split(name, "/")
	for i := 0; i+1 < len(parts); i += 2 {
		if parts[i] == key {
			return parts[i+1]
		}
	}
	return ""
}

// regionParent checks a list's or a create's parent,
// `projects/{project}/regions/{region}`, and returns it with a trailing
// slash.
func regionParent(parent string) (string, error) {
	parts := strings.Split(parent, "/")
	if len(parts) != 4 || parts[0] != "projects" || parts[1] == "" || parts[2] != "regions" || parts[3] == "" || parts[3] == "-" {
		return "", APIError("BAD_REQUEST", "parent %q must be projects/{project}/regions/{region}", parent)
	}
	return parent + "/", nil
}

// list yields the values of m whose names start with prefix, in name
// order, once check passes; with c.mu taken only while it reads.
func list[T proto.Message](c *Cloud, kind string, m map[string]T, prefixOf func() (string, error)) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		c.mu.Lock()
		err := c.call(kind)
		var found []T
		if err == nil {
			var prefix string
			if prefix, err = prefixOf(); err == nil {
				for _, name := range slices.Sorted(maps.Keys(m)) {
					if strings.HasPrefix(name, prefix) && !c.hidden(name) {
						found = append(found, proto.Clone(m[name]).(T))
					}
				}
			}
		}
		c.mu.Unlock()
		var zero T
		if err != nil {
			yield(zero, err)
			return
		}
		for _, v := range found {
			if !yield(v, nil) {
				return
			}
		}
	}
}

func get[T proto.Message](c *Cloud, kind, what, name string, m map[string]T) (T, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var zero T
	if err := c.call(kind); err != nil {
		return zero, err
	}
	v, ok := m[relative(name)]
	if !ok {
		return zero, APIError("NOT_FOUND", "%s %s not found", what, name)
	}
	return proto.Clone(v).(T), nil
}

func values[T proto.Message](c *Cloud, m map[string]T) []T {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []T
	for _, name := range slices.Sorted(maps.Keys(m)) {
		out = append(out, proto.Clone(m[name]).(T))
	}
	return out
}

// PutSubnet stores s as it is, by its name,
// `projects/{project}/zones/{zone}/subnets/{subnet}`.
func (c *Cloud) PutSubnet(s *networkv1beta1.Subnet) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.subnets[s.GetName()] = proto.Clone(s).(*networkv1beta1.Subnet)
}

// PutVpc stores v as it is, by its name,
// `projects/{project}/regions/{region}/vpcs/{vpc}`.
func (c *Cloud) PutVpc(v *networkv1beta1.Vpc) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.vpcs[v.GetName()] = proto.Clone(v).(*networkv1beta1.Vpc)
}

// PutNetworkInterface stores n as it is, by its name,
// `projects/{project}/zones/{zone}/networkInterfaces/{network_interface}`.
func (c *Cloud) PutNetworkInterface(n *networkv1beta1.NetworkInterface) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nics[n.GetName()] = proto.Clone(n).(*networkv1beta1.NetworkInterface)
}

// LoadBalancers returns the network load balancers, by name.
func (c *Cloud) LoadBalancers() []*networkv1beta1.NetworkLoadBalancer {
	return values(c, c.loadBalancers)
}

// Listeners returns the listeners of every network load balancer, by name.
func (c *Cloud) Listeners() []*networkv1beta1.Listener { return values(c, c.listeners) }

// TargetGroups returns the target groups, by name.
func (c *Cloud) TargetGroups() []*networkv1beta1.TargetGroup { return values(c, c.targetGroups) }

// FloatingIPs returns the floating IPs, by name.
func (c *Cloud) FloatingIPs() []*networkv1beta1.FloatingIp { return values(c, c.floatingIPs) }

// RequestsOf returns the request ids of the requests of kind, in order.
func (c *Cloud) RequestsOf(kind string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var ids []string
	for _, r := range c.Requests {
		if r.Kind == kind {
			ids = append(ids, r.RequestID)
		}
	}
	return ids
}

// UpdateInstance changes an instance's tags; the fake takes no other
// field. An etag the instance no longer has when the change takes effect is
// CONFLICT.
func (i instances) UpdateInstance(_ context.Context, req *computev1beta1.UpdateInstanceRequest) (cloud.Operation[*computev1beta1.Instance], error) {
	c := i.c
	c.mu.Lock()
	defer c.mu.Unlock()
	name := relative(req.GetInstance().GetName())
	return start(c, "UpdateInstance", req, req.GetRequestId(), func() error {
		if !slices.Equal(req.GetUpdateMask().GetPaths(), []string{"tags"}) {
			return APIError("BAD_REQUEST", "the fake changes only tags, got %v", req.GetUpdateMask().GetPaths())
		}
		if _, ok := c.instances[name]; !ok {
			return APIError("NOT_FOUND", "instance %s not found", name)
		}
		return nil
	}, func() (*computev1beta1.Instance, error) {
		inst, ok := c.instances[name]
		if !ok {
			return nil, APIError("NOT_FOUND", "instance %s not found", name)
		}
		if etag := req.GetInstance().GetEtag(); etag != "" && etag != etagOf(inst) {
			return nil, APIError("CONFLICT", "instance %s changed since it was read", name)
		}
		inst.Tags = maps.Clone(req.GetInstance().GetTags())
		return read(inst), nil
	})
}

func (f floatingIPs) GetFloatingIp(_ context.Context, req *networkv1beta1.GetFloatingIpRequest) (*networkv1beta1.FloatingIp, error) { //nolint:revive // the SDK names it so
	return get(f.c, "GetFloatingIp", "floating IP", req.GetName(), f.c.floatingIPs)
}

// CreateFloatingIp allocates a floating IP whose address is 203.0.113.N.
func (f floatingIPs) CreateFloatingIp(_ context.Context, req *networkv1beta1.CreateFloatingIpRequest) (cloud.Operation[*networkv1beta1.FloatingIp], error) { //nolint:revive // the SDK names it so
	c := f.c
	c.mu.Lock()
	defer c.mu.Unlock()
	return start(c, "CreateFloatingIp", req, req.GetRequestId(), func() error {
		_, err := zoneParent(req.GetParent())
		return err
	}, func() (*networkv1beta1.FloatingIp, error) {
		id := c.newID("fip")
		ip := &networkv1beta1.FloatingIp{
			Name:    req.GetParent() + "/floatingIps/" + id,
			Address: fmt.Sprintf("203.0.113.%d", c.ids),
			Tags:    maps.Clone(req.GetFloatingIp().GetTags()),
		}
		c.floatingIPs[ip.GetName()] = ip
		return proto.Clone(ip).(*networkv1beta1.FloatingIp), nil
	})
}

// DeleteFloatingIp deletes a floating IP that no interface and no load
// balancer holds.
func (f floatingIPs) DeleteFloatingIp(_ context.Context, req *networkv1beta1.DeleteFloatingIpRequest) (cloud.Operation[*emptypb.Empty], error) { //nolint:revive // the SDK names it so
	c := f.c
	c.mu.Lock()
	defer c.mu.Unlock()
	name := relative(req.GetName())
	return start(c, "DeleteFloatingIp", req, req.GetRequestId(), func() error {
		ip, ok := c.floatingIPs[name]
		if !ok {
			return APIError("NOT_FOUND", "floating IP %s not found", name)
		}
		if ip.GetNetworkInterface() != "" || c.holder(name) != "" {
			return APIError("FAILED_PRECONDITION", "floating IP %s is in use", name)
		}
		return nil
	}, func() (*emptypb.Empty, error) {
		delete(c.floatingIPs, name)
		return &emptypb.Empty{}, nil
	})
}

// holder returns the load balancer that holds the floating IP name, or "".
func (c *Cloud) holder(name string) string {
	for lbName, lb := range c.loadBalancers {
		for _, part := range lb.GetZonalParts() {
			if relative(part.GetFloatingIp()) == name {
				return lbName
			}
		}
	}
	return ""
}

type subnets struct{ c *Cloud }

func (s subnets) GetSubnet(_ context.Context, req *networkv1beta1.GetSubnetRequest) (*networkv1beta1.Subnet, error) {
	return get(s.c, "GetSubnet", "subnet", req.GetName(), s.c.subnets)
}

type vpcs struct{ c *Cloud }

func (v vpcs) GetVpc(_ context.Context, req *networkv1beta1.GetVpcRequest) (*networkv1beta1.Vpc, error) {
	return get(v.c, "GetVpc", "VPC", req.GetName(), v.c.vpcs)
}

type nics struct{ c *Cloud }

func (n nics) GetNetworkInterface(_ context.Context, req *networkv1beta1.GetNetworkInterfaceRequest) (*networkv1beta1.NetworkInterface, error) {
	return get(n.c, "GetNetworkInterface", "network interface", req.GetName(), n.c.nics)
}

type loadBalancers struct{ c *Cloud }

func (l loadBalancers) GetNetworkLoadBalancer(_ context.Context, req *networkv1beta1.GetNetworkLoadBalancerRequest) (*networkv1beta1.NetworkLoadBalancer, error) {
	return get(l.c, "GetNetworkLoadBalancer", "network load balancer", req.GetName(), l.c.loadBalancers)
}

func (l loadBalancers) AllNetworkLoadBalancers(_ context.Context, req *networkv1beta1.ListNetworkLoadBalancersRequest) iter.Seq2[*networkv1beta1.NetworkLoadBalancer, error] {
	return list(l.c, "ListNetworkLoadBalancers", l.c.loadBalancers, func() (string, error) {
		prefix, err := regionParent(req.GetParent())
		return prefix + "networkLoadBalancers/", err
	})
}

// CreateNetworkLoadBalancer checks the zonal parts as the API does: at
// least one, one per zone, in subnets of one VPC in the parent's region; a
// free floating IP of the subnet's zone for each internet-facing part, and
// none for an internal one. An internal part's address is 10.255.0.N.
func (l loadBalancers) CreateNetworkLoadBalancer(_ context.Context, req *networkv1beta1.CreateNetworkLoadBalancerRequest) (cloud.Operation[*networkv1beta1.NetworkLoadBalancer], error) {
	c := l.c
	c.mu.Lock()
	defer c.mu.Unlock()
	want := req.GetNetworkLoadBalancer()
	var vpc string
	return start(c, "CreateNetworkLoadBalancer", req, req.GetRequestId(), func() error {
		if _, err := regionParent(req.GetParent()); err != nil {
			return err
		}
		region := segment(req.GetParent(), "regions")
		scheme := want.GetScheme()
		if scheme != networkv1beta1.NetworkLoadBalancer_INTERNET_FACING && scheme != networkv1beta1.NetworkLoadBalancer_INTERNAL {
			return APIError("BAD_REQUEST", "scheme is required")
		}
		if len(want.GetZonalParts()) == 0 {
			return APIError("BAD_REQUEST", "at least one zonal part is required")
		}
		zones := map[string]bool{}
		for _, part := range want.GetZonalParts() {
			subnet, ok := c.subnets[relative(part.GetSubnet())]
			if !ok {
				return APIError("NOT_FOUND", "subnet %s not found", part.GetSubnet())
			}
			zone := segment(subnet.GetName(), "zones")
			if c.regionOf(zone) != region {
				return APIError("BAD_REQUEST", "subnet %s is not in region %s", part.GetSubnet(), region)
			}
			if zones[zone] {
				return APIError("BAD_REQUEST", "more than one zonal part in zone %s", zone)
			}
			zones[zone] = true
			if vpc == "" {
				vpc = subnet.GetVpc()
			} else if vpc != subnet.GetVpc() {
				return APIError("BAD_REQUEST", "the zonal parts' subnets are in more than one VPC")
			}
			switch scheme {
			case networkv1beta1.NetworkLoadBalancer_INTERNET_FACING:
				fipName := relative(part.GetFloatingIp())
				fip, ok := c.floatingIPs[fipName]
				if !ok {
					return APIError("NOT_FOUND", "floating IP %s not found", part.GetFloatingIp())
				}
				if segment(fipName, "zones") != zone {
					return APIError("BAD_REQUEST", "floating IP %s is not in zone %s", part.GetFloatingIp(), zone)
				}
				if fip.GetNetworkInterface() != "" || c.holder(fipName) != "" {
					return APIError("FAILED_PRECONDITION", "floating IP %s is in use", part.GetFloatingIp())
				}
			case networkv1beta1.NetworkLoadBalancer_INTERNAL:
				if part.GetFloatingIp() != "" {
					return APIError("BAD_REQUEST", "an internal zonal part takes no floating IP")
				}
			}
		}
		return nil
	}, func() (*networkv1beta1.NetworkLoadBalancer, error) {
		id := c.newID("nlb")
		state := networkv1beta1.NetworkLoadBalancer_ACTIVE
		if c.Provisioning {
			state = networkv1beta1.NetworkLoadBalancer_PROVISIONING
		}
		lb := &networkv1beta1.NetworkLoadBalancer{
			Name:    req.GetParent() + "/networkLoadBalancers/" + id,
			Scheme:  want.GetScheme(),
			Vpc:     vpc,
			DnsName: id + ".lb.example.test",
			State:   state,
			Tags:    maps.Clone(want.GetTags()),
		}
		for _, part := range want.GetZonalParts() {
			p := &networkv1beta1.ZonalPart{Subnet: part.GetSubnet(), FloatingIp: part.GetFloatingIp(), State: state}
			if p.FloatingIp != "" {
				p.Address = c.floatingIPs[relative(p.FloatingIp)].GetAddress()
			} else {
				c.ids++
				p.Address = fmt.Sprintf("10.255.0.%d", c.ids)
			}
			lb.ZonalParts = append(lb.ZonalParts, p)
		}
		c.loadBalancers[lb.GetName()] = lb
		return proto.Clone(lb).(*networkv1beta1.NetworkLoadBalancer), nil
	})
}

// DeleteNetworkLoadBalancer deletes a network load balancer with its
// listeners; its floating IPs stay.
func (l loadBalancers) DeleteNetworkLoadBalancer(_ context.Context, req *networkv1beta1.DeleteNetworkLoadBalancerRequest) (cloud.Operation[*emptypb.Empty], error) {
	c := l.c
	c.mu.Lock()
	defer c.mu.Unlock()
	name := relative(req.GetName())
	return start(c, "DeleteNetworkLoadBalancer", req, req.GetRequestId(), func() error {
		if _, ok := c.loadBalancers[name]; !ok {
			return APIError("NOT_FOUND", "network load balancer %s not found", name)
		}
		return nil
	}, func() (*emptypb.Empty, error) {
		delete(c.loadBalancers, name)
		for n := range c.listeners {
			if strings.HasPrefix(n, name+"/listeners/") {
				delete(c.listeners, n)
			}
		}
		return &emptypb.Empty{}, nil
	})
}

type listeners struct{ c *Cloud }

func (l listeners) GetListener(_ context.Context, req *networkv1beta1.GetListenerRequest) (*networkv1beta1.Listener, error) {
	return get(l.c, "GetListener", "listener", req.GetName(), l.c.listeners)
}

func (l listeners) AllListeners(_ context.Context, req *networkv1beta1.ListListenersRequest) iter.Seq2[*networkv1beta1.Listener, error] {
	return list(l.c, "ListListeners", l.c.listeners, func() (string, error) {
		if _, ok := l.c.loadBalancers[req.GetParent()]; !ok {
			return "", APIError("NOT_FOUND", "network load balancer %s not found", req.GetParent())
		}
		return req.GetParent() + "/listeners/", nil
	})
}

// checkListener checks that a listener of protocol may forward to the
// target group tg on the load balancer lb.
func (c *Cloud) checkListener(lb string, protocol networkv1beta1.Listener_Protocol, tg string) error {
	group, ok := c.targetGroups[relative(tg)]
	if !ok {
		return APIError("NOT_FOUND", "target group %s not found", tg)
	}
	if group.GetProtocol().String() != protocol.String() {
		return APIError("BAD_REQUEST", "target group %s is %s, the listener %s", tg, group.GetProtocol(), protocol)
	}
	if group.GetVpc() != c.loadBalancers[lb].GetVpc() {
		return APIError("BAD_REQUEST", "target group %s is not in the load balancer's VPC", tg)
	}
	return nil
}

// CreateListener refuses a second listener of the same protocol and port.
func (l listeners) CreateListener(_ context.Context, req *networkv1beta1.CreateListenerRequest) (cloud.Operation[*networkv1beta1.Listener], error) {
	c := l.c
	c.mu.Lock()
	defer c.mu.Unlock()
	want := req.GetListener()
	lb := relative(req.GetParent())
	return start(c, "CreateListener", req, req.GetRequestId(), func() error {
		if _, ok := c.loadBalancers[lb]; !ok {
			return APIError("NOT_FOUND", "network load balancer %s not found", req.GetParent())
		}
		if want.GetPort() < 1 || want.GetPort() > 65535 {
			return APIError("BAD_REQUEST", "port %d is out of range", want.GetPort())
		}
		for n, other := range c.listeners {
			if strings.HasPrefix(n, lb+"/listeners/") && other.GetProtocol() == want.GetProtocol() && other.GetPort() == want.GetPort() {
				return APIError("ALREADY_EXISTS", "a listener of %s port %d exists", want.GetProtocol(), want.GetPort())
			}
		}
		return c.checkListener(lb, want.GetProtocol(), want.GetTargetGroup())
	}, func() (*networkv1beta1.Listener, error) {
		ln := &networkv1beta1.Listener{
			Name:        lb + "/listeners/" + c.newID("lst"),
			Protocol:    want.GetProtocol(),
			Port:        want.GetPort(),
			TargetGroup: want.GetTargetGroup(),
			Tags:        maps.Clone(want.GetTags()),
		}
		c.listeners[ln.GetName()] = ln
		return proto.Clone(ln).(*networkv1beta1.Listener), nil
	})
}

// UpdateListener changes a listener's target group or tags.
func (l listeners) UpdateListener(_ context.Context, req *networkv1beta1.UpdateListenerRequest) (cloud.Operation[*networkv1beta1.Listener], error) {
	c := l.c
	c.mu.Lock()
	defer c.mu.Unlock()
	want := req.GetListener()
	name := relative(want.GetName())
	return start(c, "UpdateListener", req, req.GetRequestId(), func() error {
		ln, ok := c.listeners[name]
		if !ok {
			return APIError("NOT_FOUND", "listener %s not found", name)
		}
		for _, path := range req.GetUpdateMask().GetPaths() {
			switch path {
			case "target_group":
				lb, _, _ := strings.Cut(name, "/listeners/")
				if err := c.checkListener(lb, ln.GetProtocol(), want.GetTargetGroup()); err != nil {
					return err
				}
			case "tags":
			default:
				return APIError("BAD_REQUEST", "a listener's %s doesn't change", path)
			}
		}
		return nil
	}, func() (*networkv1beta1.Listener, error) {
		ln := c.listeners[name]
		for _, path := range req.GetUpdateMask().GetPaths() {
			switch path {
			case "target_group":
				ln.TargetGroup = want.GetTargetGroup()
			case "tags":
				ln.Tags = maps.Clone(want.GetTags())
			}
		}
		return proto.Clone(ln).(*networkv1beta1.Listener), nil
	})
}

func (l listeners) DeleteListener(_ context.Context, req *networkv1beta1.DeleteListenerRequest) (cloud.Operation[*emptypb.Empty], error) {
	c := l.c
	c.mu.Lock()
	defer c.mu.Unlock()
	name := relative(req.GetName())
	return start(c, "DeleteListener", req, req.GetRequestId(), func() error {
		if _, ok := c.listeners[name]; !ok {
			return APIError("NOT_FOUND", "listener %s not found", name)
		}
		return nil
	}, func() (*emptypb.Empty, error) {
		delete(c.listeners, name)
		return &emptypb.Empty{}, nil
	})
}

type targetGroups struct{ c *Cloud }

func (t targetGroups) GetTargetGroup(_ context.Context, req *networkv1beta1.GetTargetGroupRequest) (*networkv1beta1.TargetGroup, error) {
	return get(t.c, "GetTargetGroup", "target group", req.GetName(), t.c.targetGroups)
}

func (t targetGroups) AllTargetGroups(_ context.Context, req *networkv1beta1.ListTargetGroupsRequest) iter.Seq2[*networkv1beta1.TargetGroup, error] {
	return list(t.c, "ListTargetGroups", t.c.targetGroups, func() (string, error) {
		prefix, err := regionParent(req.GetParent())
		return prefix + "targetGroups/", err
	})
}

// checkTargetGroup checks what the API checks of a target group's
// changeable fields.
func checkTargetGroup(tg *networkv1beta1.TargetGroup) error {
	if tg.GetPort() < 1 || tg.GetPort() > 65535 {
		return APIError("BAD_REQUEST", "port %d is out of range", tg.GetPort())
	}
	if n := len(tg.GetTargetSelector()); n < 1 || n > 10 {
		return APIError("BAD_REQUEST", "the target selector has %d pairs, not 1 to 10", n)
	}
	if hc := tg.GetHealthCheck(); hc != nil && hc.GetProtocol() != networkv1beta1.HealthCheck_HTTP && hc.GetPath() != "" {
		return APIError("BAD_REQUEST", "a TCP health check takes no path")
	}
	return nil
}

func (t targetGroups) CreateTargetGroup(_ context.Context, req *networkv1beta1.CreateTargetGroupRequest) (cloud.Operation[*networkv1beta1.TargetGroup], error) {
	c := t.c
	c.mu.Lock()
	defer c.mu.Unlock()
	want := req.GetTargetGroup()
	return start(c, "CreateTargetGroup", req, req.GetRequestId(), func() error {
		if _, err := regionParent(req.GetParent()); err != nil {
			return err
		}
		if !strings.HasPrefix(want.GetVpc(), networkHost) {
			return APIError("BAD_REQUEST", "vpc %q is not a full name", want.GetVpc())
		}
		if want.GetProtocol() != networkv1beta1.TargetGroup_TCP && want.GetProtocol() != networkv1beta1.TargetGroup_UDP {
			return APIError("BAD_REQUEST", "protocol is required")
		}
		return checkTargetGroup(want)
	}, func() (*networkv1beta1.TargetGroup, error) {
		tg := proto.Clone(want).(*networkv1beta1.TargetGroup)
		tg.Name = req.GetParent() + "/targetGroups/" + c.newID("tg")
		c.targetGroups[tg.GetName()] = tg
		return proto.Clone(tg).(*networkv1beta1.TargetGroup), nil
	})
}

func (t targetGroups) UpdateTargetGroup(_ context.Context, req *networkv1beta1.UpdateTargetGroupRequest) (cloud.Operation[*networkv1beta1.TargetGroup], error) {
	c := t.c
	c.mu.Lock()
	defer c.mu.Unlock()
	want := req.GetTargetGroup()
	name := relative(want.GetName())
	merged := func() (*networkv1beta1.TargetGroup, error) {
		tg, ok := c.targetGroups[name]
		if !ok {
			return nil, APIError("NOT_FOUND", "target group %s not found", name)
		}
		tg = proto.Clone(tg).(*networkv1beta1.TargetGroup)
		for _, path := range req.GetUpdateMask().GetPaths() {
			switch path {
			case "port":
				tg.Port = want.GetPort()
			case "health_check":
				tg.HealthCheck = want.GetHealthCheck()
			case "target_selector":
				tg.TargetSelector = maps.Clone(want.GetTargetSelector())
			case "tags":
				tg.Tags = maps.Clone(want.GetTags())
			default:
				return nil, APIError("BAD_REQUEST", "a target group's %s doesn't change", path)
			}
		}
		return tg, checkTargetGroup(tg)
	}
	return start(c, "UpdateTargetGroup", req, req.GetRequestId(), func() error {
		_, err := merged()
		return err
	}, func() (*networkv1beta1.TargetGroup, error) {
		tg, err := merged()
		if err != nil {
			return nil, err
		}
		c.targetGroups[name] = tg
		return proto.Clone(tg).(*networkv1beta1.TargetGroup), nil
	})
}

// DeleteTargetGroup refuses a target group a listener forwards to.
func (t targetGroups) DeleteTargetGroup(_ context.Context, req *networkv1beta1.DeleteTargetGroupRequest) (cloud.Operation[*emptypb.Empty], error) {
	c := t.c
	c.mu.Lock()
	defer c.mu.Unlock()
	name := relative(req.GetName())
	return start(c, "DeleteTargetGroup", req, req.GetRequestId(), func() error {
		if _, ok := c.targetGroups[name]; !ok {
			return APIError("NOT_FOUND", "target group %s not found", name)
		}
		for _, ln := range c.listeners {
			if relative(ln.GetTargetGroup()) == name {
				return APIError("FAILED_PRECONDITION", "listener %s forwards to target group %s", ln.GetName(), name)
			}
		}
		return nil
	}, func() (*emptypb.Empty, error) {
		delete(c.targetGroups, name)
		return &emptypb.Empty{}, nil
	})
}
