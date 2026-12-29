package provider

import (
	"context"
	"errors"
	"testing"

	"github.com/origincloudhq/cloud-provider-origincloud/internal/cloud"
	"github.com/origincloudhq/cloud-provider-origincloud/internal/cloud/fake"
	computev1beta1 "go.origincloud.eu/sdk/compute/v1beta1"
	v1 "k8s.io/api/core/v1"
)

// otherWriter changes the instance between the provider's read and its write,
// for the first writes of UpdateInstance.
type otherWriter struct {
	cloud.Instances
	f      *fake.Cloud
	writes int
	change func(*computev1beta1.Instance)
}

func (o *otherWriter) UpdateInstance(ctx context.Context, req *computev1beta1.UpdateInstanceRequest) (cloud.Operation[*computev1beta1.Instance], error) {
	if o.writes > 0 {
		o.writes--
		inst := o.f.Instance(req.GetInstance().GetName())
		o.change(inst)
		o.f.PutInstance(inst)
	}
	return o.Instances.UpdateInstance(ctx, req)
}

func (w *lbWorld) otherWriter(writes int, change func(*computev1beta1.Instance)) {
	w.p.cloud.Instances = &otherWriter{Instances: w.p.cloud.Instances, f: w.f, writes: writes, change: change}
}

// A tag another writer changes between the read and the write survives, both
// when the member tag is put on and when it is taken off.
func TestMemberTagKeepsAConcurrentTagChange(t *testing.T) {
	w := newLBWorld(t)
	a := w.node("a", az1, "subnet-a")
	b := w.node("b", az1, "subnet-a")
	svc := service("uid-1", tcp("http", 80, 30080))

	w.otherWriter(1, func(i *computev1beta1.Instance) { i.Tags["team"] = "db" })
	w.ensure(svc, a, b)
	// The change hit whichever instance was written first.
	first := w.instanceTags("a", az1)
	if first["team"] != "db" || first[TagLBMember] != cluster || first[TagCluster] != cluster {
		t.Errorf("tags after putting the member tag on: %v", first)
	}

	w.otherWriter(1, func(i *computev1beta1.Instance) { i.Tags["owner"] = "kim" })
	if err := w.p.UpdateLoadBalancer(context.Background(), cluster, svc, []*v1.Node{a}); err != nil {
		t.Fatal(err)
	}
	w.checkWaited()
	tags := w.instanceTags("b", az1)
	if tags["owner"] != "kim" || tags[TagLBMember] != "" || tags[TagCluster] != cluster {
		t.Errorf("tags after taking the member tag off: %v", tags)
	}
}

// An instance that loses the cluster's tag between the read and the write is
// not made a member, and the tag stays off.
func TestMemberTagRespectsARemovedClusterTag(t *testing.T) {
	w := newLBWorld(t)
	a := w.node("a", az1, "subnet-a")
	w.otherWriter(1, func(i *computev1beta1.Instance) { delete(i.Tags, TagCluster) })

	_, err := w.p.EnsureLoadBalancer(context.Background(), cluster, service("uid-1", tcp("http", 80, 30080)), []*v1.Node{a})
	if !errors.Is(err, errNotClusterInstance) {
		t.Fatalf("EnsureLoadBalancer: %v, want errNotClusterInstance", err)
	}
	tags := w.instanceTags("a", az1)
	if _, ok := tags[TagCluster]; ok || tags[TagLBMember] != "" {
		t.Errorf("tags: %v", tags)
	}
}

// An instance that keeps changing is given up on after a bounded number of
// attempts.
func TestMemberTagGivesUpOnConflict(t *testing.T) {
	w := newLBWorld(t)
	a := w.node("a", az1, "subnet-a")
	w.f.Fail = func(kind string) error {
		if kind == "UpdateInstance" {
			return fake.APIError("CONFLICT", "changed")
		}
		return nil
	}

	_, err := w.p.EnsureLoadBalancer(context.Background(), cluster, service("uid-1", tcp("http", 80, 30080)), []*v1.Node{a})
	if !isConflict(err) {
		t.Fatalf("EnsureLoadBalancer: %v, want the CONFLICT", err)
	}
	if got := w.f.Calls["UpdateInstance"]; got != memberTagBackoff.Steps {
		t.Errorf("%d attempts, want %d", got, memberTagBackoff.Steps)
	}
}
