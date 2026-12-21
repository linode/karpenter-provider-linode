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

package lke

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/awslabs/operatorpkg/option"
	"github.com/linode/linodego/v3"
	"github.com/patrickmn/go-cache"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/keymutex"
	"sigs.k8s.io/controller-runtime/pkg/log"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/events"
	"sigs.k8s.io/karpenter/pkg/scheduling"

	"github.com/linode/karpenter-provider-linode/pkg/apis/v1beta1"
	linodecache "github.com/linode/karpenter-provider-linode/pkg/cache"
	sdk "github.com/linode/karpenter-provider-linode/pkg/linode"
	"github.com/linode/karpenter-provider-linode/pkg/providers/instance"
	"github.com/linode/karpenter-provider-linode/pkg/utils"
)

const (
	DefaultCreateDeadline               = 10 * time.Second
	DefaultTagVerificationTimeout       = 4 * time.Second
	DefaultRetryDelay                   = 2 * time.Second
	DefaultBackoffBase                  = 10 * time.Second
	DefaultBackoffMax                   = 5 * time.Minute
	lkeLabelsTaintsWaitingTaintKey      = "lke.linode.com/labels-taints"
	lkeLabelsTaintsWaitingTaintValue    = "waiting"
	lkeEnterpriseCiliumNotReadyTaintKey = "node.cilium.io/agent-not-ready"
	lkeEnterpriseUninitializedTaintKey  = "node.cluster.x-k8s.io/uninitialized"
	lkePlanUnavailableReasonFormat      = "The Linode plan %s is not currently available in the selected region"
)

var defaultPoolUpdateStrategy = linodego.LKENodePoolOnRecycle

var commonKnownEphemeralTaints = []corev1.Taint{
	{
		Key:    lkeLabelsTaintsWaitingTaintKey,
		Value:  lkeLabelsTaintsWaitingTaintValue,
		Effect: corev1.TaintEffectNoSchedule,
	},
	{
		Key:    corev1.TaintNodeNetworkUnavailable,
		Effect: corev1.TaintEffectNoSchedule,
	},
}

var enterpriseKnownEphemeralTaints = []corev1.Taint{
	{
		Key:    lkeEnterpriseCiliumNotReadyTaintKey,
		Effect: corev1.TaintEffectNoSchedule,
	},
	{
		Key:    lkeEnterpriseUninitializedTaintKey,
		Effect: corev1.TaintEffectNoSchedule,
	},
}

// RegisterKnownEphemeralTaints configures Karpenter's scheduling model before
// controllers start. LKE removes these taints as each node finishes bootstrap.
func RegisterKnownEphemeralTaints(clusterTier linodego.LKEVersionTier) {
	registerKnownEphemeralTaints(commonKnownEphemeralTaints)
	if clusterTier == linodego.LKEVersionEnterprise {
		registerKnownEphemeralTaints(enterpriseKnownEphemeralTaints)
	}
}

func registerKnownEphemeralTaints(taints []corev1.Taint) {
	for _, taint := range taints {
		if slices.ContainsFunc(scheduling.KnownEphemeralTaints, func(knownTaint corev1.Taint) bool {
			return knownTaint.Key == taint.Key &&
				knownTaint.Value == taint.Value &&
				knownTaint.Effect == taint.Effect
		}) {
			continue
		}
		scheduling.KnownEphemeralTaints = append(scheduling.KnownEphemeralTaints, taint)
	}
}

var ErrNodesProvisioning = errors.New("nodes provisioning")
var ErrNoClaimableInstance = errors.New("no claimable instance")
var ErrClaimFailed = errors.New("claim failed")
var ErrPoolScaleFailed = errors.New("pool scale failed")
var ErrCreateTimeout = errors.New("timed out waiting for claimable instance")

// poolRequestError marks a failure of an LKE node pool API request (list, create or update) as
// opposed to instance-level failures, which must not put the whole pool into backoff.
type poolRequestError struct{ error }

func (e *poolRequestError) Unwrap() error { return e.error }

type DefaultProvider struct {
	clusterID            int
	clusterTier          linodego.LKEVersionTier
	clusterName          string
	region               string
	recorder             events.Recorder
	client               sdk.LinodeAPI
	unavailableOfferings *linodecache.UnavailableOfferings
	nodeCache            *cache.Cache
	deleteBackoff        *utils.BackoffTracker
	poolBackoff          *utils.BackoffTracker
	poolMutex            keymutex.KeyMutex
	config               ProviderConfig
}

type ProviderConfig struct {
	CreateDeadline         time.Duration
	TagVerificationTimeout time.Duration
	RetryDelay             time.Duration
	// BackoffBase and BackoffMax bound the exponential backoff applied to repeated retryable
	// LKE node pool API failures (delete, and pool create/update during Create).
	BackoffBase time.Duration
	BackoffMax  time.Duration
}

