package provider

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/origincloudhq/cloud-provider-origincloud/internal/cloud/fake"
	computev1beta1 "go.origincloud.eu/sdk/compute/v1beta1"
	networkv1beta1 "go.origincloud.eu/sdk/network/v1beta1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	cloudprovider "k8s.io/cloud-provider"
)

const (
	project = "my-project"
	cluster = "prod-eu"
	az1     = "eu-central1-az1"
	az2     = "eu-central1-az2"
)

func newProvider(t *testing.T) (*Provider, *fake.Cloud) {
	t.Helper()
	f := fake.New()
	p, err := New(Config{Cloud: f.Cloud(), Project: project, ClusterName: cluster, Services: &services{}, Nodes: &nodeList{}})
	if err != nil {
		t.Fatal(err)
	}
	return p, f
}

func instanceName(zone, id string) string {
	return InstanceName{Project: project, Zone: zone, Instance: id}.String()
}

func nicName(zone, id string) string {
	return "//network.origincloudapis.eu/projects/" + project + "/zones/" + zone + "/networkInterfaces/" + id
}

// instance returns a running instance in zone with one interface per
// address pair: {ipv4, ipv6}.
func instance(zone, id string, addrs ...[2]string) *computev1beta1.Instance {
	inst := &computev1beta1.Instance{
		Name:         instanceName(zone, id),
		InstanceType: "//compute.origincloudapis.eu/instanceTypes/gp1.core.2",
		State:        computev1beta1.Instance_RUNNING,
		Tags:         map[string]string{TagCluster: cluster},
	}
	for i, a := range addrs {
		nic := nicName(zone, id+"-nic"+string(rune('0'+i)))
		inst.NetworkInterfaces = append(inst.NetworkInterfaces, nic)
		inst.InterfaceAddresses = append(inst.InterfaceAddresses, &computev1beta1.InterfaceAddresses{
			NetworkInterface: nic, Ipv4Address: a[0], Ipv6Address: a[1],
		})
	}
	return inst
}

func floatingIP(zone, id, address, nic string) *networkv1beta1.FloatingIp {
	return &networkv1beta1.FloatingIp{
		Name:             "projects/" + project + "/zones/" + zone + "/floatingIps/" + id,
		Address:          address,
		NetworkInterface: nic,
	}
}

func node(name, providerID string, internal ...string) *v1.Node {
	n := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.NodeSpec{ProviderID: providerID}}
	for _, a := range internal {
		n.Status.Addresses = append(n.Status.Addresses, v1.NodeAddress{Type: v1.NodeInternalIP, Address: a})
	}
	return n
}

func TestInstanceMetadataByProviderID(t *testing.T) {
	p, f := newProvider(t)
	f.PutInstance(instance(az1, "i-1", [2]string{"10.0.1.23", ""}))
	f.PutInstance(instance(az2, "i-2", [2]string{"10.0.2.5", ""}))

	md, err := p.InstanceMetadata(context.Background(), node("any-name", "origincloud://projects/my-project/zones/eu-central1-az2/instances/i-2"))
	if err != nil {
		t.Fatal(err)
	}
	want := &cloudprovider.InstanceMetadata{
		ProviderID:   "origincloud://projects/my-project/zones/eu-central1-az2/instances/i-2",
		InstanceType: "gp1.core.2",
		Zone:         az2,
		Region:       "eu-central1",
		NodeAddresses: []v1.NodeAddress{
			{Type: v1.NodeInternalIP, Address: "10.0.2.5"},
			{Type: v1.NodeHostName, Address: "any-name"},
		},
	}
	if !reflect.DeepEqual(md, want) {
		t.Fatalf("got %+v\nwant %+v", md, want)
	}
	if f.Calls["ListInstances"] != 0 {
		t.Errorf("a node with a provider ID listed instances %d times", f.Calls["ListInstances"])
	}
}

func TestInstanceMetadataByNodeName(t *testing.T) {
	p, f := newProvider(t)
	f.PutInstance(instance(az1, "i-1", [2]string{"10.0.1.23", ""}))
	f.PutInstance(instance(az2, "i-2", [2]string{"10.0.2.5", ""}))

	// The node's InternalIP is stale; the name decides.
	md, err := p.InstanceMetadata(context.Background(), node("ip-10-0-2-5.internal", "", "10.0.1.23"))
	if err != nil {
		t.Fatal(err)
	}
	if md.ProviderID != "origincloud://projects/my-project/zones/eu-central1-az2/instances/i-2" || md.Zone != az2 {
		t.Fatalf("got %+v", md)
	}
	// Both compute zones are searched; the zone that serves no compute isn't.
	if f.Calls["ListInstances"] != 2 {
		t.Errorf("listed instances %d times, want once per compute zone (2)", f.Calls["ListInstances"])
	}
}

