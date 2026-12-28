package provider

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/origincloudhq/cloud-provider-origincloud/internal/cloud/fake"
	networkv1beta1 "go.origincloud.eu/sdk/network/v1beta1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/cloud-provider/api"
)

// services records what the provider tells a Service's owner.
type services struct {
	events      []string
	annotations map[string]string
}

func (s *services) Warn(_ *v1.Service, reason, message string) {
	s.events = append(s.events, reason+": "+message)
}

func (s *services) Annotate(_ context.Context, _ *v1.Service, key, value string) error {
	if s.annotations == nil {
		s.annotations = map[string]string{}
	}
	s.annotations[key] = value
	return nil
}

func (s *services) reasons() []string {
	var reasons []string
	for _, e := range s.events {
		reason, _, _ := strings.Cut(e, ":")
		reasons = append(reasons, reason)
	}
	return reasons
}

const vpc = "//network.origincloudapis.eu/projects/" + project + "/regions/eu-central1/vpcs/vpc-1"

func subnetName(zone, id string) string {
	return "projects/" + project + "/zones/" + zone + "/subnets/" + id
}

const (
	vpcRange       = "10.0.0.0/16"
	testClusterUID = "11111111-2222-3333-4444-555555555555"
)

// clusterUID is an Identity of one UID.
type clusterUID string

func (u clusterUID) ClusterUID(context.Context) (string, error) { return string(u), nil }

// lbWorld is a provider over a fake with subnets subnet-a and subnet-a2 in
// az1 and subnet-b in az2, all in vpc-1.
type lbWorld struct {
	t   *testing.T
	p   *Provider
	f   *fake.Cloud
	svc *services
}

func newLBWorld(t *testing.T) *lbWorld {
	t.Helper()
	f := fake.New()
	svcs := &services{}
	p, err := New(Config{Cloud: f.Cloud(), Project: project, ClusterName: cluster, Services: svcs, Nodes: &nodeList{}, Identity: clusterUID(testClusterUID)})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range [][2]string{{az1, "subnet-a"}, {az1, "subnet-a2"}, {az2, "subnet-b"}} {
		f.PutSubnet(&networkv1beta1.Subnet{Name: subnetName(s[0], s[1]), Vpc: vpc})
	}
	f.PutVpc(&networkv1beta1.Vpc{Name: relativeName(vpc), Ipv4CidrBlock: vpcRange})
	return &lbWorld{t: t, p: p, f: f, svc: svcs}
}

// node adds a running instance in zone whose boot interface is in subnet,
// and returns its node.
func (w *lbWorld) node(name, zone, subnet string) *v1.Node {
	inst := instance(zone, "i-"+name, [2]string{"10.0.0.1", ""})
	inst.Tags["team"] = "web"
	w.f.PutInstance(inst)
	w.f.PutNetworkInterface(&networkv1beta1.NetworkInterface{
		Name:   relativeName(inst.GetNetworkInterfaces()[0]),
		Subnet: networkHost + subnetName(zone, subnet),
	})
	return node(name, InstanceName{Project: project, Zone: zone, Instance: "i-" + name}.ProviderID())
}

func (w *lbWorld) instanceTags(nodeName, zone string) map[string]string {
	return w.f.Instance(instanceName(zone, "i-"+nodeName)).GetTags()
}

func (w *lbWorld) ensure(svc *v1.Service, nodes ...*v1.Node) *v1.LoadBalancerStatus {
	w.t.Helper()
	status, err := w.p.EnsureLoadBalancer(context.Background(), cluster, svc, nodes)
	if err != nil {
		w.t.Fatalf("EnsureLoadBalancer: %v", err)
	}
	w.checkWaited()
	return status
}

func (w *lbWorld) checkWaited() {
	w.t.Helper()
	if n := w.f.Unwaited(); n != 0 {
		w.t.Fatalf("%d operations weren't waited on", n)
	}
}

func (w *lbWorld) onlyLB() *networkv1beta1.NetworkLoadBalancer {
	w.t.Helper()
	lbs := w.f.LoadBalancers()
	if len(lbs) != 1 {
		w.t.Fatalf("%d load balancers, want 1: %v", len(lbs), lbs)
	}
	return lbs[0]
}

func service(uid string, ports ...v1.ServicePort) *v1.Service {
	return &v1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "web", UID: types.UID(uid), Annotations: map[string]string{}},
		Spec: v1.ServiceSpec{
			Type:                  v1.ServiceTypeLoadBalancer,
			ExternalTrafficPolicy: v1.ServiceExternalTrafficPolicyCluster,
			Ports:                 ports,
		},
	}
}

func tcp(name string, port, nodePort int32) v1.ServicePort {
	return v1.ServicePort{Name: name, Protocol: v1.ProtocolTCP, Port: port, NodePort: nodePort}
}

func udp(name string, port, nodePort int32) v1.ServicePort {
	return v1.ServicePort{Name: name, Protocol: v1.ProtocolUDP, Port: port, NodePort: nodePort}
}