func NewDefaultProvider(
	clusterID int,
	clusterTier linodego.LKEVersionTier,
	clusterName string,
	region string,
	recorder events.Recorder,
	client sdk.LinodeAPI,
	unavailableOfferings *linodecache.UnavailableOfferings,
	nodePoolCache *cache.Cache,
	config ProviderConfig,
) *DefaultProvider {
	if config.CreateDeadline == 0 {
		config.CreateDeadline = DefaultCreateDeadline
	}
	if config.TagVerificationTimeout == 0 {
		config.TagVerificationTimeout = DefaultTagVerificationTimeout
	}
	if config.RetryDelay == 0 {
		config.RetryDelay = DefaultRetryDelay
	}
	if config.BackoffBase == 0 {
		config.BackoffBase = DefaultBackoffBase
	}
	if config.BackoffMax == 0 {
		config.BackoffMax = DefaultBackoffMax
	}
	return &DefaultProvider{
		clusterID:            clusterID,
		clusterTier:          clusterTier,
		clusterName:          clusterName,
		region:               region,
		recorder:             recorder,
		client:               client,
		unavailableOfferings: unavailableOfferings,
		nodeCache:            nodePoolCache,
		deleteBackoff:        utils.NewBackoffTracker(config.BackoffBase, config.BackoffMax),
		poolBackoff:          utils.NewBackoffTracker(config.BackoffBase, config.BackoffMax),
		poolMutex:            keymutex.NewHashed(0),
		config:               config,
	}
}

func (p *DefaultProvider) Create(ctx context.Context, nodeClass *v1beta1.LinodeNodeClass, nodeClaim *karpv1.NodeClaim, tags map[string]string, instanceTypes []*cloudprovider.InstanceType) (*instance.Instance, error) {
	if err := utils.ValidateTagLengths(utils.MapToTagList(tags)); err != nil {
		return nil, cloudprovider.NewCreateError(
			err,
			"NodePoolTagValidationFailed",
			fmt.Sprintf("LKE node pool tag validation failed: %s", err),
		)
	}

	instanceType, err := p.resolveCreateInstanceType(ctx, instanceTypes, nodeClaim)
	if err != nil {
		return nil, err
	}

	existingInstance, err := p.lookupExistingInstance(ctx, nodeClaim)
	if err != nil && !errors.Is(err, utils.ErrInstanceNotFound) {
		return nil, err
	}
	if existingInstance != nil {
		return existingInstance, nil
	}

	version, err := p.ClusterVersion(ctx)
	if err != nil {
		return nil, err
	}
	if err := utils.ValidateTagLengths([]string{v1beta1.LKEK8sVersionTagKey + "=" + version}); err != nil {
		return nil, fmt.Errorf("validating LKE version tag: %w", err)
	}
	poolKey := makePoolKey(nodeClaim.Labels[karpv1.NodePoolLabelKey], instanceType)
	if err := p.poolBackoff.Check(poolKey, fmt.Sprintf("LKE node pool %s", poolKey)); err != nil {
		return nil, cloudprovider.NewCreateError(err, "NodePoolBackingOff", fmt.Sprintf("Backing off after repeated LKE node pool API failures: %s", err))
	}
	deadline := time.Now().Add(p.config.CreateDeadline)
	// Last node pool API failure of the most recent attempt. It is recorded once per Create call,
	// not per attempt, so the in-call retries below don't escalate the backoff on their own.
	var poolErr error
	defer func() { p.recordPoolFailure(poolKey, poolErr) }()
	// Keep successful capacity mutations across retries while discovery catches up.
	createdPool, scaledOnce := false, false
	// Last actionable retry failure; defaults to the expected wait so the timeout always has a cause.
	lastRetryErr := ErrNoClaimableInstance
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		inst, err := p.attemptCreate(ctx, nodeClass, nodeClaim, tags, instanceType, poolKey, version, &createdPool, &scaledOnce)
		poolErr = p.observePoolAttempt(poolKey, err)
		if err != nil {
			if isRetryableCreateError(err) || utils.IsRetryableError(err) {
				// Waiting for a scaled node to appear is expected; only record real failures
				// so the timeout message reports the last actionable error.
				if !errors.Is(err, ErrNoClaimableInstance) {
					lastRetryErr = err
					log.FromContext(ctx).V(1).Info("retrying LKE nodeclaim creation", "nodeclaim", nodeClaim.Name, "instanceType", instanceType, "error", err.Error())
				}
				time.Sleep(p.config.RetryDelay)
				continue
			}
			return nil, err
		}
		return inst, nil
	}

	return nil, cloudprovider.NewCreateError(
		fmt.Errorf("%w for nodeclaim %s: %w", ErrCreateTimeout, nodeClaim.Name, lastRetryErr),
		"NodePoolProvisioning",
		fmt.Sprintf("Timed out waiting for LKE instance to become available: %s", lastRetryErr),
	)
}

