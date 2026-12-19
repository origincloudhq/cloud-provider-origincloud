package provider

import (
	"cmp"
	"errors"
	"fmt"
	"strings"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	corelisters "k8s.io/client-go/listers/core/v1"
)

// errInstanceClaimed refuses a Node whose instance another Node holds.
var errInstanceClaimed = errors.New("instance is another node's")

// Nodes lists the cluster's Nodes.
type Nodes interface {
	List(selector labels.Selector) ([]*v1.Node, error)
}

// SetInformers takes the cluster's Nodes from the cloud controller manager's
// informers, unless the Config named Nodes. The cloud controller manager
// calls it before it starts the informers.
func (p *Provider) SetInformers(factory informers.SharedInformerFactory) {
	if p.nodes != nil {
		return
	}
	informer := factory.Core().V1().Nodes()
	p.nodes = &syncedNodes{lister: informer.Lister(), synced: informer.Informer().HasSynced}
}

// syncedNodes is the informer's lister, which answers only once the informer
// has synced: before, a Node that holds an instance may be missing.
type syncedNodes struct {
	lister corelisters.NodeLister
	synced func() bool
}

func (n *syncedNodes) List(selector labels.Selector) ([]*v1.Node, error) {
	if !n.synced() {
		return nil, errors.New("the Node informer hasn't synced yet")
	}
	return n.lister.List(selector)
}

// checkClaim refuses node when another Node holds the instance of name. A
// Node holds the instance its provider ID names; of several, the one created
// first holds it, and the first by name when they were created in the same
// second. The API server sets the creation time, so a kubelet can't claim an
// instance from a Node that has it already.
func (p *Provider) checkClaim(node *v1.Node, name InstanceName) error {
	if p.nodes == nil {
		return fmt.Errorf("node %s: the cluster's Nodes aren't known", node.GetName())
	}
	others, err := p.nodes.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("node %s: listing the cluster's Nodes: %w", node.GetName(), err)
	}
	for _, other := range others {
		if other.GetName() == node.GetName() || other.Spec.ProviderID == "" {
			continue
		}
		// Compared parsed, as members compares instances by name.
		if held, err := ParseProviderID(other.Spec.ProviderID); err != nil || held != name {
			continue
		}
		if node.Spec.ProviderID == "" || byAge(other, node) < 0 {
			return fmt.Errorf("node %s: %w: node %s holds instance %s; delete the Node that isn't this instance", node.GetName(), errInstanceClaimed, other.GetName(), name)
		}
	}
	return nil
}

// byAge orders Nodes by creation time, then by name.
func byAge(a, b *v1.Node) int {
	return cmp.Or(a.CreationTimestamp.Compare(b.CreationTimestamp.Time), strings.Compare(a.Name, b.Name))
}