func ingressIPs(s *v1.LoadBalancerStatus) []string {
	var ips []string
	for _, in := range s.Ingress {
		ips = append(ips, in.IP)
	}
	return ips
}

func wantOwned(t *testing.T, what string, tags map[string]string, uid, name string) {
	t.Helper()
	if tags[TagCluster] != cluster || tags[TagServiceUID] != uid || tags[tagName] != name {
		t.Errorf("%s tags = %v, want cluster %s, service UID %s, name %s", what, tags, cluster, uid, name)
	}
}

func TestEnsureCreatesAnInternetFacingLoadBalancerInOneZone(t *testing.T) {
	w := newLBWorld(t)
	n := w.node("node-a1", az1, "subnet-a")
	svc := service("uid-1", tcp("http", 80, 30080))

	status := w.ensure(svc, n)

	lb := w.onlyLB()
	if lb.GetScheme() != networkv1beta1.NetworkLoadBalancer_INTERNET_FACING || !strings.HasPrefix(lb.GetName(), "projects/"+project+"/regions/eu-central1/") {
		t.Errorf("load balancer = %v", lb)
	}
	wantOwned(t, "load balancer", lb.GetTags(), "uid-1", "prod-eu/shop/web")
	if len(lb.GetZonalParts()) != 1 || lb.GetZonalParts()[0].GetSubnet() != networkHost+subnetName(az1, "subnet-a") {
		t.Fatalf("zonal parts = %v", lb.GetZonalParts())
	}
	fips := w.f.FloatingIPs()
	if len(fips) != 1 || lb.GetZonalParts()[0].GetFloatingIp() != networkHost+fips[0].GetName() || !strings.Contains(fips[0].GetName(), "/zones/"+az1+"/") {
		t.Fatalf("floating IPs = %v, part = %v", fips, lb.GetZonalParts()[0])
	}
	wantOwned(t, "floating IP", fips[0].GetTags(), "uid-1", "prod-eu/shop/web")
	if got := ingressIPs(status); !reflect.DeepEqual(got, []string{fips[0].GetAddress()}) {
		t.Errorf("ingress = %v, want the floating IP's address %s", got, fips[0].GetAddress())
	}

	tgs := w.f.TargetGroups()
	if len(tgs) != 1 {
		t.Fatalf("target groups = %v", tgs)
	}
	tg := tgs[0]
	if tg.GetProtocol() != networkv1beta1.TargetGroup_TCP || tg.GetPort() != 30080 || tg.GetVpc() != vpc ||
		!maps.Equal(tg.GetTargetSelector(), map[string]string{TagLBMember: cluster}) || tg.GetTags()[TagServicePort] != "TCP-80" {
		t.Errorf("target group = %v", tg)
	}
	wantOwned(t, "target group", tg.GetTags(), "uid-1", "prod-eu/shop/web-http")
	lns := w.f.Listeners()
	if len(lns) != 1 || lns[0].GetProtocol() != networkv1beta1.Listener_TCP || lns[0].GetPort() != 80 || lns[0].GetTargetGroup() != networkHost+tg.GetName() {
		t.Fatalf("listeners = %v", lns)
	}
	wantOwned(t, "listener", lns[0].GetTags(), "uid-1", "prod-eu/shop/web-http")

	if got := w.instanceTags("node-a1", az1); got[TagLBMember] != cluster || got["team"] != "web" {
		t.Errorf("instance tags = %v, want %s=%s beside its own", got, TagLBMember, cluster)
	}
	if got := w.svc.annotations[AnnotationDNSName]; got != lb.GetDnsName() || got == "" {
		t.Errorf("dns-name annotation = %q, want %q", got, lb.GetDnsName())
	}
	if len(w.svc.events) != 0 {
		t.Errorf("events = %v", w.svc.events)
	}

	// A second pass changes nothing.
	before := len(w.f.Requests)
	w.ensure(svc, n)
	if after := w.f.Requests[before:]; len(after) != 0 {
		t.Errorf("a second pass asked for %v", after)
	}
}

func TestEnsureCreatesAPartPerZoneInTheFirstNodesSubnet(t *testing.T) {
	w := newLBWorld(t)
	// node-b1 is in az2; in az1, node-a1 comes first by name, so its
	// subnet is the part's, not node-a2's.
	nodes := []*v1.Node{
		w.node("node-b1", az2, "subnet-b"),
		w.node("node-a2", az1, "subnet-a2"),
		w.node("node-a1", az1, "subnet-a"),
	}
	status := w.ensure(service("uid-1", tcp("", 443, 30443)), nodes...)

	lb := w.onlyLB()
	var subnets []string
	for _, part := range lb.GetZonalParts() {
		subnets = append(subnets, relativeName(part.GetSubnet()))
	}
	if want := []string{subnetName(az1, "subnet-a"), subnetName(az2, "subnet-b")}; !reflect.DeepEqual(subnets, want) {
		t.Errorf("subnets = %v, want %v", subnets, want)
	}
	if len(w.f.FloatingIPs()) != 2 {
		t.Errorf("floating IPs = %v, want one per zone", w.f.FloatingIPs())
	}
	var want []string
	for _, part := range lb.GetZonalParts() {
		want = append(want, part.GetAddress())
	}
	if got := ingressIPs(status); len(got) != 2 || !reflect.DeepEqual(got, want) {
		t.Errorf("ingress = %v, want %v, by zone", got, want)
	}
	if name := w.f.TargetGroups()[0].GetTags()[tagName]; name != "prod-eu/shop/web-443" {
		t.Errorf("an unnamed port's target group is named %q", name)
	}
	for _, n := range []string{"node-a1", "node-a2"} {
		if w.instanceTags(n, az1)[TagLBMember] != cluster {
			t.Errorf("%s isn't a member", n)
		}
	}
}