// ClusterVersion retrieves the current control-plane version rather than caching it at startup.
func (p *DefaultProvider) ClusterVersion(ctx context.Context) (string, error) {
	if p.clusterID == 0 {
		return "", fmt.Errorf("LKE cluster ID is not configured")
	}
	cluster, err := p.client.GetLKECluster(ctx, p.clusterID)
	if err != nil {
		return "", fmt.Errorf("getting LKE cluster %d: %w", p.clusterID, err)
	}
	if cluster == nil || cluster.K8sVersion == "" {
		return "", fmt.Errorf("LKE cluster %d has no Kubernetes version", p.clusterID)
	}
	return cluster.K8sVersion, nil
}

// observePoolAttempt returns the node pool API failure behind an attempt's error, if any. An attempt
// that reached the pool successfully resolves any earlier failure, so the backoff is cleared.
func (p *DefaultProvider) observePoolAttempt(poolKey string, err error) error {
	var reqErr *poolRequestError
	switch {
	case errors.As(err, &reqErr):
		return reqErr.error
	case err == nil || errors.Is(err, ErrNoClaimableInstance):
		p.poolBackoff.Clear(poolKey)
	}
	return nil
}

func (p *DefaultProvider) recordPoolFailure(poolKey string, poolErr error) {
	if poolErr != nil && utils.IsRetryableError(poolErr) {
		p.poolBackoff.RecordFailure(poolKey, poolErr)
	}
}

func (p *DefaultProvider) resolveCreateInstanceType(ctx context.Context, instanceTypes []*cloudprovider.InstanceType, nodeClaim *karpv1.NodeClaim) (string, error) {
	filteredInstanceTypes, err := utils.FilterInstanceTypes(ctx, instanceTypes, nodeClaim)
	if err != nil {
		return "", err
	}
	cheapestType, err := utils.CheapestInstanceType(filteredInstanceTypes)
	if err != nil {
		return "", err
	}
	return cheapestType.Name, nil
}

func (p *DefaultProvider) lookupExistingInstance(ctx context.Context, nodeClaim *karpv1.NodeClaim) (*instance.Instance, error) {
	existingInstance, err := utils.LookupInstanceByTag(ctx, p.client, utils.NodeClaimTag(nodeClaim.Name))
	if err != nil {
		return nil, err
	}
	log.FromContext(ctx).V(1).Info("found existing instance for nodeclaim", "instanceID", existingInstance.ID, "nodeclaim", nodeClaim.Name)
	return p.hydrateInstanceFromLinode(ctx, existingInstance)
}

func (p *DefaultProvider) attemptCreate(ctx context.Context, nodeClass *v1beta1.LinodeNodeClass, nodeClaim *karpv1.NodeClaim, tags map[string]string, instanceType, poolKey, version string, createdPool, scaledOnce *bool) (*instance.Instance, error) {
	logger := log.FromContext(ctx)
	var createdInstance *instance.Instance
	err := p.withPoolLock(ctx, poolKey, func() error {
		// Recheck under the lock on every retry to recover instances claimed by an earlier attempt.
		existingInstance, err := p.lookupExistingInstance(ctx, nodeClaim)
		if err != nil && !errors.Is(err, utils.ErrInstanceNotFound) {
			return err
		}
		if existingInstance != nil {
			createdInstance = existingInstance
			return nil
		}

		pool, err := p.findOrCreatePool(ctx, nodeClaim, tags, instanceType, version, createdPool)
		if err != nil {
			if cloudprovider.IsInsufficientCapacityError(err) {
				return err
			}
			return cloudprovider.NewCreateError(&poolRequestError{err}, "NodePoolCreationFailed", fmt.Sprintf("Failed to find or create LKE node pool: %s", err.Error()))
		}

		worker, err := p.findClaimableInstance(ctx, pool, nodeClaim.Name)
		if err != nil && !isRetryableCreateError(err) {
			return err
		}

		if worker != nil {
			workerVersion := version
			if p.clusterTier == linodego.LKEVersionEnterprise && pool.K8sVersion != nil {
				workerVersion = *pool.K8sVersion
			}
			workerTags := utils.TagListToMap(worker.Tags)
			if workerTags[v1beta1.NodeClaimTagKey] == utils.NormalizeNodeClaimTagValue(nodeClaim.Name) {
				// A retry must retain the version recorded when this worker was first claimed.
				workerVersion = workerTags[v1beta1.LKEK8sVersionTagKey]
			}
			claimedInstance, err := p.claimInstance(ctx, worker, nodeClaim, nodeClass, pool, workerVersion)
			if err != nil {
				return fmt.Errorf("%w: claiming instance %d: %w", ErrClaimFailed, worker.ID, err)
			}
			createdInstance = instance.NewLKEInstance(claimedInstance.ID, pool.Type, claimedInstance.Tags, p.region, claimedInstance.Created)
			createdInstance.LKEK8sVersion = workerVersion
			p.cacheNode(createdInstance)
			return nil
		}

		if *createdPool || *scaledOnce {
			return ErrNoClaimableInstance
		}

		// TODO: Remove when an unavailable capacity signal exists for LKENodePool update.
		if err := p.checkPlanAvailability(ctx, instanceType); err != nil {
			return err
		}

		_, err = p.client.UpdateLKENodePool(ctx, p.clusterID, pool.ID, linodego.LKENodePoolUpdateOptions{Count: pool.Count + 1})
		if err != nil {
			logger.Error(err, "failed to scale pool", "poolID", pool.ID)
			// Scale errors can describe networking or request limits, so they must not invalidate the offering.
			// Non-retryable errors can't succeed on retry, so fail immediately.
			if !utils.IsRetryableError(err) {
				return cloudprovider.NewCreateError(fmt.Errorf("scaling LKE node pool %d: %w", pool.ID, err), "NodePoolScaleFailed", fmt.Sprintf("Failed to scale LKE node pool %d: %s", pool.ID, err.Error()))
			}
			return &poolRequestError{fmt.Errorf("%w: scaling LKE node pool %d: %w", ErrPoolScaleFailed, pool.ID, err)}
		}
		*scaledOnce = true
		return ErrNoClaimableInstance
	})
	return createdInstance, err
}

