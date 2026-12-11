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

package utils

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/awslabs/operatorpkg/serrors"
	"github.com/linode/linodego/v2"
	"github.com/patrickmn/go-cache"
	"github.com/samber/lo"
	"sigs.k8s.io/controller-runtime/pkg/log"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/scheduling"

	"github.com/linode/karpenter-provider-linode/pkg/apis/v1beta1"
	linodecache "github.com/linode/karpenter-provider-linode/pkg/cache"
	sdk "github.com/linode/karpenter-provider-linode/pkg/linode"
	instancefilter "github.com/linode/karpenter-provider-linode/pkg/providers/instance/filter"
)

var (
	ErrInstanceNotFound = errors.New("instance not found")
	instanceIDRegex     = regexp.MustCompile(`(?P<Provider>.*)://(?P<InstanceID>.*)`)
)

const maxLinodeTagLength = 50

var restrictedTagKeys = map[string]struct{}{
	karpv1.NodePoolLabelKey:      {},
	v1beta1.LabelNodeClass:       {},
	v1beta1.LabelLKEManaged:      {},
	v1beta1.NodeClaimTagKey:      {},
	v1beta1.LKEK8sVersionTagKey:  {},
	v1beta1.LKEClusterNameTagKey: {},
	v1beta1.NameTagKey:           {},
}

// ParseInstanceID parses the provider ID stored on the node to get the instance ID
// associated with a node
func ParseInstanceID(providerID string) (string, error) {
	matches := instanceIDRegex.FindStringSubmatch(providerID)
	if matches == nil {
		return "", serrors.Wrap(fmt.Errorf("provider id does not match known format"), "provider-id", providerID)
	}
	for i, name := range instanceIDRegex.SubexpNames() {
		if name == "InstanceID" {
			return matches[i], nil
		}
	}
	return "", serrors.Wrap(fmt.Errorf("provider id does not match known format"), "provider-id", providerID)
}

// PrettySlice truncates a slice after a certain number of max items to ensure
// that the Slice isn't too long
func PrettySlice[T any](s []T, maxItems int) string {
	var sb strings.Builder
	for i, elem := range s {
		if i > maxItems-1 {
			fmt.Fprintf(&sb, " and %d other(s)", len(s)-i)
			break
		} else if i > 0 {
			fmt.Fprint(&sb, ", ")
		}
		fmt.Fprint(&sb, elem)
	}
	return sb.String()
}

// WithDefaultFloat64 returns the float64 value of the supplied environment variable or, if not present,
// the supplied default value. If the float64 conversion fails, returns the default
func WithDefaultFloat64(key string, def float64) float64 {
	val, ok := os.LookupEnv(key)
	if !ok {
		return def
	}
	f, err := strconv.ParseFloat(val, 64)
	if err != nil {
		return def
	}
	return f
}

func GetTags(nodeClass *v1beta1.LinodeNodeClass, nodeClaim *karpv1.NodeClaim, clusterName string) map[string]string {
	// TODO: Validate tags
	// var invalidTags []string
	// if len(invalidTags) != 0 {
	// 	quotedTags := lo.Map(invalidTags, func(tag string, _ int) string {
	// 		return fmt.Sprintf("%q", tag)
	// 	})
	// 	return nil, serrors.Wrap(fmt.Errorf("tags failed validation requirements"), "tags", strings.Join(quotedTags, ", "))
	// }
	staticTags := map[string]string{
		fmt.Sprintf("kubernetes.io/cluster/%s", clusterName): "owned",
		karpv1.NodePoolLabelKey:                              nodeClaim.Labels[karpv1.NodePoolLabelKey],
		v1beta1.LKEClusterNameTagKey:                         clusterName,
		v1beta1.LabelNodeClass:                               nodeClass.Name,
	}

	return lo.Assign(TagListToMap(nodeClass.Spec.Tags), staticTags)
}

func GetTagsForLKE(nodeClass *v1beta1.LinodeNodeClass, nodeClaim *karpv1.NodeClaim, clusterName string) map[string]string {
	staticTags := map[string]string{
		fmt.Sprintf("kubernetes.io/cluster/%s", clusterName): "owned",
		karpv1.NodePoolLabelKey:                              nodeClaim.Labels[karpv1.NodePoolLabelKey],
		v1beta1.LKEClusterNameTagKey:                         clusterName,
		v1beta1.LabelNodeClass:                               nodeClass.Name,
		v1beta1.LabelLKEManaged:                              "true",
	}

	return staticTags
}

func NodeClaimTag(nodeClaimName string) string {
	return fmt.Sprintf("%s=%s", v1beta1.NodeClaimTagKey, NormalizeNodeClaimTagValue(nodeClaimName))
}