func TestEnsureCreatesAnInternalLoadBalancer(t *testing.T) {
	w := newLBWorld(t)
	svc := service("uid-1", tcp("http", 80, 30080))
	svc.Annotations[AnnotationInternal] = "true"

	status := w.ensure(svc, w.node("node-a1", az1, "subnet-a"))

	lb := w.onlyLB()
	if lb.GetScheme() != networkv1beta1.NetworkLoadBalancer_INTERNAL || lb.GetZonalParts()[0].GetFloatingIp() != "" {
		t.Errorf("load balancer = %v", lb)
	}
	if len(w.f.FloatingIPs()) != 0 {
		t.Errorf("floating IPs = %v, want none", w.f.FloatingIPs())
	}
	if got := ingressIPs(status); len(got) != 1 || !strings.HasPrefix(got[0], "10.255.") {
		t.Errorf("ingress = %v, want the subnet address", got)
	}
}

func TestEnsureTakesTheSubnetsAnnotation(t *testing.T) {
	w := newLBWorld(t)
	svc := service("uid-1", tcp("http", 80, 30080))
	svc.Annotations[AnnotationSubnets] = networkHost + subnetName(az1, "subnet-a2")

	w.ensure(svc, w.node("node-a1", az1, "subnet-a"), w.node("node-b1", az2, "subnet-b"))

	lb := w.onlyLB()
	if len(lb.GetZonalParts()) != 1 || lb.GetZonalParts()[0].GetSubnet() != networkHost+subnetName(az1, "subnet-a2") {
		t.Errorf("zonal parts = %v, want the annotation's subnet only", lb.GetZonalParts())
	}
	// node-b1 is in a zone without a part.
	if got := w.svc.reasons(); !reflect.DeepEqual(got, []string{EventZoneWithoutPart}) {
		t.Errorf("events = %v", w.svc.events)
	}
}

func TestEnsureTakesTheFloatingIPsAnnotationAndDeleteKeepsThem(t *testing.T) {
	w := newLBWorld(t)
	mine := floatingIP(az1, "fip-mine", "198.51.100.7", "")
	w.f.PutFloatingIP(mine)
	svc := service("uid-1", tcp("http", 80, 30080))
	svc.Annotations[AnnotationFloatingIPs] = networkHost + mine.GetName()

	status := w.ensure(svc, w.node("node-a1", az1, "subnet-a"))

	if got := w.onlyLB().GetZonalParts()[0].GetFloatingIp(); got != networkHost+mine.GetName() {
		t.Errorf("part's floating IP = %s", got)
	}
	if got := ingressIPs(status); !reflect.DeepEqual(got, []string{"198.51.100.7"}) {
		t.Errorf("ingress = %v", got)
	}
	if len(w.f.FloatingIPs()) != 1 || len(w.f.RequestsOf("CreateFloatingIp")) != 0 {
		t.Errorf("a floating IP was created: %v", w.f.FloatingIPs())
	}

	if err := w.p.EnsureLoadBalancerDeleted(context.Background(), cluster, svc); err != nil {
		t.Fatal(err)
	}
	w.checkWaited()
	if fips := w.f.FloatingIPs(); len(fips) != 1 || fips[0].GetName() != mine.GetName() {
		t.Errorf("floating IPs after delete = %v, want the named one kept", fips)
	}
}

func TestTheFloatingIPsAnnotationNeedsOnePerZone(t *testing.T) {
	w := newLBWorld(t)
	mine := floatingIP(az1, "fip-mine", "198.51.100.7", "")
	w.f.PutFloatingIP(mine)
	svc := service("uid-1", tcp("http", 80, 30080))
	svc.Annotations[AnnotationFloatingIPs] = networkHost + mine.GetName()

	_, err := w.p.EnsureLoadBalancer(context.Background(), cluster, svc, []*v1.Node{w.node("node-a1", az1, "subnet-a"), w.node("node-b1", az2, "subnet-b")})
	if err == nil || !strings.Contains(err.Error(), az2) {
		t.Fatalf("err = %v, want one naming %s", err, az2)
	}
	if len(w.f.LoadBalancers()) != 0 {
		t.Error("a load balancer was created")
	}
}

