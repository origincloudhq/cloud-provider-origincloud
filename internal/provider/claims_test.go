package provider

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/origincloudhq/cloud-provider-origincloud/internal/cloud/fake"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	kubefake "k8s.io/client-go/kubernetes/fake"
	cloudprovider "k8s.io/cloud-provider"
)

// nodeList is the cluster's Nodes as a test sets them.
type nodeList struct{ nodes []*v1.Node }

func (l *nodeList) List(labels.Selector) ([]*v1.Node, error) { return l.nodes, nil }

func (w *lbWorld) setNodes(nodes ...*v1.Node) { w.p.nodes = &nodeList{nodes: nodes} }

// wantRefused checks that every node method refuses n without reading it as
// gone, naming each of names.
func wantRefused(t *testing.T, p *Provider, n *v1.Node, names ...string) {
	t.Helper()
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
		for _, want := range names {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %v doesn't name %s", method, err, want)
			}
		}
	}
}

func TestAnInstanceWithoutTheClustersTagIsNoNode(t *testing.T) {
	for what, tags := range map[string]map[string]string{
		"no tags":         nil,
		"another cluster": {TagCluster: "staging"},
	} {
		for how, providerID := range map[string]bool{"by provider ID": true, "by address": false} {
			t.Run(what+" "+how, func(t *testing.T) {
				w := newLBWorld(t)
				good := w.node("good", az1, "subnet-a")
				database := instance(az1, "i-db", [2]string{"10.0.7.7", ""})
				database.Tags = tags
				w.f.PutInstance(database)
				rogue := node("ip-10-0-7-7.internal", "")
				if providerID {
					rogue = node("rogue", "origincloud://"+database.GetName())
				}

				wantRefused(t, w.p, rogue, rogue.Name, database.GetName(), TagCluster+"="+cluster)

				w.ensure(service("uid-1", tcp("http", 80, 30080)), rogue, good)
				if got := w.f.Instance(database.GetName()).GetTags()[TagLBMember]; got != "" {
					t.Errorf("the untagged instance got %s=%s", TagLBMember, got)
				}
				if got := w.instanceTags("good", az1)[TagLBMember]; got != cluster {
					t.Errorf("the good node's %s = %q", TagLBMember, got)
				}
			})
		}
	}
}

func TestASecondNodeOnAnInstanceIsRefused(t *testing.T) {
	created := func(n *v1.Node, minute int) *v1.Node {
		n.CreationTimestamp = metav1.NewTime(time.Date(2026, 1, 1, 0, minute, 0, 0, time.UTC))
		return n
	}
	for what, rogue := range map[string]*v1.Node{
		// The rogue sorts first by name: its age decides, not its name.
		"a later provider ID":             created(node("a-rogue", "origincloud://"+instanceName(az1, "i-good")), 2),
		"created in the same second":      created(node("z-rogue", "origincloud://"+instanceName(az1, "i-good")), 1),
		"found by address":                created(node("ip-10-0-0-1.internal", ""), 0),
		"by address, excluded the holder": created(node("a-rogue", "", "10.0.0.1"), 2),
	} {
		t.Run(what, func(t *testing.T) {
			w := newLBWorld(t)
			good := created(w.node("good", az1, "subnet-a"), 1)
			if what == "by address, excluded the holder" {
				good.Labels = map[string]string{v1.LabelNodeExcludeBalancers: ""}
			}
			w.setNodes(rogue, good)

			wantRefused(t, w.p, rogue, rogue.Name, "good", instanceName(az1, "i-good"))
			if exists, err := w.p.InstanceExists(context.Background(), good); !exists || err != nil {
				t.Errorf("the holder: InstanceExists = %v, %v", exists, err)
			}
			members, err := w.p.members(context.Background(), []*v1.Node{rogue, good})
			if err != nil {
				t.Fatal(err)
			}
			wantMembers := 1
			if good.Labels != nil {
				wantMembers = 0
			}
			if len(members) != wantMembers || (wantMembers == 1 && members[0].node != "good") {
				t.Errorf("members = %v", members)
			}
		})
	}
}

func TestOfTwoNodesWithoutAProviderIDOneIsAMember(t *testing.T) {
	w := newLBWorld(t)
	w.node("good", az1, "subnet-a")
	nodes := []*v1.Node{node("worker-b", "", "10.0.0.1"), node("worker-a", "", "10.0.0.1")}
	w.setNodes(nodes...)
	members, err := w.p.members(context.Background(), nodes)
	if err != nil || len(members) != 1 || members[0].node != "worker-a" {
		t.Fatalf("members = %v, %v, want worker-a alone", members, err)
	}
}

func TestNodesComeFromTheInformer(t *testing.T) {
	f := fake.New()
	p, err := New(Config{Cloud: f.Cloud(), Project: project, ClusterName: cluster, Services: &services{}})
	if err != nil {
		t.Fatal(err)
	}
	inst := instance(az1, "i-1", [2]string{"10.0.1.23", ""})
	f.PutInstance(inst)
	holder := node("holder", "origincloud://"+inst.GetName())
	second := node("second", "origincloud://"+inst.GetName())
	second.CreationTimestamp = metav1.Now()

	// Without the cluster's Nodes, nothing is taken for a node's.
	wantRefused(t, p, holder, "holder")

	factory := informers.NewSharedInformerFactory(kubefake.NewClientset(holder), 0)
	p.SetInformers(factory)
	wantRefused(t, p, holder, "hasn't synced")

	stop := make(chan struct{})
	defer factory.Shutdown()
	defer close(stop)
	factory.Start(stop)
	factory.WaitForCacheSync(stop)
	if exists, err := p.InstanceExists(context.Background(), holder); !exists || err != nil {
		t.Fatalf("InstanceExists = %v, %v", exists, err)
	}
	wantRefused(t, p, second, "second", "holder")
}
