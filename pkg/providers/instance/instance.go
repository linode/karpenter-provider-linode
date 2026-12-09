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

package instance

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/awslabs/operatorpkg/option"
	"github.com/google/uuid"
	"github.com/linode/linodego/v2"
	"github.com/patrickmn/go-cache"
	"github.com/samber/lo"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/events"

	"github.com/linode/karpenter-provider-linode/pkg/apis"
	v1 "github.com/linode/karpenter-provider-linode/pkg/apis/v1beta1"
	linodecache "github.com/linode/karpenter-provider-linode/pkg/cache"
	sdk "github.com/linode/karpenter-provider-linode/pkg/linode"
	"github.com/linode/karpenter-provider-linode/pkg/utils"
)

var SkipCache = func(opts *options) {
	opts.SkipCache = true
}
var defaultImage = "linode/ubuntu22.04"

type Provider interface {
	Create(context.Context, *v1.LinodeNodeClass, *karpv1.NodeClaim, map[string]string, []*cloudprovider.InstanceType) (*Instance, error)
	Get(context.Context, string, ...Options) (*Instance, error)
	List(context.Context) ([]*Instance, error)
	Delete(context.Context, string) error
	CreateTags(context.Context, string, map[string]string) error
	UpdateTags(context.Context, string, []string) error
}

type options struct {
	SkipCache bool
}

type Options = option.Function[options]

type DefaultProvider struct {
	region               string
	recorder             events.Recorder
	client               sdk.LinodeAPI
	unavailableOfferings *linodecache.UnavailableOfferings
	instanceCache        *cache.Cache
}

func NewDefaultProvider(
	region string,
	recorder events.Recorder,
	client sdk.LinodeAPI,
	unavailableOfferings *linodecache.UnavailableOfferings,
	instanceCache *cache.Cache,
) *DefaultProvider {
	return &DefaultProvider{
		region:               region,
		recorder:             recorder,
		client:               client,
		unavailableOfferings: unavailableOfferings,
		instanceCache:        instanceCache,
	}
}

func (p *DefaultProvider) Create(ctx context.Context, nodeClass *v1.LinodeNodeClass, nodeClaim *karpv1.NodeClaim, tags map[string]string, instanceTypes []*cloudprovider.InstanceType) (*Instance, error) {
	instanceTypes, err := utils.FilterInstanceTypes(ctx, instanceTypes, nodeClaim)
	if err != nil {
		return nil, err
	}
	cheapestType, err := utils.CheapestInstanceType(instanceTypes)
	if err != nil {
		return nil, err
	}
	// Merge tags from NodeClaim and LinodeNodeClass
	tagList := nodeClass.Spec.Tags
	for k, v := range tags {
		tagList = append(tagList, fmt.Sprintf("%s=%s", k, v))
	}

	if nodeClass.Spec.InstanceMode == nil {
		nodeClass.Spec.InstanceMode = &v1.InstanceMode{}
	}
	instanceMode := nodeClass.Spec.InstanceMode
	if instanceMode.Image == "" {
		instanceMode.Image = defaultImage
	}

	createOpts := linodego.InstanceCreateOptions{
		Label:           fmt.Sprintf("%s-%s", nodeClaim.Name, uuid.NewString()[0:8]),
		Region:          p.region,
		Type:            cheapestType.Name,
		RootPass:        uuid.NewString(),
		AuthorizedKeys:  instanceMode.AuthorizedKeys,
		AuthorizedUsers: instanceMode.AuthorizedUsers,
		Image:           instanceMode.Image,
		BackupsEnabled:  instanceMode.BackupsEnabled,
		Tags:            utils.DedupeTags(tagList),
		// NOTE: Disk encryption may not currently be available to all users.
		DiskEncryption: instanceMode.DiskEncryption,
		SwapSize:       instanceMode.SwapSize,
		// TODO: maybe add LinodeInterface options here in the future for custom networking setups
	}

	if instanceMode.FirewallID != nil {
		createOpts.FirewallID = *instanceMode.FirewallID
	}

	if instanceMode.PlacementGroup != nil {
		createOpts.PlacementGroup = &linodego.InstanceCreatePlacementGroupOptions{
			ID:            instanceMode.PlacementGroup.ID,
			CompliantOnly: instanceMode.PlacementGroup.CompliantOnly,
		}
	}

	instance, err := p.client.CreateInstance(ctx, createOpts)
	// Update the offerings cache based on the error returned from the CreateInstance call.
	utils.UpdateUnavailableOfferingsCache(
		ctx,
		err,
		p.region,
		cheapestType,
		p.unavailableOfferings,
	)
	if err != nil {
		return nil, cloudprovider.NewCreateError(err, "InstanceCreationFailed", fmt.Sprintf("Failed to create Linode instance: %s", err.Error()))
	}

	return NewInstance(ctx, instance), nil
}