func TestARetriedCreateMakesNothingTwice(t *testing.T) {
	t.Run("found by tag", func(t *testing.T) {
		w := newLBWorld(t)
		n := w.node("node-a1", az1, "subnet-a")
		svc := service("uid-1", tcp("http", 80, 30080), udp("dns", 53, 30053))
		// The load balancer is created, but the answer is lost; then the
		// second listener fails.
		lost := map[string]bool{"WaitCreateNetworkLoadBalancer": true, "CreateListener": true}
		w.f.Fail = func(kind string) error {
			if lost[kind] {
				delete(lost, kind)
				return fake.APIError("SERVICE_UNAVAILABLE", "connection reset")
			}
			return nil
		}
		for range 3 {
			_, _ = w.p.EnsureLoadBalancer(context.Background(), cluster, svc, []*v1.Node{n})
		}
		w.ensure(svc, n)
		if len(w.f.LoadBalancers()) != 1 || len(w.f.FloatingIPs()) != 1 || len(w.f.TargetGroups()) != 2 || len(w.f.Listeners()) != 2 {
			t.Errorf("load balancers %d, floating IPs %d, target groups %d, listeners %d; want 1, 1, 2, 2",
				len(w.f.LoadBalancers()), len(w.f.FloatingIPs()), len(w.f.TargetGroups()), len(w.f.Listeners()))
		}
		if got := w.f.RequestsOf("CreateNetworkLoadBalancer"); len(got) != 1 {
			t.Errorf("CreateNetworkLoadBalancer was asked %d times; the load balancer is found by its tags", len(got))
		}
	})
	t.Run("same request id", func(t *testing.T) {
		w := newLBWorld(t)
		n := w.node("node-a1", az1, "subnet-a")
		svc := service("uid-1", tcp("http", 80, 30080))
		// Every create's answer is lost once, and lists lag behind: the
		// retry doesn't see what the first attempt created.
		lost := map[string]bool{}
		w.f.Fail = func(kind string) error {
			if strings.HasPrefix(kind, "WaitCreate") && !lost[kind] {
				lost[kind] = true
				return fake.APIError("SERVICE_UNAVAILABLE", "connection reset")
			}
			return nil
		}
		w.f.HideFromLists = func(string) bool { return true }
		for range 5 {
			_, _ = w.p.EnsureLoadBalancer(context.Background(), cluster, svc, []*v1.Node{n})
		}
		w.f.HideFromLists = nil
		w.ensure(svc, n)
		if len(w.f.LoadBalancers()) != 1 || len(w.f.FloatingIPs()) != 1 || len(w.f.TargetGroups()) != 1 || len(w.f.Listeners()) != 1 {
			t.Errorf("load balancers %d, floating IPs %d, target groups %d, listeners %d; want one each",
				len(w.f.LoadBalancers()), len(w.f.FloatingIPs()), len(w.f.TargetGroups()), len(w.f.Listeners()))
		}
		for _, kind := range []string{"CreateFloatingIp", "CreateNetworkLoadBalancer", "CreateTargetGroup", "CreateListener"} {
			ids := w.f.RequestsOf(kind)
			if len(ids) < 2 || slices.ContainsFunc(ids, func(id string) bool { return id != ids[0] }) {
				t.Errorf("%s request ids = %v, want the same one retried", kind, ids)
			}
		}
	})
}

func TestARequestIDIsDerivedFromTheServiceTheRoleAndTheRequest(t *testing.T) {
	req := &networkv1beta1.CreateTargetGroupRequest{Parent: "projects/p/regions/r", TargetGroup: &networkv1beta1.TargetGroup{Port: 30080}}
	id := requestID("uid-1", "target-group/TCP-80", req, "")
	req.RequestId = "something else"
	if requestID("uid-1", "target-group/TCP-80", req, "") != id {
		t.Error("the request id depends on the request id field")
	}
	other := &networkv1beta1.CreateTargetGroupRequest{Parent: "projects/p/regions/r", TargetGroup: &networkv1beta1.TargetGroup{Port: 30081}}
	for _, different := range []string{
		requestID("uid-2", "target-group/TCP-80", req, ""),
		requestID("uid-1", "target-group/TCP-81", req, ""),
		requestID("uid-1", "target-group/TCP-80", other, ""),
		requestID("uid-1", "target-group/TCP-80", req, "projects/p/regions/r/targetGroups/tg-1"),
	} {
		if different == id {
			t.Error("two different creates share a request id")
		}
	}
}

func TestAPortRemovedAndAddedAgainGetsNewResources(t *testing.T) {
	// The API answers a repeated request id with the first result for a
	// day, even once that resource is deleted.
	w := newLBWorld(t)
	n := w.node("node-a1", az1, "subnet-a")
	w.ensure(service("uid-1", tcp("http", 80, 30080), tcp("admin", 81, 30081)), n)
	w.ensure(service("uid-1", tcp("http", 80, 30080)), n)
	if len(w.f.TargetGroups()) != 1 || len(w.f.Listeners()) != 1 {
		t.Fatalf("after removing a port: %d target groups, %d listeners", len(w.f.TargetGroups()), len(w.f.Listeners()))
	}
	w.ensure(service("uid-1", tcp("http", 80, 30080), tcp("admin", 81, 30081)), n)
	if len(w.f.TargetGroups()) != 2 || len(w.f.Listeners()) != 2 {
		t.Fatalf("after adding it again: %d target groups, %d listeners, want 2 each", len(w.f.TargetGroups()), len(w.f.Listeners()))
	}
}