func NormalizeNodeClaimTagValue(nodeClaimName string) string {
	maxValueLength := maxLinodeTagLength - len(v1beta1.NodeClaimTagKey) - 1 // account for '='
	if maxValueLength <= 0 {
		return ""
	}
	if len(nodeClaimName) <= maxValueLength {
		return nodeClaimName
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(nodeClaimName))
	hash := fmt.Sprintf("%08x", h.Sum32())
	prefixLength := maxValueLength - len(hash) - 1
	if prefixLength <= 0 {
		if len(hash) > maxValueLength {
			return hash[:maxValueLength]
		}
		return hash
	}
	return fmt.Sprintf("%s-%s", nodeClaimName[:prefixLength], hash)
}

func GetNodeClassHash(nodeClass *v1beta1.LinodeNodeClass) string {
	return fmt.Sprintf("%s-%d", nodeClass.UID, nodeClass.Generation)
}

func ValidateTags(tags []string) error {
	invalidTags := []string{}
	seen := map[string]struct{}{}
	for _, tag := range tags {
		key, _, ok := splitTag(tag)
		if !ok {
			continue
		}
		if _, restricted := restrictedTagKeys[key]; !restricted {
			continue
		}
		if _, exists := seen[tag]; exists {
			continue
		}
		invalidTags = append(invalidTags, tag)
		seen[tag] = struct{}{}
	}
	if len(invalidTags) == 0 {
		return nil
	}
	quotedTags := lo.Map(invalidTags, func(tag string, _ int) string {
		return fmt.Sprintf("%q", tag)
	})
	return serrors.Wrap(fmt.Errorf("tags failed validation requirements"), "tags", strings.Join(quotedTags, ", "))
}

// ValidateTagLengths rejects complete tag strings longer than Linode's tag limit, measured in bytes.
func ValidateTagLengths(tags []string) error {
	var invalidTags []string
	for _, tag := range tags {
		if len(tag) > maxLinodeTagLength {
			invalidTags = append(invalidTags, fmt.Sprintf("%q (%d characters)", tag, len(tag)))
		}
	}
	if len(invalidTags) == 0 {
		return nil
	}
	slices.Sort(invalidTags)
	return fmt.Errorf("tags exceed Linode's %d-character limit: %s", maxLinodeTagLength, strings.Join(invalidTags, ", "))
}

func TagListToMap(tags []string) map[string]string {
	tagMap := make(map[string]string, len(tags))
	for _, tag := range tags {
		key, value, ok := splitTag(tag)
		if !ok {
			continue
		}
		tagMap[key] = value
	}
	return tagMap
}

func MapToTagList(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, fmt.Sprintf("%s=%s", k, v))
	}
	return out
}

func DedupeTags(tags []string) []string {
	uniqueTagsSet := make(map[string]struct{}, len(tags))
	uniqueTags := make([]string, 0, len(tags))
	for _, tag := range tags {
		if tag == "" {
			continue
		}
		if _, exists := uniqueTagsSet[tag]; exists {
			continue
		}
		uniqueTagsSet[tag] = struct{}{}
		uniqueTags = append(uniqueTags, tag)
	}
	return uniqueTags
}

func OpaqueTags(tags []string) []string {
	opaqueTags := make([]string, 0, len(tags))
	for _, tag := range tags {
		if _, _, ok := splitTag(tag); ok {
			continue
		}
		opaqueTags = append(opaqueTags, tag)
	}
	return opaqueTags
}

func splitTag(tag string) (key, value string, ok bool) {
	index := strings.IndexRune(tag, '=')
	if index <= 0 || index == len(tag)-1 {
		return "", "", false
	}
	return tag[:index], tag[index+1:], true
}

// LookupInstanceByTag returns the first Linode instance matching the provided tag.
func LookupInstanceByTag(ctx context.Context, client sdk.LinodeAPI, tag string) (*linodego.Instance, error) {
	filter := linodego.Filter{}
	filter.AddField(linodego.Contains, "tags", tag)
	filterJSON, err := filter.MarshalJSON()
	if err != nil {
		return nil, err
	}
	instances, err := client.ListInstances(ctx, linodego.NewListOptions(0, string(filterJSON)))
	if err != nil {
		return nil, err
	}
	if len(instances) == 0 {
		return nil, fmt.Errorf("instance tagged %q not found: %w", tag, ErrInstanceNotFound)
	}
	if len(instances) > 1 {
		log.FromContext(ctx).Info("multiple instances found for tag; selecting first instance",
			"tag", tag,
			"count", len(instances),
			"selectedInstanceID", instances[0].ID,
		)
	}
	return &instances[0], nil
}

func IsRetryableError(err error) bool {
	// net.Error covers *url.Error and other network-level timeouts. These are not
	// wrapped as *linodego.Error by linodego v2, so ErrHasStatus misses them.
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	return linodego.ErrHasStatus(
		err,
		http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusGatewayTimeout,
		http.StatusServiceUnavailable,
		http.StatusRequestTimeout,
		linodego.ErrorFromError) || errors.Is(err, http.ErrHandlerTimeout) || errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.ErrUnexpectedEOF)
}