// checkPlanAvailability returns an insufficient capacity error when the region explicitly reports the plan as
// unavailable or when the plan is missing from the response. Lookup failures fail open so scaling can still be attempted.
func (p *DefaultProvider) checkPlanAvailability(ctx context.Context, instanceType string) error {
	var err error
	availability, err := p.client.GetRegionAvailability(ctx, p.region)
	if err != nil {
		log.FromContext(ctx).V(1).Info("failed to check region availability before scaling pool; proceeding anyway", "region", p.region, "instanceType", instanceType, "error", err.Error())
		return nil
	}

	for _, a := range availability {
		if a.Plan == instanceType {
			if a.Available {
				return nil
			}
			break
		}
	}

	err = fmt.Errorf("instance type %s is not available in region %s", instanceType, p.region)
	p.unavailableOfferings.MarkUnavailable(ctx, err.Error(), instanceType, p.region)
	return cloudprovider.NewInsufficientCapacityError(err)
}

func (p *DefaultProvider) withPoolLock(ctx context.Context, key string, fn func() error) error {
	p.poolMutex.LockKey(key)
	defer func() {
		if err := p.poolMutex.UnlockKey(key); err != nil {
			log.FromContext(ctx).Error(err, "failed to unlock pool mutex", "key", key)
		}
	}()
	return fn()
}

func (p *DefaultProvider) findOrCreatePool(ctx context.Context, nodeClaim *karpv1.NodeClaim, tags map[string]string, instanceType, version string, createdPool *bool) (*linodego.LKENodePool, error) {
	// Step 1: Find existing pool
	pools, err := p.client.ListLKENodePools(ctx, p.clusterID, nil)
	if err != nil {
		return nil, fmt.Errorf("listing node pools: %w", err)
	}
	karpenterNodePoolName := nodeClaim.Labels[karpv1.NodePoolLabelKey]
	for i := range pools {
		pool := &pools[i]
		if p.matchesPoolKey(pool, instanceType, karpenterNodePoolName) {
			if err := p.reconcilePoolVersion(ctx, version, pool); err != nil {
				return nil, err
			}
			return pool, nil
		}
	}

	// Step 2: Create new pool
	tagList := utils.MapToTagList(tags)
	tagList = utils.DedupeTags(tagList)

	createOpts := linodego.LKENodePoolCreateOptions{
		Count:  1,
		Type:   instanceType,
		Tags:   tagList,
		Labels: lkeLabelsFromNodeClaim(nodeClaim),
		Taints: convertToLkeTaints(nodeClaim.Spec.Taints),
	}
	// Leave FirewallID unset so LKE associates the cluster's default Firewall.
	// Pool versions and update strategies are Enterprise-only; Standard pools inherit the control-plane version.
	if p.clusterTier == linodego.LKEVersionEnterprise {
		createOpts.K8sVersion = &version
		createOpts.UpdateStrategy = &defaultPoolUpdateStrategy
	}

	pool, err := p.client.CreateLKENodePool(ctx, p.clusterID, createOpts)
	if err != nil {
		err = fmt.Errorf("creating node pool: %w", err)
		if isPlanUnavailableError(err, instanceType) {
			err = fmt.Errorf("creating LKE node pool for instance type %s, %w", instanceType, err)
			p.unavailableOfferings.MarkUnavailable(ctx, err.Error(), instanceType, p.region)
			return nil, cloudprovider.NewInsufficientCapacityError(err)
		}
		if linodego.ErrHasStatus(err, http.StatusBadRequest) {
			// Surface 400s that are not recognized as plan-unavailable so a reworded
			// Linode capacity message does not silently disable offering fallback.
			log.FromContext(ctx).Info("pool create rejected with an unrecognized 400; not treating as insufficient capacity", "instanceType", instanceType, "error", err.Error())
		}
		return nil, err
	}
	if createdPool != nil {
		*createdPool = true
	}
	return pool, nil
}