func TestInstanceMetadataByAddress(t *testing.T) {
	p, f := newProvider(t)
	f.PutInstance(instance(az1, "i-1", [2]string{"10.0.1.23", ""}))
	f.PutInstance(instance(az2, "i-2", [2]string{"10.0.2.5", "fd00::5"}))

	for _, n := range []*v1.Node{
		node("worker-1", "", "10.0.2.5"),
		node("worker-1", "", "fd00:0::5"),
		// The name's address matches nothing: the InternalIP decides.
		node("ip-10-9-9-9.internal", "", "10.0.2.5"),
	} {
		md, err := p.InstanceMetadata(context.Background(), n)
		if err != nil {
			t.Fatalf("%s %v: %v", n.Name, n.Status.Addresses, err)
		}
		if md.ProviderID != "origincloud://projects/my-project/zones/eu-central1-az2/instances/i-2" {
			t.Fatalf("%s %v: got %s", n.Name, n.Status.Addresses, md.ProviderID)
		}
	}
}

func TestLookupWithoutMatchIsInstanceNotFound(t *testing.T) {
	p, f := newProvider(t)
	f.PutInstance(instance(az1, "i-1", [2]string{"10.0.1.23", ""}))
	terminated := instance(az1, "i-old", [2]string{"10.0.1.99", ""})
	terminated.State = computev1beta1.Instance_TERMINATED
	f.PutInstance(terminated)

	for _, n := range []*v1.Node{
		node("worker-1", ""),
		node("worker-1", "", "192.168.7.7"),
		node("ip-10-0-9-9.internal", ""),
		// A terminated instance's address may be another's by now.
		node("ip-10-0-1-99.internal", "", "10.0.1.99"),
	} {
		_, err := p.InstanceMetadata(context.Background(), n)
		if !errors.Is(err, cloudprovider.InstanceNotFound) {
			t.Errorf("%s %v: got %v, want InstanceNotFound", n.Name, n.Status.Addresses, err)
		}
		exists, err := p.InstanceExists(context.Background(), n)
		if exists || err != nil {
			t.Errorf("%s: InstanceExists = %v, %v; want false, nil", n.Name, exists, err)
		}
	}
}

func TestAmbiguousLookupIsAnError(t *testing.T) {
	p, f := newProvider(t)
	// The same private address in two zones' subnets.
	f.PutInstance(instance(az1, "i-1", [2]string{"10.0.1.23", ""}))
	f.PutInstance(instance(az2, "i-2", [2]string{"10.0.1.23", ""}))
	f.PutInstance(instance(az2, "i-3", [2]string{"10.0.2.7", ""}))

	for _, n := range []*v1.Node{
		node("ip-10-0-1-23.internal", ""),
		node("worker", "", "10.0.1.23"),
		// Two addresses, each another instance's.
		node("worker", "", "10.0.2.7", "10.0.1.23"),
	} {
		_, err := p.InstanceMetadata(context.Background(), n)
		if err == nil || errors.Is(err, cloudprovider.InstanceNotFound) || !strings.Contains(err.Error(), "more than one instance") {
			t.Errorf("%s %v: got %v, want an ambiguity error", n.Name, n.Status.Addresses, err)
		}
		if exists, err := p.InstanceExists(context.Background(), n); exists || err == nil {
			t.Errorf("%s: InstanceExists = %v, %v; want the error", n.Name, exists, err)
		}
	}
}

func TestOneInstanceMatchedByTwoAddressesIsNoAmbiguity(t *testing.T) {
	p, f := newProvider(t)
	f.PutInstance(instance(az1, "i-1", [2]string{"10.0.1.23", "fd00::23"}))
	md, err := p.InstanceMetadata(context.Background(), node("worker", "", "10.0.1.23", "fd00::23"))
	if err != nil || md.ProviderID != "origincloud://projects/my-project/zones/eu-central1-az1/instances/i-1" {
		t.Fatalf("got %+v, %v", md, err)
	}
}