// FilterInstanceTypes applies common filters to available instance types.
func FilterInstanceTypes(ctx context.Context, instanceTypes []*cloudprovider.InstanceType, nodeClaim *karpv1.NodeClaim) ([]*cloudprovider.InstanceType, error) {
	rejectedInstanceTypes := map[string][]*cloudprovider.InstanceType{}
	reqs := scheduling.NewNodeSelectorRequirementsWithMinValues(nodeClaim.Spec.Requirements...)
	for _, filter := range []instancefilter.Filter{
		instancefilter.CompatibleAvailableFilter(reqs, nodeClaim.Spec.Resources.Requests),
	} {
		remaining, rejected := filter.FilterReject(instanceTypes)
		if len(remaining) == 0 {
			return nil, cloudprovider.NewInsufficientCapacityError(fmt.Errorf("all requested instance types were unavailable during launch"))
		}
		if len(rejected) != 0 && filter.Name() != "compatible-available-filter" {
			rejectedInstanceTypes[filter.Name()] = rejected
		}
		instanceTypes = remaining
	}
	for filterName, its := range rejectedInstanceTypes {
		log.FromContext(ctx).WithValues("filter", filterName, "instance-types", PrettySlice(lo.Map(its, func(i *cloudprovider.InstanceType, _ int) string { return i.Name }), 5)).V(1).Info("filtered out instance types from launch")
	}
	return instanceTypes, nil
}

// CheapestInstanceType returns the lowest-price instance type from the set.
func CheapestInstanceType(instanceTypes []*cloudprovider.InstanceType) (*cloudprovider.InstanceType, error) {
	if len(instanceTypes) == 0 {
		return nil, cloudprovider.NewInsufficientCapacityError(fmt.Errorf("no available instance types after filtering"))
	}
	cheapestType := instanceTypes[0]
	for _, it := range instanceTypes {
		if it.Offerings.Cheapest().Price < cheapestType.Offerings.Cheapest().Price {
			cheapestType = it
		}
	}
	return cheapestType, nil
}

func UpdateUnavailableOfferingsCache(
	ctx context.Context,
	err error,
	region string,
	instanceType *cloudprovider.InstanceType,
	unavailableOfferings *linodecache.UnavailableOfferings,

) {
	switch {
	case linodego.ErrHasStatus(err, http.StatusBadRequest):
		unavailableOfferings.MarkUnavailable(ctx, err.Error(), instanceType.Name, region)
	case linodego.ErrHasStatus(err,
		http.StatusBadGateway,
		http.StatusGatewayTimeout,
		http.StatusInternalServerError,
		http.StatusServiceUnavailable):
		unavailableOfferings.MarkRegionUnavailable(region)
	case err != nil:
		log.FromContext(ctx).Error(err, "unexpected error during instance creation")
	}
}

type backoffEntry struct {
	failures int
	delay    time.Duration
	retryAt  time.Time
	err      error
}

// BackoffTracker tracks consecutive failures per key and rejects further attempts until an
// exponentially growing delay has elapsed, so a persistently failing API call isn't hammered.
type BackoffTracker struct {
	entries  *cache.Cache
	base     time.Duration
	maxDelay time.Duration
}

// NewBackoffTracker creates a new BackoffTracker with a cache with a default expiration of an hour
func NewBackoffTracker(base, maxDelay time.Duration) *BackoffTracker {
	return &BackoffTracker{cache.New(time.Hour, 10*time.Minute), base, maxDelay}
}

// Check returns an error wrapping the last failure while key is backing off, or nil when an attempt is allowed.
func (b *BackoffTracker) Check(key, what string) error {
	v, ok := b.entries.Get(key)
	if !ok {
		return nil
	}
	entry := v.(backoffEntry)
	remaining := time.Until(entry.retryAt)
	if remaining <= 0 {
		return nil
	}
	return fmt.Errorf("%s is backing off for %s after %d failed attempts: %w", what, remaining.Round(time.Second), entry.failures, entry.err)
}

// RecordFailure records a failure for the given key, updating the error message, setting/incrementing the failure count,
// and updating the info for when the entry can be retried (exponential backoff)
func (b *BackoffTracker) RecordFailure(key string, err error) {
	entry := backoffEntry{failures: 1, delay: b.base, err: err}
	if v, ok := b.entries.Get(key); ok {
		prev := v.(backoffEntry)
		entry.failures = prev.failures + 1
		entry.delay = min(prev.delay*2, b.maxDelay)
	}
	entry.retryAt = time.Now().Add(entry.delay)
	b.entries.SetDefault(key, entry)
}

// Clear clears the BackoffTracker entry for the given key
func (b *BackoffTracker) Clear(key string) {
	b.entries.Delete(key)
}
