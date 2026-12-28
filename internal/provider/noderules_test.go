package provider

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/origincloudhq/cloud-provider-origincloud/internal/cloud/fake"
	networkv1beta1 "go.origincloud.eu/sdk/network/v1beta1"
	v1 "k8s.io/api/core/v1"
)

const (
	groupA = "projects/" + project + "/regions/eu-central1/securityGroups/sg-a"
	groupB = "projects/" + project + "/regions/eu-central1/securityGroups/sg-b"
)

// newRulesWorld is an lbWorld whose provider keeps node rules in groupA and
// groupB, with one node.
func newRulesWorld(t *testing.T) (*lbWorld, *v1.Node) {
	t.Helper()
	w := newLBWorld(t)
	groups, err := parseNodeSecurityGroups([]string{networkHost + groupA, networkHost + groupB})
	if err != nil {
		t.Fatal(err)
	}
	w.p.nodeGroups = groups
	w.f.PutSecurityGroup(groupA)
	w.f.PutSecurityGroup(groupB)
	return w, w.node("a", az1, "subnet-a")
}

// rules returns group's rules as `PROTOCOL/port from source`, sorted.
func (w *lbWorld) rules(group string) []string {
	var rules []string
	for _, r := range w.f.SecurityGroupRules(group) {
		rules = append(rules, fmt.Sprintf("%s/%d from %s", r.GetProtocol(), r.GetFirstPort(), r.GetCidrBlock()))
	}
	slices.Sort(rules)
	return rules
}

func (w *lbWorld) wantRules(want ...string) {
	w.t.Helper()
	for _, group := range []string{groupA, groupB} {
		if got := w.rules(group); !slices.Equal(got, want) {
			w.t.Errorf("%s holds %q, want %q", group, got, want)
		}
	}
}

func (w *lbWorld) delete(svc *v1.Service) {
	w.t.Helper()
	if err := w.p.EnsureLoadBalancerDeleted(context.Background(), cluster, svc); err != nil {
		w.t.Fatalf("EnsureLoadBalancerDeleted: %v", err)
	}
	w.checkWaited()
}

func TestEnsureMakesARulePerGroupPortAndSource(t *testing.T) {
	w, n := newRulesWorld(t)
	svc := service("uid-1", tcp("https", 443, 31000), udp("dns", 53, 31001))
	svc.Spec.LoadBalancerSourceRanges = []string{"192.0.2.0/24", "198.51.100.7/24"}
	w.ensure(svc, n)

	// No rule for health checks, which security groups don't filter.
	w.wantRules("TCP/31000 from 192.0.2.0/24", "TCP/31000 from 198.51.100.0/24",
		"UDP/31001 from 192.0.2.0/24", "UDP/31001 from 198.51.100.0/24")
	for _, r := range w.f.SecurityGroupRules(groupA) {
		key := map[int32]string{31000: "TCP-443", 31001: "UDP-53"}[r.GetFirstPort()]
		want := `ccm.origincloud.eu cluster="` + cluster + `" service="` + svc.Namespace + "/" + svc.Name + `" port="` + key + `"`
		if r.GetDescription() != want || r.GetDirection() != networkv1beta1.SecurityGroupRule_INGRESS || r.GetLastPort() != 0 {
			t.Errorf("rule %v, want an ingress rule described %q", r, want)
		}
	}

	changes := len(w.f.Requests)
	w.ensure(svc, n)
	if len(w.f.Requests) != changes {
		t.Errorf("a second sync changed %v", w.f.Requests[changes:])
	}
}

func TestTheSourceRanges(t *testing.T) {
	for _, tc := range []struct {
		name             string
		spec             []string
		annotation, want string
	}{
		{name: "none", want: "0.0.0.0/0"},
		{name: "annotation", annotation: " 192.0.2.0/24 ", want: "192.0.2.0/24"},
		{name: "spec wins", spec: []string{"198.51.100.0/24"}, annotation: "192.0.2.0/24", want: "198.51.100.0/24"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, n := newRulesWorld(t)
			svc := service("uid-1", tcp("https", 443, 31000))
			svc.Spec.LoadBalancerSourceRanges = tc.spec
			svc.Annotations[annotationSourceRanges] = tc.annotation
			w.ensure(svc, n)
			w.wantRules("TCP/31000 from " + tc.want)
		})
	}
}

