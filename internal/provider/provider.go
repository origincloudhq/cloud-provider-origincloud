// Package provider is the Origin Cloud provider for Kubernetes' cloud
// controller manager, registered as `origincloud`. It implements the node
// part, cloudprovider.InstancesV2: every node gets its provider ID,
// addresses, instance type, zone and region from the platform, the Node of
// a deleted instance is deleted, and the Node of a stopped one is marked as
// shut down.
//
// It calls the platform's public REST API only, through the interfaces of
// package cloud.
package provider

import (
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
	cloud   cloud.Cloud
	project string
	zones   *zoneCache
}

var _ cloudprovider.Interface = (*Provider)(nil)
var _ cloudprovider.InstancesV2 = (*Provider)(nil)

// New returns the provider for cfg.
func New(cfg Config) (*Provider, error) {
	if !validID(cfg.Project) {
		return nil, fmt.Errorf("the project must be a project id, got %q", cfg.Project)
	}
	ttl := cfg.ZoneCacheTTL
	if ttl == 0 {
		ttl = DefaultZoneCacheTTL
	}
	return &Provider{
		cloud:   cfg.Cloud,
		project: cfg.Project,
		zones:   &zoneCache{api: cfg.Cloud.Zones, ttl: ttl},
	}, nil
}

// Initialize starts nothing: the node part needs no controller of its own.
func (p *Provider) Initialize(cloudprovider.ControllerClientBuilder, <-chan struct{}) {}

// LoadBalancer is not offered yet.
func (p *Provider) LoadBalancer() (cloudprovider.LoadBalancer, bool) { return nil, false }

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

// HasClusterID returns true: the node part tags nothing, so it needs no
// cluster ID.
func (p *Provider) HasClusterID() bool { return true }