func TestANodePortChangeUpdatesTheTargetGroupInPlace(t *testing.T) {
	w := newLBWorld(t)
	n := w.node("node-a1", az1, "subnet-a")
	w.ensure(service("uid-1", tcp("http", 80, 30080)), n)
	tg, ln := w.f.TargetGroups()[0], w.f.Listeners()[0]

	w.ensure(service("uid-1", tcp("http", 80, 31080)), n)

	tgs, lns := w.f.TargetGroups(), w.f.Listeners()
	if len(tgs) != 1 || tgs[0].GetName() != tg.GetName() || tgs[0].GetPort() != 31080 || tgs[0].GetHealthCheck().GetPort() != 31080 {
		t.Errorf("target groups = %v, want %s on port 31080", tgs, tg.GetName())
	}
	if len(lns) != 1 || lns[0].GetName() != ln.GetName() {
		t.Errorf("listeners = %v, want %s kept", lns, ln.GetName())
	}
	if got := w.f.RequestsOf("CreateTargetGroup"); len(got) != 1 {
		t.Errorf("CreateTargetGroup asked %d times", len(got))
	}
}

func TestAProtocolChangeReplacesTheTargetGroupAndTheListener(t *testing.T) {
	w := newLBWorld(t)
	n := w.node("node-a1", az1, "subnet-a")
	w.ensure(service("uid-1", tcp("dns", 53, 30053)), n)
	oldTG, oldLn := w.f.TargetGroups()[0], w.f.Listeners()[0]

	w.ensure(service("uid-1", udp("dns", 53, 30053)), n)

	tgs, lns := w.f.TargetGroups(), w.f.Listeners()
	if len(tgs) != 1 || tgs[0].GetName() == oldTG.GetName() || tgs[0].GetProtocol() != networkv1beta1.TargetGroup_UDP {
		t.Errorf("target groups = %v, want a new UDP one", tgs)
	}
	if len(lns) != 1 || lns[0].GetName() == oldLn.GetName() || lns[0].GetProtocol() != networkv1beta1.Listener_UDP || lns[0].GetTargetGroup() != networkHost+tgs[0].GetName() {
		t.Errorf("listeners = %v, want a new UDP one", lns)
	}
}

func TestMixedProtocolsOnOnePort(t *testing.T) {
	w := newLBWorld(t)
	w.ensure(service("uid-1", tcp("dns-tcp", 53, 30053), udp("dns-udp", 53, 30054)), w.node("node-a1", az1, "subnet-a"))
	if len(w.f.TargetGroups()) != 2 || len(w.f.Listeners()) != 2 {
		t.Errorf("%d target groups, %d listeners, want 2 each", len(w.f.TargetGroups()), len(w.f.Listeners()))
	}
}