func isPlanUnavailableError(err error, instanceType string) bool {
	if !linodego.ErrHasStatus(err, http.StatusBadRequest) {
		return false
	}

	var apiErr *linodego.Error
	if !errors.As(err, &apiErr) || apiErr.Response == nil || apiErr.Response.Body == nil {
		return false
	}

	body, readErr := io.ReadAll(apiErr.Response.Body)
	apiErr.Response.Body = io.NopCloser(bytes.NewReader(body))
	if readErr != nil {
		return false
	}

	var apiError linodego.APIError
	if err := json.Unmarshal(body, &apiError); err != nil || len(apiError.Errors) != 1 {
		return false
	}

	reason := apiError.Errors[0]
	return reason.Field == "type" && strings.HasPrefix(reason.Reason, fmt.Sprintf(lkePlanUnavailableReasonFormat, instanceType))
}

func (p *DefaultProvider) matchesPoolKey(pool *linodego.LKENodePool, instanceType, nodePoolName string) bool {
	if pool.Type != instanceType {
		return false
	}
	if !isKarpenterManagedPool(pool) {
		return false
	}
	tags := utils.TagListToMap(pool.Tags)
	return tags[karpv1.NodePoolLabelKey] == nodePoolName
}

// reconcilePoolVersion pins an Enterprise pool to the cluster version. Standard pools have no version of their own,
// and they never report one, so updating them would only repeat a no-op API call on every launch.
func (p *DefaultProvider) reconcilePoolVersion(ctx context.Context, version string, pool *linodego.LKENodePool) error {
	if p.clusterTier != linodego.LKEVersionEnterprise {
		return nil
	}
	if pool.K8sVersion != nil && *pool.K8sVersion == version {
		return nil
	}
	_, err := p.client.UpdateLKENodePool(ctx, p.clusterID, pool.ID, linodego.LKENodePoolUpdateOptions{
		K8sVersion:     &version,
		UpdateStrategy: &defaultPoolUpdateStrategy,
	})
	if err != nil {
		return fmt.Errorf("updating node pool %d kubernetes version: %w", pool.ID, err)
	}
	p.nodeCache.Delete(fmt.Sprintf("%d-%d", p.clusterID, pool.ID))
	return nil
}

func (p *DefaultProvider) findClaimableInstance(ctx context.Context, pool *linodego.LKENodePool, nodeClaimName string) (*linodego.Instance, error) {
	claimOwner := utils.NormalizeNodeClaimTagValue(nodeClaimName)
	if p.clusterTier == linodego.LKEVersionEnterprise {
		return p.findClaimableInstanceEnterprise(ctx, pool, claimOwner)
	}
	return p.findClaimableInstanceStandard(ctx, pool, claimOwner)
}

// claimableBy reports whether claimOwner can use a worker: it is unclaimed or already claimed by
// claimOwner. A retry can find its own worker because LIST is cached and can miss a fresh tag.
// Pass tags from GET when deciding ownership.
func claimableBy(tags []string, claimOwner string) bool {
	owner, claimed := utils.TagListToMap(tags)[v1beta1.NodeClaimTagKey]
	return !claimed || owner == claimOwner
}

func (p *DefaultProvider) findClaimableInstanceStandard(ctx context.Context, pool *linodego.LKENodePool, claimOwner string) (*linodego.Instance, error) {
	freshPool, err := p.client.GetLKENodePool(ctx, p.clusterID, pool.ID)
	if err != nil {
		return nil, fmt.Errorf("getting node pool %d: %w", pool.ID, err)
	}

	nodesProvisioning := false
	for _, node := range freshPool.Linodes {
		// Don't return early - we need to check all nodes for claimable instances first
		if node.InstanceID == 0 {
			nodesProvisioning = true
			continue
		}

		linodeInstance, err := p.client.GetInstance(ctx, node.InstanceID)
		if err != nil {
			if linodego.IsNotFound(err) {
				continue
			}
			return nil, fmt.Errorf("getting instance %d: %w", node.InstanceID, err)
		}

		// Skip workers claimed by another NodeClaim.
		if claimableBy(linodeInstance.Tags, claimOwner) {
			return linodeInstance, nil
		}
	}

	if nodesProvisioning {
		return nil, ErrNodesProvisioning
	}

	return nil, ErrNoClaimableInstance
}

