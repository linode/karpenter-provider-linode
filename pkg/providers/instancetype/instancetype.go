/*
Copyright 2026 Akamai Technologies, Inc.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package instancetype

import (
	"context"
	"fmt"
	"sync"

	"github.com/linode/linodego/v2"
	"github.com/mitchellh/hashstructure/v2"
	"github.com/patrickmn/go-cache"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/utils/pretty"

	v1 "github.com/linode/karpenter-provider-linode/pkg/apis/v1beta1"
	linodecache "github.com/linode/karpenter-provider-linode/pkg/cache"
	sdk "github.com/linode/karpenter-provider-linode/pkg/linode"
	"github.com/linode/karpenter-provider-linode/pkg/operator/options"
	"github.com/linode/karpenter-provider-linode/pkg/providers/instancetype/offering"
)

const (
	maxPageSize = 500
)

type NodeClass interface {
	client.Object
	KubeletConfiguration() *v1.KubeletConfiguration
	LinodeImages() []v1.LinodeImage
}

type Provider interface {
	Get(context.Context, NodeClass, string) (*cloudprovider.InstanceType, error)
	List(context.Context, NodeClass) ([]*cloudprovider.InstanceType, error)
}

type DefaultProvider struct {
	linodeAPI             sdk.LinodeAPI
	instanceTypesResolver Resolver

	muInstanceTypesInfo sync.RWMutex
	instanceTypesInfo   map[string]linodego.LinodeType

	muInstanceTypesOfferings sync.RWMutex
	instanceTypesOfferings   map[string]sets.Set[string]
	allRegions               sets.Set[string]

	instanceTypesCache      *cache.Cache
	discoveredCapacityCache *cache.Cache
	cm                      *pretty.ChangeMonitor

	offeringProvider *offering.DefaultProvider
}

func NewDefaultProvider(
	linodeAPI sdk.LinodeAPI,
	instanceTypesResolver Resolver,
	instanceTypesCache *cache.Cache,
	offeringCache *cache.Cache,
	discoveredCapacityCache *cache.Cache,
	unavailableOfferingsCache *linodecache.UnavailableOfferings,
	// NOTE: we don't have a pricing provider since this is automatically updated
	// when a new NodeClaim is created via the GetType API call incurred when
	// fetching InstanceTypes which includes pricing info.
) *DefaultProvider {
	return &DefaultProvider{
		linodeAPI:               linodeAPI,
		instanceTypesInfo:       map[string]linodego.LinodeType{},
		instanceTypesOfferings:  map[string]sets.Set[string]{},
		instanceTypesResolver:   instanceTypesResolver,
		instanceTypesCache:      instanceTypesCache,
		discoveredCapacityCache: discoveredCapacityCache,
		cm:                      pretty.NewChangeMonitor(),
		offeringProvider: offering.NewDefaultProvider(
			linodeAPI,
			unavailableOfferingsCache,
			offeringCache,
		),
	}
}

func (p *DefaultProvider) List(ctx context.Context, nodeClass NodeClass) ([]*cloudprovider.InstanceType, error) {
	p.muInstanceTypesInfo.RLock()
	p.muInstanceTypesOfferings.RLock()
	defer p.muInstanceTypesInfo.RUnlock()
	defer p.muInstanceTypesOfferings.RUnlock()

	if len(p.instanceTypesInfo) == 0 {
		return nil, fmt.Errorf("no instance types found")
	}
	if len(p.instanceTypesOfferings) == 0 {
		return nil, fmt.Errorf("no instance types offerings found")
	}

	key := p.cacheKey(nodeClass)
	var instanceTypes []*cloudprovider.InstanceType
	if item, ok := p.instanceTypesCache.Get(key); ok {
		// Ensure what's returned from this function is a shallow-copy of the slice (not a deep-copy of the data itself)
		// so that modifications to the ordering of the data don't affect the original
		instanceTypes = item.([]*cloudprovider.InstanceType)
	} else {
		instanceTypes = lo.FilterMapToSlice(p.instanceTypesInfo, func(name string, info linodego.LinodeType) (*cloudprovider.InstanceType, bool) {
			it, err := p.get(ctx, nodeClass, name)
			if err != nil {
				return nil, false
			}
			return it, true
		})
		p.instanceTypesCache.SetDefault(key, instanceTypes)
	}
	// Offerings aren't cached along with the rest of the instance type info because reserved offerings need to have up to
	// date capacity information. Rather than incurring a cache miss each time an instance is launched into a reserved
	// offering (or terminated), offerings are injected to the cached instance types on each call.
	return p.offeringProvider.InjectOfferings(
		instanceTypes,
		p.instanceTypesInfo,
		p.allRegions,
		p.instanceTypesOfferings,
	), nil
}

func (p *DefaultProvider) Get(ctx context.Context, nodeClass NodeClass, name string) (*cloudprovider.InstanceType, error) {
	p.muInstanceTypesInfo.RLock()
	p.muInstanceTypesOfferings.RLock()
	defer p.muInstanceTypesInfo.RUnlock()
	defer p.muInstanceTypesOfferings.RUnlock()

	if len(p.instanceTypesInfo) == 0 {
		return nil, fmt.Errorf("no instance types found")
	}
	if len(p.instanceTypesOfferings) == 0 {
		return nil, fmt.Errorf("no instance types offerings found")
	}

	var instanceType *cloudprovider.InstanceType
	if item, ok := p.instanceTypesCache.Get(p.cacheKey(nodeClass)); ok {
		instanceType, _ = lo.Find(item.([]*cloudprovider.InstanceType), func(i *cloudprovider.InstanceType) bool {
			return i.Name == name
		})
	}
	if instanceType == nil {
		var err error
		instanceType, err = p.get(ctx, nodeClass, name)
		if err != nil {
			return nil, err
		}
	}
	return instanceType, nil
}

func (p *DefaultProvider) get(ctx context.Context, nodeClass NodeClass, name string) (*cloudprovider.InstanceType, error) {
	info, ok := p.instanceTypesInfo[name]
	if !ok {
		return nil, fmt.Errorf("instance type %s not found in cache", name)
	}
	it := p.instanceTypesResolver.Resolve(ctx, &info, nodeClass)
	if it == nil {
		return nil, fmt.Errorf("failed to generate instance type %s", name)
	}
	if cached, ok := p.discoveredCapacityCache.Get(discoveredCapacityCacheKey(it.Name, nodeClass)); ok {
		discoveredCapacity, ok := cached.(corev1.ResourceList)
		if !ok {
			return nil, fmt.Errorf("invalid discovered capacity cache value %T for instance type %s", cached, it.Name)
		}
		for resourceName, quantity := range discoveredCapacity {
			it.Capacity[resourceName] = quantity.DeepCopy()
		}
	}
	InstanceTypeVCPU.Set(float64(info.VCPUs), map[string]string{
		instanceTypeLabel: info.ID,
	})
	InstanceTypeMemory.Set(float64(info.Memory*1024*1024), map[string]string{
		instanceTypeLabel: info.ID,
	})
	return it, nil
}

func (p *DefaultProvider) cacheKey(nodeClass NodeClass) string {
	// Compute hash key against node class Images (used to force cache rebuild when Images change)
	imageHash, _ := hashstructure.Hash(nodeClass.LinodeImages(), hashstructure.FormatV2, &hashstructure.HashOptions{SlicesAsSets: true})
	return fmt.Sprintf("%016x-%s",
		imageHash,
		p.instanceTypesResolver.CacheKey(nodeClass),
	)
}

func (p *DefaultProvider) UpdateInstanceTypes(ctx context.Context) error {
	// DO NOT REMOVE THIS LOCK ----------------------------------------------------------------------------
	// We lock here so that multiple callers to getInstanceTypeOfferings do not result in cache misses and multiple
	// calls to Linode API when we could have just made one call.
	p.muInstanceTypesInfo.Lock()
	defer p.muInstanceTypesInfo.Unlock()

	// NOTE: region filtering is not supported for list options and will throw a 400 error if attempted.
	// There's no clean way to filter instance types by region client-side either
	// since we'd need to assume if an instance type doesn't have a region price,
	// then it's not available in that region.
	instanceTypes, err := p.linodeAPI.ListTypes(ctx, &linodego.ListOptions{PageSize: maxPageSize})
	if err != nil {
		return fmt.Errorf("listing linode instance types, %w", err)
	}

	if p.cm.HasChanged("instance-types", instanceTypes) {
		// Only update instanceTypesSeqNun with the instance types have been changed
		// This is to not create new keys with duplicate instance types option
		p.instanceTypesCache.Flush() // None of the cached instance type info is valid when the instance type info changes
		log.FromContext(ctx).WithValues("count", len(instanceTypes)).V(1).Info("discovered instance types")
	}
	p.instanceTypesInfo = make(map[string]linodego.LinodeType, len(instanceTypes))
	lkeMode := options.FromContext(ctx).Mode == "lke"
	for _, info := range instanceTypes {
		// Nanodes are available as VMs but are not supported by LKE node pools.
		if lkeMode && info.Class == linodego.ClassNanode {
			continue
		}
		p.instanceTypesInfo[info.ID] = info
	}

	return nil
}

func (p *DefaultProvider) UpdateInstanceTypeOfferings(ctx context.Context) error {
	// DO NOT REMOVE THIS LOCK ----------------------------------------------------------------------------
	// We lock here so that multiple callers to GetInstanceTypes do not result in cache misses and multiple
	// calls to Linode API when we could have just made one call. This lock is here because multiple callers to Linode API result
	// in A LOT of extra memory generated from the response for simultaneous callers.
	p.muInstanceTypesOfferings.Lock()
	defer p.muInstanceTypesOfferings.Unlock()

	regionAvail, err := p.linodeAPI.GetRegionAvailability(ctx, options.FromContext(ctx).ClusterRegion)
	if err != nil {
		return fmt.Errorf("getting region availability %w", err)
	}

	instanceTypeOfferings := map[string]sets.Set[string]{}
	for _, off := range regionAvail {
		if _, ok := instanceTypeOfferings[off.Plan]; !ok {
			instanceTypeOfferings[off.Plan] = sets.New[string]()
		}
		if off.Available {
			instanceTypeOfferings[off.Plan].Insert(off.Region)
		}
	}

	if p.cm.HasChanged("instance-type-offering", instanceTypeOfferings) {
		// Only update instanceTypesSeqNun with the instance type offerings have been changed
		// This is to not create new keys with duplicate instance type offerings option
		p.instanceTypesCache.Flush() // None of the cached instance type info is valid when the instance type offerings info changes
		p.offeringProvider.InvalidateCache()
		log.FromContext(ctx).WithValues("instance-type-count", len(instanceTypeOfferings)).V(1).Info("discovered offerings for instance types")
	}
	p.instanceTypesOfferings = instanceTypeOfferings

	allRegions := sets.New[string]()
	for _, offeringRegions := range instanceTypeOfferings {
		for region := range offeringRegions {
			allRegions.Insert(region)
		}
	}
	if p.cm.HasChanged("Regions", allRegions) {
		log.FromContext(ctx).WithValues("Regions", allRegions.UnsortedList()).V(1).Info("discovered Regions")
	}
	p.allRegions = allRegions
	return nil
}

func (p *DefaultProvider) UpdateInstanceTypeCapacityFromNode(ctx context.Context, node *corev1.Node, nodeClass NodeClass) error {
	instanceTypeName := node.Labels[corev1.LabelInstanceTypeStable]
	actualCapacity := corev1.ResourceList{}
	for _, resourceName := range []corev1.ResourceName{corev1.ResourceMemory, corev1.ResourceEphemeralStorage} {
		if quantity, ok := node.Status.Capacity[resourceName]; ok {
			actualCapacity[resourceName] = quantity.DeepCopy()
		}
	}
	if len(actualCapacity) == 0 {
		return nil
	}

	key := discoveredCapacityCacheKey(instanceTypeName, nodeClass)
	discoveredCapacity, found := p.discoveredCapacityCache.Get(key)
	cachedCapacity := corev1.ResourceList{}
	if found {
		var ok bool
		cachedCapacity, ok = discoveredCapacity.(corev1.ResourceList)
		if !ok {
			return fmt.Errorf("invalid discovered capacity cache value %T for instance type %s", discoveredCapacity, instanceTypeName)
		}
		cachedCapacity = copyResourceList(cachedCapacity)
	}

	refreshCache, capacityChanged := false, false
	for resourceName, quantity := range actualCapacity {
		cachedQuantity, ok := cachedCapacity[resourceName]
		if !ok || quantity.Cmp(cachedQuantity) <= 0 {
			if !ok || quantity.Cmp(cachedQuantity) < 0 {
				capacityChanged = true
			}
			cachedCapacity[resourceName] = quantity.DeepCopy()
			refreshCache = true
		}
	}
	if refreshCache {
		// The first registered worker replaces the prediction; later observations only lower cached capacity.
		p.discoveredCapacityCache.SetDefault(key, cachedCapacity)
		if capacityChanged {
			p.instanceTypesCache.Delete(p.cacheKey(nodeClass))
			log.FromContext(ctx).WithValues("capacity", actualCapacity, "instance-type", instanceTypeName).V(1).Info("updating discovered capacity cache")
		}
	}
	return nil
}

func copyResourceList(resourceList corev1.ResourceList) corev1.ResourceList {
	copied := corev1.ResourceList{}
	for resourceName, quantity := range resourceList {
		copied[resourceName] = quantity.DeepCopy()
	}
	return copied
}

func (p *DefaultProvider) Reset() {
	p.instanceTypesInfo = map[string]linodego.LinodeType{}
	p.instanceTypesOfferings = map[string]sets.Set[string]{}
	p.instanceTypesCache.Flush()
	p.discoveredCapacityCache.Flush()
}

func discoveredCapacityCacheKey(instanceType string, nodeClass NodeClass) string {
	imageHash, _ := hashstructure.Hash(nodeClass.LinodeImages(), hashstructure.FormatV2, &hashstructure.HashOptions{SlicesAsSets: true})
	return fmt.Sprintf("%s-%016x", instanceType, imageHash)
}