func TestTheHealthCheck(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy v1.ServiceExternalTrafficPolicy
		port   v1.ServicePort
		want   *networkv1beta1.HealthCheck
	}{
		{"Local", v1.ServiceExternalTrafficPolicyLocal, tcp("http", 80, 30080), &networkv1beta1.HealthCheck{Protocol: networkv1beta1.HealthCheck_HTTP, Port: 32000, Path: "/healthz"}},
		{"Local UDP", v1.ServiceExternalTrafficPolicyLocal, udp("dns", 53, 30053), &networkv1beta1.HealthCheck{Protocol: networkv1beta1.HealthCheck_HTTP, Port: 32000, Path: "/healthz"}},
		{"Cluster TCP", v1.ServiceExternalTrafficPolicyCluster, tcp("http", 80, 30080), &networkv1beta1.HealthCheck{Protocol: networkv1beta1.HealthCheck_TCP, Port: 30080}},
		{"Cluster UDP", v1.ServiceExternalTrafficPolicyCluster, udp("dns", 53, 30053), &networkv1beta1.HealthCheck{Protocol: networkv1beta1.HealthCheck_HTTP, Port: 10256, Path: "/healthz"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newLBWorld(t)
			svc := service("uid-1", tc.port)
			svc.Spec.ExternalTrafficPolicy = tc.policy
			if tc.policy == v1.ServiceExternalTrafficPolicyLocal {
				svc.Spec.HealthCheckNodePort = 32000
			}
			w.ensure(svc, w.node("node-a1", az1, "subnet-a"))
			if got := w.f.TargetGroups()[0].GetHealthCheck(); !sameHealthCheck(got, tc.want) {
				t.Errorf("health check = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNodeSetChangesMoveTheMemberTag(t *testing.T) {
	w := newLBWorld(t)
	a1, a2, b1 := w.node("node-a1", az1, "subnet-a"), w.node("node-a2", az1, "subnet-a"), w.node("node-b1", az2, "subnet-b")
	svc := service("uid-1", tcp("http", 80, 30080))
	w.ensure(svc, a1, a2, b1)

	member := func(name, zone string) bool { return w.instanceTags(name, zone)[TagLBMember] == cluster }
	update := func(nodes ...*v1.Node) {
		t.Helper()
		if err := w.p.UpdateLoadBalancer(context.Background(), cluster, svc, nodes); err != nil {
			t.Fatal(err)
		}
		w.checkWaited()
	}

	update(a1, b1)
	if member("node-a2", az1) || !member("node-a1", az1) || !member("node-b1", az2) {
		t.Error("node-a2 left the set, but its instance keeps the tag, or another lost it")
	}
	if w.instanceTags("node-a2", az1)["team"] != "web" {
		t.Error("taking the member tag off took the instance's own tags")
	}

	excluded := b1.DeepCopy()
	excluded.Labels = map[string]string{v1.LabelNodeExcludeBalancers: ""}
	update(a1, excluded)
	if member("node-b1", az2) {
		t.Error("an excluded node's instance keeps the tag")
	}

	update(a1, a2, b1)
	if !member("node-a2", az1) || !member("node-b1", az2) {
		t.Error("nodes back in the set didn't get the tag")
	}
	// The target groups select the tag; they don't change.
	if got := w.f.RequestsOf("UpdateTargetGroup"); len(got) != 0 {
		t.Errorf("UpdateTargetGroup asked %d times", len(got))
	}
}

func TestANodeInAZoneWithoutAPartRaisesAnEventAndRecreatesNothing(t *testing.T) {
	w := newLBWorld(t)
	a1 := w.node("node-a1", az1, "subnet-a")
	svc := service("uid-1", tcp("http", 80, 30080))
	status := w.ensure(svc, a1)
	lb := w.onlyLB()

	b1 := w.node("node-b1", az2, "subnet-b")
	if err := w.p.UpdateLoadBalancer(context.Background(), cluster, svc, []*v1.Node{a1, b1}); err != nil {
		t.Fatal(err)
	}
	again := w.ensure(svc, a1, b1)

	if got := w.svc.reasons(); len(got) != 2 || got[0] != EventZoneWithoutPart || got[1] != EventZoneWithoutPart {
		t.Fatalf("events = %v", w.svc.events)
	}
	if !strings.Contains(w.svc.events[0], az2+" (node-b1)") {
		t.Errorf("event %q doesn't name the zone and the node", w.svc.events[0])
	}
	if now := w.onlyLB(); now.GetName() != lb.GetName() || len(now.GetZonalParts()) != 1 {
		t.Errorf("load balancer = %v, want %s unchanged", now, lb.GetName())
	}
	if !reflect.DeepEqual(ingressIPs(status), ingressIPs(again)) {
		t.Errorf("the address changed: %v, then %v", ingressIPs(status), ingressIPs(again))
	}
	if got := w.f.RequestsOf("CreateNetworkLoadBalancer"); len(got) != 1 {
		t.Errorf("CreateNetworkLoadBalancer asked %d times, want once", len(got))
	}
	// node-b1 is a target all the same: its instance has the tag.
	if w.instanceTags("node-b1", az2)[TagLBMember] != cluster {
		t.Error("node-b1 has no member tag")
	}
}

func TestAChangedSchemeRaisesAnEventAndRecreatesNothing(t *testing.T) {
	w := newLBWorld(t)
	n := w.node("node-a1", az1, "subnet-a")
	svc := service("uid-1", tcp("http", 80, 30080))
	w.ensure(svc, n)

	svc.Annotations[AnnotationInternal] = "true"
	w.ensure(svc, n)

	if got := w.svc.reasons(); !reflect.DeepEqual(got, []string{EventImmutable}) {
		t.Fatalf("events = %v", w.svc.events)
	}
	if lb := w.onlyLB(); lb.GetScheme() != networkv1beta1.NetworkLoadBalancer_INTERNET_FACING {
		t.Errorf("scheme = %v", lb.GetScheme())
	}
}

func TestUnsupportedServicesAreRefused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*v1.Service)
		want   string
	}{
		{"loadBalancerSourceRanges", func(s *v1.Service) { s.Spec.LoadBalancerSourceRanges = []string{"192.0.2.0/24"} }, "loadBalancerSourceRanges"},
		{"source ranges annotation", func(s *v1.Service) { s.Annotations[annotationSourceRanges] = "192.0.2.0/24" }, "loadBalancerSourceRanges"},
		{"loadBalancerIP", func(s *v1.Service) { s.Spec.LoadBalancerIP = "192.0.2.10" }, "loadBalancerIP"},
		{"SCTP", func(s *v1.Service) { s.Spec.Ports[0].Protocol = v1.ProtocolSCTP }, "SCTP"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newLBWorld(t)
			n := w.node("node-a1", az1, "subnet-a")
			svc := service("uid-1", tcp("http", 80, 30080))
			tc.change(svc)
			_, err := w.p.EnsureLoadBalancer(context.Background(), cluster, svc, []*v1.Node{n})
			var refused *refusedError
			if !errors.As(err, &refused) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want a refusal naming %s", err, tc.want)
			}
			if len(w.f.Requests) != 0 {
				t.Errorf("a refused Service changed %v", w.f.Requests)
			}
		})
	}
}

