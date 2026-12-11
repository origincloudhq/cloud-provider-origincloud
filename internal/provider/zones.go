package provider

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/origincloudhq/cloud-provider-origincloud/internal/cloud"
	locationv1beta1 "go.origincloud.eu/sdk/location/v1beta1"
)

// zoneCache keeps the platform's zone catalog: each zone's region, and the
// zones that hold compute instances.
type zoneCache struct {
	api cloud.Zones
	ttl time.Duration

	mu      sync.Mutex
	read    time.Time
	regions map[string]string
	compute []string
}

// region returns the region of zone, such as eu-central1 for
// eu-central1-az1.
func (z *zoneCache) region(ctx context.Context, zone string) (string, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	if region, ok := z.regions[zone]; ok && z.fresh() {
		return region, nil
	}
	// A zone the catalog didn't hold may have been added since.
	if err := z.load(ctx); err != nil {
		return "", err
	}
	region, ok := z.regions[zone]
	if !ok {
		return "", fmt.Errorf("zone %s is not in the platform's zone catalog", zone)
	}
	return region, nil
}

// computeZones returns the ids of the zones that hold compute instances.
func (z *zoneCache) computeZones(ctx context.Context) ([]string, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	if !z.fresh() {
		if err := z.load(ctx); err != nil {
			return nil, err
		}
	}
	return slices.Clone(z.compute), nil
}

// computeRegions returns the ids of the regions that have a zone that
// holds compute instances, sorted.
func (z *zoneCache) computeRegions(ctx context.Context) ([]string, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	if !z.fresh() {
		if err := z.load(ctx); err != nil {
			return nil, err
		}
	}
	var regions []string
	for _, zone := range z.compute {
		if r := z.regions[zone]; !slices.Contains(regions, r) {
			regions = append(regions, r)
		}
	}
	slices.Sort(regions)
	return regions, nil
}

func (z *zoneCache) fresh() bool { return !z.read.IsZero() && time.Since(z.read) < z.ttl }

func (z *zoneCache) load(ctx context.Context) error {
	resp, err := z.api.ListZones(ctx, &locationv1beta1.ListZonesRequest{})
	if err != nil {
		return apiError(err, "listing the zones")
	}
	regions := map[string]string{}
	var compute []string
	for _, zone := range resp.GetZones() {
		id := lastSegment(zone.GetName())
		region := lastSegment(zone.GetRegion())
		if id == "" || region == "" {
			return fmt.Errorf("the zone catalog holds a zone without a name or a region: %q in %q", zone.GetName(), zone.GetRegion())
		}
		regions[id] = region
		if slices.Contains(zone.GetServices(), "compute") {
			compute = append(compute, id)
		}
	}
	z.regions, z.compute, z.read = regions, compute, time.Now()
	return nil
}