func (p *DefaultProvider) Get(ctx context.Context, id string, opts ...Options) (*Instance, error) {
	skipCache := option.Resolve(opts...).SkipCache
	if !skipCache {
		if i, ok := p.instanceCache.Get(id); ok {
			return i.(*Instance), nil
		}
	}

	intID, err := strconv.Atoi(id)
	if err != nil {
		return nil, fmt.Errorf("invalid instance id %s, %w", id, err)
	}

	linodeInstance, err := p.client.GetInstance(ctx, intID)
	if linodego.IsNotFound(err) {
		p.instanceCache.Delete(id)
		return nil, cloudprovider.NewNodeClaimNotFoundError(err)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get linode instance, %w", err)
	}

	instances, err := instancesFromLinodeInstances(ctx, []linodego.Instance{*linodeInstance})
	if err != nil {
		return nil, fmt.Errorf("getting instances from lindoe instance, %w", err)
	}

	if len(instances) != 1 {
		return nil, fmt.Errorf("expected a single instance, %w", err)
	}
	p.instanceCache.SetDefault(id, instances[0])

	return instances[0], nil
}

func (p *DefaultProvider) List(ctx context.Context) ([]*Instance, error) {
	filter := linodego.Filter{}
	filter.AddField(linodego.Contains, "tags", []string{karpv1.NodePoolLabelKey, apis.Group + "/linodenodeclass"})
	filterJSON, err := filter.MarshalJSON()
	if err != nil {
		return nil, fmt.Errorf("failed to marshal filter: %w", err)
	}
	linodeInstances, err := p.client.ListInstances(ctx, linodego.NewListOptions(0, string(filterJSON)))
	if err != nil {
		return nil, fmt.Errorf("failed to list linode instances, %w", err)
	}
	instances, err := instancesFromLinodeInstances(ctx, linodeInstances)
	for _, it := range instances {
		p.instanceCache.SetDefault(strconv.Itoa(it.ID), it)
	}

	return instances, cloudprovider.IgnoreNodeClaimNotFoundError(err)
}

func (p *DefaultProvider) Delete(ctx context.Context, id string) error {
	out, err := p.Get(ctx, id, SkipCache)
	if err != nil {
		return err
	}
	// Check if the instance is already shutting-down to reduce the number of
	// terminate-instance calls we make thereby reducing our overall QPS.
	if out.Status != linodego.InstanceDeleting {
		intID, err := strconv.Atoi(id)
		if err != nil {
			return fmt.Errorf("invalid instance id %s, %w", id, err)
		}

		if err := p.client.DeleteInstance(ctx, intID); err != nil {
			return err
		}
	}
	return nil
}

// NOTE: Linode's API only supports creating tags one at a time. This might be a problem if we want to add multiple tags at once.
func (p *DefaultProvider) CreateTags(ctx context.Context, id string, tags map[string]string) error {
	intId, err := strconv.Atoi(id)
	if err != nil {
		return fmt.Errorf("invalid instance id %s, %w", id, err)
	}
	for k, v := range tags {
		// Ensures that no more than 1 CreateTag call is made per second.
		time.Sleep(time.Second)
		if _, err := p.client.CreateTag(ctx, linodego.TagCreateOptions{
			Linodes: []int{intId},
			Label:   fmt.Sprintf("%s=%s", k, v),
		}); err != nil {
			if linodego.IsNotFound(err) {
				return cloudprovider.NewNodeClaimNotFoundError(fmt.Errorf("tagging instance, %w", err))
			}
			return fmt.Errorf("tagging instance, %w", err)
		}
	}

	return nil
}

func (p *DefaultProvider) UpdateTags(ctx context.Context, id string, tags []string) error {
	intID, err := strconv.Atoi(id)
	if err != nil {
		return fmt.Errorf("invalid instance id %s, %w", id, err)
	}
	if _, err := p.client.UpdateInstance(ctx, intID, linodego.InstanceUpdateOptions{Tags: tags}); err != nil {
		if linodego.IsNotFound(err) {
			return cloudprovider.NewNodeClaimNotFoundError(fmt.Errorf("updating instance tags, %w", err))
		}
		return fmt.Errorf("updating instance tags, %w", err)
	}
	p.instanceCache.Delete(id)
	return nil
}

func instancesFromLinodeInstances(ctx context.Context, instances []linodego.Instance) ([]*Instance, error) {
	if len(instances) == 0 {
		return nil, cloudprovider.NewNodeClaimNotFoundError(fmt.Errorf("instance not found"))
	}
	return lo.Map(instances, func(i linodego.Instance, _ int) *Instance { inst := i; return NewInstance(ctx, &inst) }), nil
}