func TestARefusalTakesAwayTheListenersOfALoadBalancerThereIs(t *testing.T) {
	w := newLBWorld(t)
	n := w.node("node-a1", az1, "subnet-a")
	svc := service("uid-1", tcp("http", 80, 30080))
	status := w.ensure(svc, n)

	svc.Spec.LoadBalancerSourceRanges = []string{"192.0.2.0/24"}
	if _, err := w.p.EnsureLoadBalancer(context.Background(), cluster, svc, []*v1.Node{n}); err == nil {
		t.Fatal("refused nothing")
	}
	w.checkWaited()
	if len(w.f.Listeners()) != 0 {
		t.Errorf("listeners = %v, want none: the load balancer would admit every client", w.f.Listeners())
	}

	// Without the ranges it serves again, on the same address.
	svc.Spec.LoadBalancerSourceRanges = nil
	again := w.ensure(svc, n)
	if len(w.f.Listeners()) != 1 || !reflect.DeepEqual(ingressIPs(status), ingressIPs(again)) {
		t.Errorf("listeners = %v, ingress %v then %v", w.f.Listeners(), ingressIPs(status), ingressIPs(again))
	}
}

func TestEnsureWaitsForAProvisioningLoadBalancer(t *testing.T) {
	w := newLBWorld(t)
	w.f.Provisioning = true
	n := w.node("node-a1", az1, "subnet-a")
	svc := service("uid-1", tcp("http", 80, 30080))

	_, err := w.p.EnsureLoadBalancer(context.Background(), cluster, svc, []*v1.Node{n})
	var retry *api.RetryError
	if !errors.As(err, &retry) {
		t.Fatalf("err = %v, want a RetryError", err)
	}
	if len(w.f.Listeners()) != 1 || w.svc.annotations[AnnotationDNSName] != "" {
		t.Errorf("listeners = %v, annotations %v: want everything set up but the status", w.f.Listeners(), w.svc.annotations)
	}

	w.f.SetLoadBalancerState(w.onlyLB().GetName(), networkv1beta1.NetworkLoadBalancer_ACTIVE)
	if status := w.ensure(svc, n); len(status.Ingress) != 1 {
		t.Errorf("status = %v", status)
	}
}

func TestGetLoadBalancer(t *testing.T) {
	w := newLBWorld(t)
	svc := service("uid-1", tcp("http", 80, 30080))
	if _, exists, err := w.p.GetLoadBalancer(context.Background(), cluster, svc); err != nil || exists {
		t.Fatalf("before: exists %v, %v", exists, err)
	}
	want := w.ensure(svc, w.node("node-a1", az1, "subnet-a"))
	got, exists, err := w.p.GetLoadBalancer(context.Background(), cluster, svc)
	if err != nil || !exists || !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, %v, %v; want %v", got, exists, err, want)
	}
	// Another cluster's Service of the same UID has none.
	if _, exists, _ := w.p.GetLoadBalancer(context.Background(), "other", svc); exists {
		t.Error("found by another cluster's name")
	}
	if name := w.p.GetLoadBalancerName(context.Background(), cluster, svc); name != "prod-eu/shop/web" {
		t.Errorf("GetLoadBalancerName = %q", name)
	}
}

func TestDeleteRemovesEverythingInOrder(t *testing.T) {
	w := newLBWorld(t)
	a1, b1 := w.node("node-a1", az1, "subnet-a"), w.node("node-b1", az2, "subnet-b")
	web := service("uid-1", tcp("http", 80, 30080), udp("dns", 53, 30053))
	api := service("uid-2", tcp("http", 80, 30081))
	w.ensure(web, a1, b1)
	w.ensure(api, a1, b1)
	before := len(w.f.Requests)

	if err := w.p.EnsureLoadBalancerDeleted(context.Background(), cluster, web); err != nil {
		t.Fatal(err)
	}
	w.checkWaited()

	var order []string
	for _, r := range w.f.Requests[before:] {
		if len(order) == 0 || order[len(order)-1] != r.Kind {
			order = append(order, r.Kind)
		}
	}
	if want := []string{"DeleteListener", "DeleteTargetGroup", "DeleteNetworkLoadBalancer", "DeleteFloatingIp"}; !reflect.DeepEqual(order, want) {
		t.Errorf("order = %v, want %v", order, want)
	}
	for _, lb := range w.f.LoadBalancers() {
		if lb.GetTags()[TagServiceUID] != "uid-2" {
			t.Errorf("load balancer %s is left", lb.GetName())
		}
	}
	for _, tg := range w.f.TargetGroups() {
		if tg.GetTags()[TagServiceUID] != "uid-2" {
			t.Errorf("target group %s is left", tg.GetName())
		}
	}
	for _, ip := range w.f.FloatingIPs() {
		if ip.GetTags()[TagServiceUID] != "uid-2" {
			t.Errorf("floating IP %s is left", ip.GetName())
		}
	}
	// Another Service of the cluster is left: the nodes stay members.
	if w.instanceTags("node-a1", az1)[TagLBMember] != cluster {
		t.Error("the member tag went while a Service is left")
	}

	if err := w.p.EnsureLoadBalancerDeleted(context.Background(), cluster, api); err != nil {
		t.Fatal(err)
	}
	if n := len(w.f.LoadBalancers()) + len(w.f.TargetGroups()) + len(w.f.Listeners()) + len(w.f.FloatingIPs()); n != 0 {
		t.Errorf("%d resources left", n)
	}
	for _, n := range [][2]string{{"node-a1", az1}, {"node-b1", az2}} {
		if tags := w.instanceTags(n[0], n[1]); tags[TagLBMember] != "" || tags["team"] != "web" {
			t.Errorf("%s tags = %v, want the member tag gone and its own kept", n[0], tags)
		}
	}
	// Deleting what is gone is done.
	if err := w.p.EnsureLoadBalancerDeleted(context.Background(), cluster, api); err != nil {
		t.Errorf("deleting again: %v", err)
	}
}