func TestInvalidProviderIDIsAnError(t *testing.T) {
	p, f := newProvider(t)
	f.PutInstance(instance(az1, "i-1", [2]string{"10.0.1.23", ""}))
	for _, id := range []string{"aws:///eu-central-1a/i-1", "origincloud://i-1", "origincloud://projects/my-project/zones/eu-central1-az1/instances/-"} {
		n := node("ip-10-0-1-23.internal", id)
		if _, err := p.InstanceMetadata(context.Background(), n); err == nil || errors.Is(err, cloudprovider.InstanceNotFound) {
			t.Errorf("%s: InstanceMetadata = %v, want an error that is not InstanceNotFound", id, err)
		}
		if exists, err := p.InstanceExists(context.Background(), n); exists || err == nil {
			t.Errorf("%s: InstanceExists = %v, %v; want the error", id, exists, err)
		}
	}
	if f.Calls["GetInstance"]+f.Calls["ListInstances"] != 0 {
		t.Errorf("an invalid provider ID was completed from parts: %v", f.Calls)
	}
}

func TestAddresses(t *testing.T) {
	for _, tc := range []struct {
		name     string
		inst     *computev1beta1.Instance
		floating []*networkv1beta1.FloatingIp
		want     []v1.NodeAddress
	}{
		{
			name: "one interface, no floating IP",
			inst: instance(az1, "i-1", [2]string{"10.0.1.23", ""}),
			want: []v1.NodeAddress{
				{Type: v1.NodeInternalIP, Address: "10.0.1.23"},
				{Type: v1.NodeHostName, Address: "node"},
			},
		},
		{
			name: "one interface with IPv6 and a floating IP",
			inst: instance(az1, "i-1", [2]string{"10.0.1.23", "fd00::23"}),
			floating: []*networkv1beta1.FloatingIp{
				floatingIP(az1, "fip-1", "203.0.113.10", nicName(az1, "i-1-nic0")),
				// Not associated, and another instance's.
				floatingIP(az1, "fip-2", "203.0.113.11", ""),
				floatingIP(az1, "fip-3", "203.0.113.12", nicName(az1, "i-9-nic0")),
			},
			want: []v1.NodeAddress{
				{Type: v1.NodeInternalIP, Address: "10.0.1.23"},
				{Type: v1.NodeInternalIP, Address: "fd00::23"},
				{Type: v1.NodeExternalIP, Address: "203.0.113.10"},
				{Type: v1.NodeHostName, Address: "node"},
			},
		},
		{
			name: "several interfaces, boot interface first, floating IPs in interface order",
			inst: instance(az1, "i-1", [2]string{"10.0.1.23", ""}, [2]string{"10.0.8.4", "fd00:8::4"}, [2]string{"10.0.9.4", ""}),
			floating: []*networkv1beta1.FloatingIp{
				floatingIP(az1, "fip-a", "203.0.113.30", nicName(az1, "i-1-nic2")),
				floatingIP(az1, "fip-b", "203.0.113.10", nicName(az1, "i-1-nic0")),
			},
			want: []v1.NodeAddress{
				{Type: v1.NodeInternalIP, Address: "10.0.1.23"},
				{Type: v1.NodeInternalIP, Address: "10.0.8.4"},
				{Type: v1.NodeInternalIP, Address: "fd00:8::4"},
				{Type: v1.NodeInternalIP, Address: "10.0.9.4"},
				{Type: v1.NodeExternalIP, Address: "203.0.113.10"},
				{Type: v1.NodeExternalIP, Address: "203.0.113.30"},
				{Type: v1.NodeHostName, Address: "node"},
			},
		},
		{
			name: "an interface not attached yet",
			inst: &computev1beta1.Instance{Name: instanceName(az1, "i-1"), State: computev1beta1.Instance_INITIALIZING, Tags: map[string]string{TagCluster: cluster}},
			want: []v1.NodeAddress{{Type: v1.NodeHostName, Address: "node"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, f := newProvider(t)
			f.PutInstance(tc.inst)
			for _, ip := range tc.floating {
				f.PutFloatingIP(ip)
			}
			md, err := p.InstanceMetadata(context.Background(), node("node", "origincloud://"+tc.inst.GetName()))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(md.NodeAddresses, tc.want) {
				t.Fatalf("got %v\nwant %v", md.NodeAddresses, tc.want)
			}
		})
	}
}

func TestInstanceShutdown(t *testing.T) {
	for state, want := range map[computev1beta1.Instance_State]bool{
		computev1beta1.Instance_RUNNING:      false,
		computev1beta1.Instance_PENDING:      false,
		computev1beta1.Instance_INITIALIZING: false,
		computev1beta1.Instance_FAILED:       false,
		computev1beta1.Instance_STOPPING:     true,
		computev1beta1.Instance_STOPPED:      true,
	} {
		p, f := newProvider(t)
		inst := instance(az1, "i-1", [2]string{"10.0.1.23", ""})
		inst.State = state
		f.PutInstance(inst)
		n := node("ip-10-0-1-23.internal", "origincloud://"+inst.GetName())
		got, err := p.InstanceShutdown(context.Background(), n)
		if err != nil || got != want {
			t.Errorf("%s: InstanceShutdown = %v, %v; want %v", state, got, err, want)
		}
		// A stopped instance still exists: its Node stays.
		if exists, err := p.InstanceExists(context.Background(), n); !exists || err != nil {
			t.Errorf("%s: InstanceExists = %v, %v; want true", state, exists, err)
		}
	}
}

func TestDeletedInstanceDoesNotExist(t *testing.T) {
	p, f := newProvider(t)
	inst := instance(az1, "i-1", [2]string{"10.0.1.23", ""})
	f.PutInstance(inst)
	n := node("ip-10-0-1-23.internal", "origincloud://"+inst.GetName())
	if exists, err := p.InstanceExists(context.Background(), n); !exists || err != nil {
		t.Fatalf("before: InstanceExists = %v, %v", exists, err)
	}

	// Terminated: readable for a day, but gone for good.
	inst.State = computev1beta1.Instance_TERMINATED
	f.PutInstance(inst)
	if exists, err := p.InstanceExists(context.Background(), n); exists || err != nil {
		t.Fatalf("terminated: InstanceExists = %v, %v; want false, nil", exists, err)
	}
	if _, err := p.InstanceMetadata(context.Background(), n); !errors.Is(err, cloudprovider.InstanceNotFound) {
		t.Fatalf("terminated: InstanceMetadata = %v, want InstanceNotFound", err)
	}

	// Deleted: NOT_FOUND.
	f.DeleteInstance(inst.GetName())
	if exists, err := p.InstanceExists(context.Background(), n); exists || err != nil {
		t.Fatalf("deleted: InstanceExists = %v, %v; want false, nil", exists, err)
	}
	if _, err := p.InstanceMetadata(context.Background(), n); !errors.Is(err, cloudprovider.InstanceNotFound) {
		t.Fatalf("deleted: InstanceMetadata = %v, want InstanceNotFound", err)
	}
	if _, err := p.InstanceShutdown(context.Background(), n); !errors.Is(err, cloudprovider.InstanceNotFound) {
		t.Fatalf("deleted: InstanceShutdown = %v, want InstanceNotFound", err)
	}
}

// A transient or permission error never reads as a deleted instance.
func TestAPIErrorsNeverDeleteANode(t *testing.T) {
	for _, tc := range []struct {
		reason string
		kind   error
	}{
		{"SERVICE_UNAVAILABLE", ErrUnavailable},
		{"UNAUTHORIZED", ErrUnauthenticated},
		{"FORBIDDEN", ErrPermissionDenied},
		{"INTERNAL", nil},
	} {
		for _, n := range []*v1.Node{
			node("ip-10-0-1-23.internal", "origincloud://"+instanceName(az1, "i-1")),
			node("ip-10-0-1-23.internal", ""),
		} {
			p, f := newProvider(t)
			f.PutInstance(instance(az1, "i-1", [2]string{"10.0.1.23", ""}))
			f.Fail = func(kind string) error {
				if kind == "GetInstance" || kind == "ListInstances" {
					return fake.APIError(tc.reason, "no")
				}
				return nil
			}
			exists, err := p.InstanceExists(context.Background(), n)
			if exists || err == nil || errors.Is(err, cloudprovider.InstanceNotFound) {
				t.Errorf("%s (provider ID %q): InstanceExists = %v, %v; want the error", tc.reason, n.Spec.ProviderID, exists, err)
			}
			if tc.kind != nil && !errors.Is(err, tc.kind) {
				t.Errorf("%s: %v is not %v", tc.reason, err, tc.kind)
			}
			if _, err := p.InstanceShutdown(context.Background(), n); err == nil {
				t.Errorf("%s: InstanceShutdown succeeded", tc.reason)
			}
		}
	}
}

func TestInstanceMetadataFailsWhenFloatingIPsCantBeRead(t *testing.T) {
	p, f := newProvider(t)
	inst := instance(az1, "i-1", [2]string{"10.0.1.23", ""})
	f.PutInstance(inst)
	f.Fail = func(kind string) error {
		if kind == "ListFloatingIps" {
			return fake.APIError("FORBIDDEN", "no")
		}
		return nil
	}
	_, err := p.InstanceMetadata(context.Background(), node("n", "origincloud://"+inst.GetName()))
	if !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("got %v, want the permission error", err)
	}
}