func (p *DefaultProvider) findClaimableInstanceEnterprise(ctx context.Context, pool *linodego.LKENodePool, claimOwner string) (*linodego.Instance, error) {
	// Use Linode's automatic nodepool=<id> tag for enterprise discovery
	// Repeated tag predicates need an explicit conjunction to avoid overwriting each other.
	filter := linodego.Filter{Operator: "+and"}
	filter.AddField(linodego.Contains, "tags", fmt.Sprintf("nodepool=%d", pool.ID))
	filter.AddField(linodego.Contains, "tags", fmt.Sprintf("lke%d", p.clusterID))
	filter.AddField(linodego.Contains, "tags", fmt.Sprintf("%v=%v", v1beta1.LabelLKEManaged, "true"))
	filterJSON, err := filter.MarshalJSON()
	if err != nil {
		return nil, fmt.Errorf("building filter: %w", err)
	}

	instances, err := p.client.ListInstances(ctx, linodego.NewListOptions(0, string(filterJSON)))
	if err != nil {
		return nil, fmt.Errorf("listing instances: %w", err)
	}

	for i := range instances {
		listedInstance := instances[i]
		if listedInstance.Type != pool.Type || !claimableBy(listedInstance.Tags, claimOwner) {
			continue
		}

		linodeInstance, err := p.client.GetInstance(ctx, listedInstance.ID)
		if err != nil {
			if linodego.IsNotFound(err) {
				continue
			}
			return nil, fmt.Errorf("getting instance %d: %w", listedInstance.ID, err)
		}
		// LIST can return stale tags. Reuse a worker confirmed to belong to this claim.
		if claimableBy(linodeInstance.Tags, claimOwner) {
			return linodeInstance, nil
		}
	}

	return nil, ErrNoClaimableInstance
}

func (p *DefaultProvider) claimInstance(ctx context.Context, linodeInstance *linodego.Instance, nodeClaim *karpv1.NodeClaim, nodeClass *v1beta1.LinodeNodeClass, pool *linodego.LKENodePool, version string) (*linodego.Instance, error) {
	newTags := lo.Assign(
		utils.TagListToMap(linodeInstance.Tags),
		utils.TagListToMap(pool.Tags),
		utils.TagListToMap(nodeClass.Spec.Tags),
		map[string]string{
			v1beta1.NodeClaimTagKey: utils.NormalizeNodeClaimTagValue(nodeClaim.Name),
		},
	)
	if version != "" {
		newTags[v1beta1.LKEK8sVersionTagKey] = version
	}
	finalTags := append(utils.MapToTagList(newTags), utils.OpaqueTags(linodeInstance.Tags)...)
	finalTags = append(finalTags, utils.OpaqueTags(nodeClass.Spec.Tags)...)
	finalTags = utils.DedupeTags(finalTags)
	slices.Sort(finalTags)

	_, err := p.client.UpdateInstance(ctx, linodeInstance.ID, linodego.InstanceUpdateOptions{
		Tags: finalTags,
	})
	if err != nil {
		return nil, fmt.Errorf("updating instance tags: %w", err)
	}

	return p.verifyTagsApplied(ctx, linodeInstance.ID, nodeClaim.Name)
}

func (p *DefaultProvider) verifyTagsApplied(ctx context.Context, instanceID int, nodeClaimName string) (*linodego.Instance, error) {
	deadline := time.Now().Add(p.config.TagVerificationTimeout)
	expectedTag := utils.NodeClaimTag(nodeClaimName)

	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}

		inst, err := p.client.GetInstance(ctx, instanceID)
		if err != nil {
			if utils.IsRetryableError(err) || linodego.IsNotFound(err) {
				time.Sleep(p.config.RetryDelay)
				continue
			}
			return nil, fmt.Errorf("getting instance %d: %w", instanceID, err)
		}

		if slices.Contains(inst.Tags, expectedTag) {
			return inst, nil
		}
		time.Sleep(p.config.RetryDelay)
	}

	return nil, fmt.Errorf("timed out verifying tags on instance %d", instanceID)
}

func (p *DefaultProvider) hydrateInstanceFromLinode(_ context.Context, linodeInstance *linodego.Instance) (*instance.Instance, error) {
	linodeInstanceID := strconv.Itoa(linodeInstance.ID)
	if cached, found := p.nodeCache.Get(linodeInstanceID); found {
		return cached.(*instance.Instance), nil
	}

	inst := &instance.Instance{
		ID:            linodeInstance.ID,
		Created:       linodeInstance.Created,
		Region:        p.region,
		Type:          linodeInstance.Type,
		Tags:          linodeInstance.Tags,
		LKEK8sVersion: utils.TagListToMap(linodeInstance.Tags)[v1beta1.LKEK8sVersionTagKey],
	}
	p.cacheNode(inst)
	return inst, nil
}