func TestDeleteFinishesAHalfDeletedLoadBalancer(t *testing.T) {
	w := newLBWorld(t)
	svc := service("uid-1", tcp("http", 80, 30080))
	w.ensure(svc, w.node("node-a1", az1, "subnet-a"))

	// The target group's delete is applied but its answer is lost, and the
	// load balancer's delete fails.
	w.f.Fail = func(kind string) error {
		switch kind {
		case "WaitDeleteTargetGroup", "DeleteNetworkLoadBalancer":
			return fake.APIError("SERVICE_UNAVAILABLE", "try again")
		}
		return nil
	}
	if err := w.p.EnsureLoadBalancerDeleted(context.Background(), cluster, svc); err == nil {
		t.Fatal("no error")
	}
	if len(w.f.Listeners()) != 0 || len(w.f.TargetGroups()) != 0 || len(w.f.LoadBalancers()) != 1 {
		t.Fatalf("listeners %d, target groups %d, load balancers %d", len(w.f.Listeners()), len(w.f.TargetGroups()), len(w.f.LoadBalancers()))
	}
	w.f.Fail = func(kind string) error {
		if kind == "DeleteNetworkLoadBalancer" {
			return fake.APIError("SERVICE_UNAVAILABLE", "try again")
		}
		return nil
	}
	if err := w.p.EnsureLoadBalancerDeleted(context.Background(), cluster, svc); err == nil {
		t.Fatal("no error")
	}

	w.f.Fail = nil
	if err := w.p.EnsureLoadBalancerDeleted(context.Background(), cluster, svc); err != nil {
		t.Fatal(err)
	}
	w.checkWaited()
	if n := len(w.f.LoadBalancers()) + len(w.f.FloatingIPs()); n != 0 {
		t.Errorf("%d resources left", n)
	}
}

func TestDeleteOfAServiceThatNeverGotOne(t *testing.T) {
	w := newLBWorld(t)
	if err := w.p.EnsureLoadBalancerDeleted(context.Background(), cluster, service("uid-9", tcp("http", 80, 30080))); err != nil {
		t.Fatal(err)
	}
}

func TestLoadBalancerErrorsMapAsInTheNodePart(t *testing.T) {
	w := newLBWorld(t)
	w.f.Fail = func(kind string) error {
		if kind == "CreateNetworkLoadBalancer" {
			return fake.APIError("FORBIDDEN", "permission network.network_load_balancer.create denied")
		}
		return nil
	}
	_, err := w.p.EnsureLoadBalancer(context.Background(), cluster, service("uid-1", tcp("http", 80, 30080)), []*v1.Node{w.node("node-a1", az1, "subnet-a")})
	if !errors.Is(err, ErrPermissionDenied) || !strings.Contains(err.Error(), "roles/compute.cloud-controller") {
		t.Errorf("err = %v, want ErrPermissionDenied naming the role", err)
	}
}

func TestTheClusterNameMustBeATagValue(t *testing.T) {
	for _, name := range []string{"", " lead", "trail ", "tab\there", strings.Repeat("x", 257)} {
		if ValidClusterName(name) == nil {
			t.Errorf("%q accepted", name)
		}
		if _, err := New(Config{Cloud: fake.New().Cloud(), Project: project, ClusterName: name}); err == nil {
			t.Errorf("New accepted cluster name %q", name)
		}
	}
	for _, name := range []string{"kubernetes", "prod eu/1", strings.Repeat("x", 256)} {
		if err := ValidClusterName(name); err != nil {
			t.Errorf("%q refused: %v", name, err)
		}
	}
	p, _ := newProvider(t)
	if !p.HasClusterID() {
		t.Error("HasClusterID is false")
	}
	if (&Provider{}).HasClusterID() {
		t.Error("a Provider without a cluster name has a cluster ID")
	}
	if lb, ok := p.LoadBalancer(); !ok || lb == nil {
		t.Error("LoadBalancer is not offered")
	}
	if _, err := p.EnsureLoadBalancer(context.Background(), "", service("uid-1"), nil); err == nil {
		t.Error("EnsureLoadBalancer took an empty cluster name")
	}
}