func TestRegionOfAZoneOutsideTheCatalogIsAnError(t *testing.T) {
	p, f := newProvider(t)
	inst := instance("xx-west9-az1", "i-1", [2]string{"10.0.1.23", ""})
	f.PutInstance(inst)
	_, err := p.InstanceMetadata(context.Background(), node("n", "origincloud://"+inst.GetName()))
	if err == nil || !strings.Contains(err.Error(), "zone catalog") {
		t.Fatalf("got %v, want the catalog error", err)
	}
}

func TestZoneCatalogIsCached(t *testing.T) {
	p, f := newProvider(t)
	f.PutInstance(instance(az1, "i-1", [2]string{"10.0.1.23", ""}))
	for range 3 {
		if _, err := p.InstanceMetadata(context.Background(), node("ip-10-0-1-23.internal", "")); err != nil {
			t.Fatal(err)
		}
	}
	if f.Calls["ListZones"] != 1 {
		t.Errorf("listed the zones %d times, want once", f.Calls["ListZones"])
	}
}

func TestInterfacesTheProviderDoesNotOffer(t *testing.T) {
	p, _ := newProvider(t)
	if _, ok := p.Routes(); ok {
		t.Error("Routes is offered")
	}
	if _, ok := p.Zones(); ok {
		t.Error("Zones is offered")
	}
	if _, ok := p.Clusters(); ok {
		t.Error("Clusters is offered")
	}
	if _, ok := p.Instances(); ok {
		t.Error("Instances is offered")
	}
	if _, ok := p.InstancesV2(); !ok {
		t.Error("InstancesV2 is not offered")
	}
	if p.ProviderName() != "origincloud" {
		t.Errorf("ProviderName = %q", p.ProviderName())
	}
}