func (p *DefaultProvider) Get(ctx context.Context, id string, opts ...instance.Options) (*instance.Instance, error) {
	options := option.Resolve(opts...)
	cacheKey := id
	if !options.SkipCache {
		if cached, found := p.nodeCache.Get(cacheKey); found {
			return cached.(*instance.Instance), nil
		}
	}
	instanceID, err := strconv.Atoi(id)
	if err != nil {
		return nil, cloudprovider.NewNodeClaimNotFoundError(fmt.Errorf("parsing instance ID: %w", err))
	}
	linodeInstance, err := p.client.GetInstance(ctx, instanceID)
	if err != nil {
		if linodego.IsNotFound(err) {
			return nil, cloudprovider.NewNodeClaimNotFoundError(err)
		}
		return nil, fmt.Errorf("getting instance %d: %w", instanceID, err)
	}
	inst := &instance.Instance{
		ID:      linodeInstance.ID,
		Created: linodeInstance.Created,
		Region:  p.region,
		Type:    linodeInstance.Type,
		Tags:    linodeInstance.Tags,
	}
	p.cacheNode(inst)
	return inst, nil
}

func (p *DefaultProvider) List(ctx context.Context) ([]*instance.Instance, error) {
	filter := linodego.Filter{Operator: "+and"}
	filter.AddField(linodego.Contains, "tags", fmt.Sprintf("%s=%s", v1beta1.LabelLKEManaged, "true"))
	if p.clusterTier == linodego.LKEVersionEnterprise {
		filter.AddField(linodego.Contains, "tags", fmt.Sprintf("lke%d", p.clusterID))
	}
	filterJSON, err := filter.MarshalJSON()
	if err != nil {
		return nil, err
	}
	instances, err := p.client.ListInstances(ctx, linodego.NewListOptions(0, string(filterJSON)))
	if err != nil {
		return nil, err
	}
	var result []*instance.Instance
	for i := range instances {
		if p.clusterID != instances[i].LKEClusterID {
			continue
		}
		inst := &instance.Instance{
			ID:      instances[i].ID,
			Created: instances[i].Created,
			Region:  p.region,
			Type:    instances[i].Type,
			Tags:    instances[i].Tags,
		}
		result = append(result, inst)
		p.cacheNode(inst)
	}
	return result, nil
}

func isKarpenterManagedPool(pool *linodego.LKENodePool) bool {
	tags := utils.TagListToMap(pool.Tags)
	_, hasNodePoolLabel := tags[karpv1.NodePoolLabelKey]
	_, hasLKEManagedLabel := tags[v1beta1.LabelLKEManaged]
	return hasNodePoolLabel && hasLKEManagedLabel
}

// Delete removes the instance from its LKE node pool. Retryable failures (see isRetryableError,
// e.g. a 429 or 503) are retried with exponential backoff, and calls made while backing off fail
// fast without touching the Linode API.
func (p *DefaultProvider) Delete(ctx context.Context, id string) error {
	if err := p.checkDeleteBackoff(id); err != nil {
		return err
	}
	err := p.delete(ctx, id)
	p.recordDeleteResult(id, err)
	return err
}

func (p *DefaultProvider) checkDeleteBackoff(id string) error {
	return p.deleteBackoff.Check(id, fmt.Sprintf("deleting instance %s", id))
}

func (p *DefaultProvider) recordDeleteResult(id string, err error) {
	switch {
	case err == nil || cloudprovider.IsNodeClaimNotFoundError(err):
		p.deleteBackoff.Clear(id)
	case utils.IsRetryableError(err):
		p.deleteBackoff.RecordFailure(id, err)
	}
}

func (p *DefaultProvider) delete(ctx context.Context, id string) error {
	instanceID, err := strconv.Atoi(id)
	if err != nil {
		return cloudprovider.NewNodeClaimNotFoundError(fmt.Errorf("parsing instance ID: %w", err))
	}

	lkePool, err := p.findLKENodePoolFromLinodeInstanceID(ctx, instanceID)
	if err != nil {
		if cloudprovider.IsNodeClaimNotFoundError(err) {
			p.nodeCache.Delete(id)
		}
		return err
	}

	poolTags := utils.TagListToMap(lkePool.Tags)
	poolKey := makePoolKey(poolTags[karpv1.NodePoolLabelKey], lkePool.Type)
	return p.withPoolLock(ctx, poolKey, func() error {
		// The first lookup only identifies the lock key. Refresh membership after acquiring
		// the lock so a concurrent Create cannot make this decision from a stale snapshot.
		lkePool, err = p.findLKENodePoolFromLinodeInstanceID(ctx, instanceID)
		if err != nil {
			if cloudprovider.IsNodeClaimNotFoundError(err) {
				p.nodeCache.Delete(id)
			}
			return err
		}

		if len(lkePool.Linodes) <= 1 {
			if err := p.client.DeleteLKENodePool(ctx, p.clusterID, lkePool.ID); err != nil {
				if linodego.IsNotFound(err) {
					p.nodeCache.Delete(id)
					return cloudprovider.NewNodeClaimNotFoundError(err)
				}
				return err
			}
			p.nodeCache.Delete(id)
			return nil
		}

		poolNode, err := findNodeInPool(lkePool, instanceID)
		if err != nil {
			p.nodeCache.Delete(id)
			return cloudprovider.NewNodeClaimNotFoundError(err)
		}

		if err := p.client.DeleteLKENodePoolNode(ctx, p.clusterID, poolNode.ID); err != nil {
			if linodego.IsNotFound(err) {
				p.nodeCache.Delete(id)
				return cloudprovider.NewNodeClaimNotFoundError(err)
			}
			return err
		}
		p.nodeCache.Delete(id)
		return nil
	})
}

