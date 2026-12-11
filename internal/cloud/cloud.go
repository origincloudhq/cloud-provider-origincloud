// Package cloud is the cloud controller manager's view of the Origin Cloud
// API: the calls it makes on compute instances, floating IPs and zones, as
// interfaces the provider depends on, and their implementation over
// go.origincloud.eu/sdk.
package cloud

import (
	"context"
	"iter"

	computev1beta1 "go.origincloud.eu/sdk/compute/v1beta1"
	"go.origincloud.eu/sdk/core"
	locationv1beta1 "go.origincloud.eu/sdk/location/v1beta1"
	networkv1beta1 "go.origincloud.eu/sdk/network/v1beta1"
)

// Instances are compute instances; the node part only reads them.
type Instances interface {
	GetInstance(ctx context.Context, req *computev1beta1.GetInstanceRequest) (*computev1beta1.Instance, error)
	// AllInstances lists the instances of one zone, every page.
	AllInstances(ctx context.Context, req *computev1beta1.ListInstancesRequest) iter.Seq2[*computev1beta1.Instance, error]
}

// FloatingIPs are the public addresses associated with network
// interfaces.
type FloatingIPs interface {
	// AllFloatingIps lists the floating IPs of one zone, every page.
	AllFloatingIps(ctx context.Context, req *networkv1beta1.ListFloatingIpsRequest) iter.Seq2[*networkv1beta1.FloatingIp, error]
}

// Zones are the platform's zones, a catalog every caller may read.
type Zones interface {
	ListZones(ctx context.Context, req *locationv1beta1.ListZonesRequest) (*locationv1beta1.ListZonesResponse, error)
}

// Cloud bundles the APIs the provider calls.
type Cloud struct {
	Instances   Instances
	FloatingIPs FloatingIPs
	Zones       Zones
}

// New returns the Cloud of client, which calls the public REST API.
func New(client *core.Client) Cloud {
	return Cloud{
		Instances:   computev1beta1.NewInstanceClient(client),
		FloatingIPs: networkv1beta1.NewFloatingIpClient(client),
		Zones:       locationv1beta1.NewLocationClient(client),
	}
}