func TestChangedPortsAndRangesConvergeAndBack(t *testing.T) {
	w, n := newRulesWorld(t)
	svc := service("uid-1", tcp("https", 443, 31000))
	w.ensure(svc, n)

	svc.Spec.Ports = []v1.ServicePort{tcp("https", 443, 31002), tcp("http", 80, 31003)}
	svc.Spec.LoadBalancerSourceRanges = []string{"192.0.2.0/24"}
	w.ensure(svc, n)
	w.wantRules("TCP/31002 from 192.0.2.0/24", "TCP/31003 from 192.0.2.0/24")

	// A rule made, deleted and made again has the same name each time.
	svc.Spec.LoadBalancerSourceRanges = nil
	for range 3 {
		svc.Spec.Ports = []v1.ServicePort{tcp("https", 443, 31000)}
		w.ensure(svc, n)
		w.wantRules("TCP/31000 from 0.0.0.0/0")
		svc.Spec.Ports = []v1.ServicePort{tcp("https", 443, 31002)}
		w.ensure(svc, n)
		w.wantRules("TCP/31002 from 0.0.0.0/0")
	}
}

func TestDeletingAServiceDeletesItsRulesAndNoOthers(t *testing.T) {
	w, n := newRulesWorld(t)
	svc := service("uid-1", tcp("https", 443, 31000))
	other := service("uid-2", tcp("https", 443, 32000))
	other.Name = "other"

	owner := nodeRuleOwner(cluster, svc)
	rule := func(description string, direction networkv1beta1.SecurityGroupRule_Direction) *networkv1beta1.SecurityGroupRule {
		return &networkv1beta1.SecurityGroupRule{
			Direction: direction, Protocol: networkv1beta1.SecurityGroupRule_TCP, FirstPort: 31000,
			Peer: &networkv1beta1.SecurityGroupRule_CidrBlock{CidrBlock: "203.0.113.0/24"}, Description: description,
		}
	}
	ingress := networkv1beta1.SecurityGroupRule_INGRESS
	foreign := []*networkv1beta1.SecurityGroupRule{
		rule("", ingress),
		rule("Kubernetes NodePorts", ingress),
		rule(owner+`"TCP-443" but edited`, ingress),
		rule(owner+`"TCP-443"`, networkv1beta1.SecurityGroupRule_EGRESS),
		rule(nodeRuleOwner("another-cluster", svc)+`"TCP-443"`, ingress),
	}
	for _, r := range foreign {
		w.f.PutSecurityGroupRule(groupA, r)
	}

	w.ensure(svc, n)
	w.ensure(other, n)
	svc.Spec.Ports = []v1.ServicePort{tcp("https", 443, 31001)}
	w.ensure(svc, n)
	w.delete(svc)

	if got := len(w.f.SecurityGroupRules(groupA)); got != len(foreign)+1 {
		t.Errorf("%s holds %d rules, want the %d foreign ones and the other Service's", groupA, got, len(foreign))
	}
	if got, want := w.rules(groupB), []string{"TCP/32000 from 0.0.0.0/0"}; !slices.Equal(got, want) {
		t.Errorf("%s holds %q, want %q", groupB, got, want)
	}
}

func TestARefusedServiceLosesItsRules(t *testing.T) {
	for _, bad := range []string{"2001:db8::/32", "192.0.2.1", "anywhere"} {
		w, n := newRulesWorld(t)
		svc := service("uid-1", tcp("https", 443, 31000))
		w.ensure(svc, n)

		svc.Annotations[annotationSourceRanges] = bad
		_, err := w.p.EnsureLoadBalancer(context.Background(), cluster, svc, []*v1.Node{n})
		var refused *refusedError
		if !errors.As(err, &refused) || !strings.Contains(err.Error(), bad) {
			t.Errorf("err = %v, want a refusal naming %q", err, bad)
		}
		w.wantRules()
	}
}