func isRetryableCreateError(err error) bool {
	return errors.Is(err, ErrNodesProvisioning) ||
		errors.Is(err, ErrNoClaimableInstance) ||
		errors.Is(err, ErrClaimFailed) ||
		errors.Is(err, ErrPoolScaleFailed)
}

func (p *DefaultProvider) CreateTags(ctx context.Context, id string, tags map[string]string) error {
	instanceID, err := strconv.Atoi(id)
	if err != nil {
		return fmt.Errorf("parsing instance ID: %w", err)
	}

	linodeInstance, err := p.client.GetInstance(ctx, instanceID)
	if err != nil {
		if linodego.IsNotFound(err) {
			return cloudprovider.NewNodeClaimNotFoundError(fmt.Errorf("getting instance %d: %w", instanceID, err))
		}
		return fmt.Errorf("getting instance %d: %w", instanceID, err)
	}

	newTags := append([]string{}, linodeInstance.Tags...)
	newTags = append(newTags, utils.MapToTagList(tags)...)
	newTags = utils.DedupeTags(newTags)

	_, err = p.client.UpdateInstance(ctx, instanceID, linodego.InstanceUpdateOptions{
		Tags: newTags,
	})
	if err != nil {
		if linodego.IsNotFound(err) {
			return cloudprovider.NewNodeClaimNotFoundError(fmt.Errorf("updating instance tags, %w", err))
		}
		return err
	}
	return nil
}

func (p *DefaultProvider) UpdateTags(ctx context.Context, id string, tags []string) error {
	instanceID, err := strconv.Atoi(id)
	if err != nil {
		return fmt.Errorf("parsing instance ID: %w", err)
	}

	if _, err = p.client.UpdateInstance(ctx, instanceID, linodego.InstanceUpdateOptions{Tags: tags}); err != nil {
		if linodego.IsNotFound(err) {
			return cloudprovider.NewNodeClaimNotFoundError(fmt.Errorf("updating instance tags, %w", err))
		}
		return fmt.Errorf("updating instance tags, %w", err)
	}
	p.nodeCache.Delete(id)
	return nil
}

func convertToLkeTaints(taints []corev1.Taint) []linodego.LKENodePoolTaint {
	res := make([]linodego.LKENodePoolTaint, 0, len(taints))
	for _, t := range taints {
		res = append(res, linodego.LKENodePoolTaint{
			Effect: linodego.LKENodePoolTaintEffect(t.Effect),
			Key:    t.Key,
			Value:  t.Value,
		})
	}
	return res
}

func lkeLabelsFromNodeClaim(nodeClaim *karpv1.NodeClaim) linodego.LKENodePoolLabels {
	if len(nodeClaim.Labels) == 0 {
		return nil
	}
	labels := make(linodego.LKENodePoolLabels, len(nodeClaim.Labels))
	for key, value := range nodeClaim.Labels {
		// LKE assigns the zone from the cluster region. Forwarding Karpenter's
		// topology label would make it a user label and can conflict with the
		// authoritative label applied to the registered Node.
		if key == corev1.LabelTopologyZone {
			continue
		}
		labels[key] = value
	}
	return labels
}

func (p *DefaultProvider) cacheNode(n *instance.Instance) {
	id := strconv.Itoa(n.ID)
	p.nodeCache.SetDefault(id, n)
}

func (p *DefaultProvider) findLKENodePoolFromLinodeInstanceID(ctx context.Context, instanceID int) (*linodego.LKENodePool, error) {
	pools, err := p.client.ListLKENodePools(ctx, p.clusterID, nil)
	if err != nil {
		if linodego.IsNotFound(err) {
			return nil, cloudprovider.NewNodeClaimNotFoundError(err)
		}
		return nil, err
	}
	for i := range pools {
		if !isKarpenterManagedPool(&pools[i]) {
			continue
		}
		for _, node := range pools[i].Linodes {
			if node.InstanceID == instanceID {
				return &pools[i], nil
			}
		}
	}
	return nil, cloudprovider.NewNodeClaimNotFoundError(fmt.Errorf("instance %d not found in any Karpenter-managed pool", instanceID))
}

func findNodeInPool(pool *linodego.LKENodePool, instanceID int) (*linodego.LKENodePoolLinode, error) {
	for _, node := range pool.Linodes {
		if node.InstanceID == instanceID {
			return &node, nil
		}
	}
	return nil, fmt.Errorf("instance %d not found in lke node pool %d", instanceID, pool.ID)
}

func makePoolKey(karpenterNodePoolName, instanceType string) string {
	return fmt.Sprintf("%s|%s", karpenterNodePoolName, instanceType)
}
