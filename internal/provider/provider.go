// Package provider is the Origin Cloud provider for Kubernetes' cloud
// controller manager, registered as `origincloud`. It implements the node
// part, cloudprovider.InstancesV2: every node gets its provider ID,
// addresses, instance type, zone and region from the platform, the Node of
// a deleted instance is deleted, and the Node of a stopped one is marked as
// shut down. And it implements cloudprovider.LoadBalancer: a Service of
// type LoadBalancer gets a network load balancer, and, if configured,
// ingress rules in the nodes' security groups.
//
// It calls the platform's public REST API only, through the interfaces of
// package cloud.
package provider

import (
	"cmp"
	"fmt"
	"time"

	"github.com/origincloudhq/cloud-provider-origincloud/internal/cloud"
	cloudprovider "k8s.io/cloud-provider"
)

// ProviderName is the name the provider is registered under, which
// `--cloud-provider` selects and every provider ID starts with.
const ProviderName = "origincloud"

// Config configures a Provider.
type Config struct {
	// Cloud is the API.
	Cloud cloud.Cloud
	// Project is the project whose instances are the cluster's nodes.
	Project string
	// ClusterName is the cluster's name, `--cluster-name`, which every
	// resource the provider creates is tagged with. It must be a valid tag
	// value.
	ClusterName string
	// NodeSecurityGroups are the full names of the security groups the
	// provider keeps ingress rules in that admit each LoadBalancer
	// Service's clients on its NodePorts; none by default.
	NodeSecurityGroups []string
	// NodePortRange is `--node-port-range`, `<first>-<last>`, the NodePorts
	// the node security groups may be opened on; DefaultNodePortRange when "".
	NodePortRange string
	// Identity tells this cluster from others, for the node rules; when nil,
	// Initialize sets it up with the cluster's API.
	Identity Identity
	// Services tells a Service's owner what the provider did with it; when
	// nil, Initialize sets it up with the cluster's API.
	Services Services
	// Nodes lists the cluster's Nodes, which say what instance each holds;
	// when nil, SetInformers sets it up with the cluster's informers. Until
	// then, no instance is taken for a node's.
	Nodes Nodes
	// ZoneCacheTTL is how long the zone catalog is kept before it is read
	// again; DefaultZoneCacheTTL when 0.
	ZoneCacheTTL time.Duration
}

// DefaultZoneCacheTTL is how long the zone catalog is kept by default.
// Zones are added rarely; a zone the cache doesn't know is looked up again
// at once.
const DefaultZoneCacheTTL = time.Hour

// Provider is the Origin Cloud provider.
type Provider struct {
	cloud       cloud.Cloud
	project     string
	clusterName string
	// nodeGroups are the node security groups' relative names.
	nodeGroups []string
	nodePorts  nodePortRange
	identity   Identity
	zones      *zoneCache
	services   Services
	nodes      Nodes
}

var _ cloudprovider.Interface = (*Provider)(nil)
var _ cloudprovider.InstancesV2 = (*Provider)(nil)
var _ cloudprovider.LoadBalancer = (*Provider)(nil)
var _ cloudprovider.InformerUser = (*Provider)(nil)

// New returns the provider for cfg.
func New(cfg Config) (*Provider, error) {
	if !validID(cfg.Project) {
		return nil, fmt.Errorf("the project must be a project id, got %q", cfg.Project)
	}
	if err := ValidClusterName(cfg.ClusterName); err != nil {
		return nil, err
	}
	nodeGroups, err := parseNodeSecurityGroups(cfg.NodeSecurityGroups, cfg.Project)
	if err != nil {
		return nil, err
	}
	if len(nodeGroups) > 0 {
		if err := validRuleClusterName(cfg.ClusterName); err != nil {
			return nil, err
		}
	}
	nodePorts, err := parseNodePortRange(cmp.Or(cfg.NodePortRange, DefaultNodePortRange))
	if err != nil {
		return nil, err
	}
	ttl := cfg.ZoneCacheTTL
	if ttl == 0 {
		ttl = DefaultZoneCacheTTL
	}
	return &Provider{
		cloud:       cfg.Cloud,
		project:     cfg.Project,
		clusterName: cfg.ClusterName,
		nodeGroups:  nodeGroups,
		nodePorts:   nodePorts,
		identity:    cfg.Identity,
		zones:       &zoneCache{api: cfg.Cloud.Zones, ttl: ttl},
		services:    cfg.Services,
		nodes:       cfg.Nodes,
	}, nil
}

// Initialize starts no controller of its own. Unless the Config named them,
// it sets up Services and Identity with the cluster's API: the load balancer
// part records events on Services, sets their annotations and tells its node
// rules from another cluster's by the cluster's UID.
func (p *Provider) Initialize(clientBuilder cloudprovider.ControllerClientBuilder, stop <-chan struct{}) {
	if p.services != nil && p.identity != nil {
		return
	}
	client := clientBuilder.ClientOrDie(ProviderName + "-cloud-provider")
	if p.services == nil {
		p.services = newKubeServices(client, stop)
	}
	if p.identity == nil {
		p.identity = &kubeIdentity{client: client}
	}
}

// openPorts is the range of NodePorts the node rules may open, or nil when
// the provider keeps none.
func (p *Provider) openPorts() *nodePortRange {
	if len(p.nodeGroups) == 0 {
		return nil
	}
	return &p.nodePorts
}

// LoadBalancer is the provider itself.
func (p *Provider) LoadBalancer() (cloudprovider.LoadBalancer, bool) { return p, true }

// Instances is not offered: InstancesV2 is.
func (p *Provider) Instances() (cloudprovider.Instances, bool) { return nil, false }

// InstancesV2 is the provider itself.
func (p *Provider) InstancesV2() (cloudprovider.InstancesV2, bool) { return p, true }

// Zones is not offered: InstancesV2 answers each node's zone and region.
func (p *Provider) Zones() (cloudprovider.Zones, bool) { return nil, false }

// Clusters is not offered.
func (p *Provider) Clusters() (cloudprovider.Clusters, bool) { return nil, false }

// Routes is not offered: pod networking is an overlay CNI's.
func (p *Provider) Routes() (cloudprovider.Routes, bool) { return nil, false }

// ProviderName returns `origincloud`.
func (p *Provider) ProviderName() string { return ProviderName }

// HasClusterID reports whether the provider has the cluster's name, which
// tags what the load balancer part creates. New refuses an invalid one, so
// it is false only for a zero Provider.
func (p *Provider) HasClusterID() bool { return ValidClusterName(p.clusterName) == nil }