// A group that fails is reported, and keeps neither the other groups' rules
// nor the load balancer from being brought up or deleted.
func TestAFailingGroupIsReportedAndRetried(t *testing.T) {
	w, n := newRulesWorld(t)
	w.f.Provisioning = true
	svc := service("uid-1", tcp("https", 443, 31000))
	calls := 0
	w.f.Fail = func(kind string) error {
		if kind == "CreateSecurityGroupRule" {
			if calls++; calls == 1 {
				return fake.APIError("FORBIDDEN", "no")
			}
		}
		return nil
	}

	_, err := w.p.EnsureLoadBalancer(context.Background(), cluster, svc, []*v1.Node{n})
	if !errors.Is(err, ErrPermissionDenied) || !strings.Contains(err.Error(), "network.security_group.update") ||
		strings.Contains(err.Error(), "roles/compute.cloud-controller") || strings.Contains(err.Error(), "provisioning") {
		t.Errorf("err = %v, want a denial naming the security group permissions", err)
	}
	if len(w.f.Listeners()) != 1 || len(w.rules(groupA)) != 0 || len(w.rules(groupB)) != 1 {
		t.Errorf("listeners %d, rules %q and %q", len(w.f.Listeners()), w.rules(groupA), w.rules(groupB))
	}

	for _, lb := range w.f.LoadBalancers() {
		w.f.SetLoadBalancerState(lb.GetName(), networkv1beta1.NetworkLoadBalancer_ACTIVE)
	}
	w.ensure(svc, n)
	w.wantRules("TCP/31000 from 0.0.0.0/0")

	w.f.Fail = func(kind string) error {
		if kind == "DeleteSecurityGroupRule" {
			return fake.APIError("SERVICE_UNAVAILABLE", "later")
		}
		return nil
	}
	if err := w.p.EnsureLoadBalancerDeleted(context.Background(), cluster, svc); !errors.Is(err, ErrUnavailable) {
		t.Errorf("err = %v, want unavailable", err)
	}
	if len(w.f.LoadBalancers()) != 0 {
		t.Error("the load balancer stayed")
	}
	w.f.Fail = nil
	w.delete(svc)
	w.wantRules()
}

// The service controller deletes only a load balancer GetLoadBalancer finds,
// so the rules of one that was never created must count.
func TestRulesWithoutALoadBalancerAreStillDeleted(t *testing.T) {
	w, n := newRulesWorld(t)
	svc := service("uid-1", tcp("https", 443, 31000))
	w.f.Fail = func(kind string) error {
		if kind == "CreateNetworkLoadBalancer" {
			return fake.APIError("SERVICE_UNAVAILABLE", "later")
		}
		return nil
	}
	if _, err := w.p.EnsureLoadBalancer(context.Background(), cluster, svc, []*v1.Node{n}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want unavailable", err)
	}
	w.wantRules("TCP/31000 from 0.0.0.0/0")

	exists := func() bool {
		_, exists, err := w.p.GetLoadBalancer(context.Background(), cluster, svc)
		if err != nil {
			t.Fatalf("GetLoadBalancer: %v", err)
		}
		return exists
	}
	if !exists() {
		t.Fatal("the Service's rules don't count")
	}
	w.delete(svc)
	w.wantRules()
	if exists() {
		t.Error("something is left")
	}
}

func TestWithoutNodeSecurityGroupsNoRuleIsRead(t *testing.T) {
	w := newLBWorld(t)
	svc := service("uid-1", tcp("https", 443, 31000))
	w.ensure(svc, w.node("a", az1, "subnet-a"))
	w.delete(svc)
	for kind := range w.f.Calls {
		if strings.Contains(kind, "SecurityGroup") {
			t.Errorf("called %s", kind)
		}
	}
}

func TestANodeSecurityGroupNeedsItsFullName(t *testing.T) {
	for _, name := range []string{"sg-a", groupA, networkHost + "projects/p/zones/z/securityGroups/sg"} {
		if _, err := New(Config{Project: project, ClusterName: cluster, NodeSecurityGroups: []string{name}}); err == nil {
			t.Errorf("%q accepted", name)
		}
	}
}