func TestNewRefusesAnInvalidProject(t *testing.T) {
	for _, project := range []string{"", "-", "a/b", "projects/p"} {
		if _, err := New(Config{Cloud: fake.New().Cloud(), Project: project}); err == nil {
			t.Errorf("New accepted project %q", project)
		}
	}
}

// A node's kubelet writes its provider ID: one of another project is refused
// before any request.
func TestAProviderIDOfAnotherProjectIsRefused(t *testing.T) {
	p, f := newProvider(t)
	foreign := InstanceName{Project: "other-project", Zone: az1, Instance: "i-9"}
	inst := instance(az1, "i-9", [2]string{"10.0.9.9", ""})
	inst.Name = foreign.String()
	f.PutInstance(inst)
	n := node("rogue", foreign.ProviderID())

	ctx := context.Background()
	for method, call := range map[string]func() error{
		"InstanceExists":   func() error { _, err := p.InstanceExists(ctx, n); return err },
		"InstanceShutdown": func() error { _, err := p.InstanceShutdown(ctx, n); return err },
		"InstanceMetadata": func() error { _, err := p.InstanceMetadata(ctx, n); return err },
	} {
		err := call()
		if err == nil || errors.Is(err, cloudprovider.InstanceNotFound) {
			t.Errorf("%s: %v, want a refusal that doesn't delete the node", method, err)
			continue
		}
		for _, want := range []string{"rogue", "other-project", project} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %v doesn't name %s", method, err, want)
			}
		}
	}
	members, err := p.members(ctx, []*v1.Node{n})
	if err != nil || len(members) != 0 {
		t.Errorf("members = %v, %v, want none", members, err)
	}
	if len(f.Calls) != 0 {
		t.Errorf("the API was called: %v", f.Calls)
	}
}
