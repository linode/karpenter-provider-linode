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

package lke_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/awslabs/operatorpkg/object"
	"github.com/linode/linodego/v2"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	corecloudprovider "sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/events"
	coreoptions "sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	coretest "sigs.k8s.io/karpenter/pkg/test"
	testv1alpha1 "sigs.k8s.io/karpenter/pkg/test/v1alpha1"

	"github.com/linode/karpenter-provider-linode/pkg/apis"
	v1 "github.com/linode/karpenter-provider-linode/pkg/apis/v1beta1"
	"github.com/linode/karpenter-provider-linode/pkg/fake"
	"github.com/linode/karpenter-provider-linode/pkg/operator/options"
	"github.com/linode/karpenter-provider-linode/pkg/providers/instance"
	"github.com/linode/karpenter-provider-linode/pkg/providers/lke"
	"github.com/linode/karpenter-provider-linode/pkg/test"
	"github.com/linode/karpenter-provider-linode/pkg/utils"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
	. "sigs.k8s.io/karpenter/pkg/utils/testing"
)

var ctx context.Context
var stop context.CancelFunc
var env *coretest.Environment
var linodeEnv *test.Environment
var recorder events.Recorder

const (
	retryMessage     = "retry"
	standardNodeType = "g6-standard-2"
	standard8GBType  = "g6-standard-4"
	productionTag    = "env=production"
	defaultNodeLabel = "node-0"
	fooKey           = "foo"
	barValue         = "bar"
	dedicated8GBType = "g6-dedicated-4"
)

func newEnterpriseProvider(env *test.Environment, recorder events.Recorder) *lke.DefaultProvider {
	env.LinodeAPI.ClusterTier = linodego.LKEVersionEnterprise
	return lke.NewDefaultProvider(
		fake.DefaultClusterID,
		linodego.LKEVersionEnterprise,
		fake.DefaultClusterName,
		fake.DefaultRegion,
		recorder,
		env.LinodeAPI,
		env.UnavailableOfferingsCache,
		env.NodePoolCache,
		lke.ProviderConfig{},
	)
}

func enterprisePoolTags(nodePoolName string) []string {
	return []string{
		fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolName),
		fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true"),
	}
}

func enterpriseInstanceTags(nodePoolName string, poolID int) []string {
	tags := enterprisePoolTags(nodePoolName)
	tags = append(tags,
		fmt.Sprintf("%s=%d", v1.LKENodePoolTagKey, poolID),
		fmt.Sprintf("lke%d", fake.DefaultClusterID),
	)
	return tags
}

func enqueueListInstances(env *test.Environment, lists ...[]linodego.Instance) {
	responses := make([][]linodego.Instance, 0, len(lists)*2)
	if len(lists) > 0 {
		responses = append(responses, lists[0])
		for _, list := range lists[1:] {
			// Every Create attempt now performs an ownership lookup before
			// candidate discovery; these responses model an unowned candidate.
			responses = append(responses, []linodego.Instance{}, list)
		}
	}
	for i := len(responses) - 1; i >= 0; i-- {
		list := responses[i]
		env.LinodeAPI.ListInstancesBehavior.MultiOut.Add(&list)
	}
}

func TestNodepool(t *testing.T) {
	t.Parallel()
	ctx = TestContextWithLogger(t)
	RegisterFailHandler(Fail)
	RunSpecs(t, "NodePool Provider Suite")
}

var _ = BeforeSuite(func() {
	env = coretest.NewEnvironment(coretest.WithCRDs(apis.CRDs...), coretest.WithCRDs(testv1alpha1.CRDs...))
	ctx = coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{FeatureGates: coretest.FeatureGates{ReservedCapacity: new(true)}}))
	ctx = options.ToContext(ctx, test.Options(test.OptionsFields{
		ClusterRegion: new(fake.DefaultRegion),
	}))
	ctx, stop = context.WithCancel(ctx)
	linodeEnv = test.NewEnvironment(ctx)
	recorder = events.NewRecorder(&record.FakeRecorder{})
})

var _ = AfterSuite(func() {
	stop()
	Expect(env.Stop()).To(Succeed(), "Failed to stop environment")
})

var _ = BeforeEach(func() {
	ctx = coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{}))
	ctx = options.ToContext(ctx, test.Options())
	linodeEnv.Reset()
	linodeEnv.SetDefaults()
})

var _ = Describe("Known Ephemeral Taints", func() {
	var original []corev1.Taint

	BeforeEach(func() {
		original = append([]corev1.Taint(nil), scheduling.KnownEphemeralTaints...)
	})

	AfterEach(func() {
		scheduling.KnownEphemeralTaints = original
	})

	It("should register standard LKE bootstrap taints exactly once", func() {
		lke.RegisterKnownEphemeralTaints(linodego.LKEVersionStandard)
		lke.RegisterKnownEphemeralTaints(linodego.LKEVersionStandard)

		Expect(scheduling.KnownEphemeralTaints).To(ContainElement(corev1.Taint{
			Key:    "lke.linode.com/labels-taints",
			Value:  "waiting",
			Effect: corev1.TaintEffectNoSchedule,
		}))
		Expect(scheduling.KnownEphemeralTaints).To(ContainElement(corev1.Taint{
			Key:    corev1.TaintNodeNetworkUnavailable,
			Effect: corev1.TaintEffectNoSchedule,
		}))
		Expect(scheduling.KnownEphemeralTaints).NotTo(ContainElement(corev1.Taint{
			Key:    "node.cilium.io/agent-not-ready",
			Effect: corev1.TaintEffectNoSchedule,
		}))
		Expect(lo.CountBy(scheduling.KnownEphemeralTaints, func(taint corev1.Taint) bool {
			return taint.Key == "lke.linode.com/labels-taints"
		})).To(Equal(1))
		Expect(lo.CountBy(scheduling.KnownEphemeralTaints, func(taint corev1.Taint) bool {
			return taint.Key == corev1.TaintNodeNetworkUnavailable
		})).To(Equal(1))
	})

	It("should register additional LKE Enterprise bootstrap taints exactly once", func() {
		lke.RegisterKnownEphemeralTaints(linodego.LKEVersionEnterprise)
		lke.RegisterKnownEphemeralTaints(linodego.LKEVersionEnterprise)

		Expect(scheduling.KnownEphemeralTaints).To(ContainElements(
			corev1.Taint{
				Key:    "lke.linode.com/labels-taints",
				Value:  "waiting",
				Effect: corev1.TaintEffectNoSchedule,
			},
			corev1.Taint{
				Key:    corev1.TaintNodeNetworkUnavailable,
				Effect: corev1.TaintEffectNoSchedule,
			},
			corev1.Taint{
				Key:    "node.cilium.io/agent-not-ready",
				Effect: corev1.TaintEffectNoSchedule,
			},
			corev1.Taint{
				Key:    "node.cluster.x-k8s.io/uninitialized",
				Effect: corev1.TaintEffectNoSchedule,
			},
		))
		Expect(lo.CountBy(scheduling.KnownEphemeralTaints, func(taint corev1.Taint) bool {
			return taint.Key == "node.cilium.io/agent-not-ready"
		})).To(Equal(1))
		Expect(lo.CountBy(scheduling.KnownEphemeralTaints, func(taint corev1.Taint) bool {
			return taint.Key == "node.cluster.x-k8s.io/uninitialized"
		})).To(Equal(1))
	})
})

// expectRetryableCreateError asserts err is a CreateError carrying the last retryable API failure.
func expectRetryableCreateError(err error) {
	GinkgoHelper()
	var createErr *corecloudprovider.CreateError
	Expect(errors.As(err, &createErr)).To(BeTrue())
	Expect(createErr.ConditionReason).To(Equal("NodePoolProvisioning"))
	Expect(createErr.ConditionMessage).To(ContainSubstring(retryMessage))
	Expect(linodego.ErrHasStatus(err, http.StatusServiceUnavailable)).To(BeTrue())
}

var _ = Describe("LKENodeProvider", func() {
	var nodeClass *v1.LinodeNodeClass
	var nodePoolObj *karpv1.NodePool
	var nodeClaim *karpv1.NodeClaim

	BeforeEach(func() {
		nodeClass = test.LinodeNodeClass()
		nodePoolObj = coretest.NodePool(karpv1.NodePool{
			Spec: karpv1.NodePoolSpec{
				Template: karpv1.NodeClaimTemplate{
					Spec: karpv1.NodeClaimTemplateSpec{
						NodeClassRef: &karpv1.NodeClassReference{
							Group: object.GVK(nodeClass).Group,
							Kind:  object.GVK(nodeClass).Kind,
							Name:  nodeClass.Name,
						},
					},
				},
			},
		})
		// Keep the generated NodePool tag within Linode's 50-character limit.
		nodePoolObj.Name = "lke-pool"
		nodeClaim = coretest.NodeClaim(karpv1.NodeClaim{
			Labels: map[string]string{
				karpv1.NodePoolLabelKey:     nodePoolObj.Name,
				corev1.LabelTopologyZone:    fake.DefaultRegion,
				karpv1.CapacityTypeLabelKey: karpv1.CapacityTypeOnDemand,
			},
			Spec: karpv1.NodeClaimSpec{
				Requirements: []karpv1.NodeSelectorRequirementWithMinValues{
					{
						Key:      corev1.LabelTopologyZone,
						Operator: corev1.NodeSelectorOpIn,
						Values:   []string{fake.DefaultRegion},
					},
					{
						Key:      karpv1.CapacityTypeLabelKey,
						Operator: corev1.NodeSelectorOpIn,
						Values:   []string{karpv1.CapacityTypeOnDemand},
					},
				},
				NodeClassRef: &karpv1.NodeClassReference{
					Group: object.GVK(nodeClass).Group,
					Kind:  object.GVK(nodeClass).Kind,
					Name:  nodeClass.Name,
				},
			},
		})

		Expect(linodeEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
		Expect(linodeEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())
	})

	Context("Create", func() {
		Context("Standard tier", func() {
			Context("Create", func() {
				It("should surface instance lookup errors", func() {
					linodeEnv.LinodeAPI.ListInstancesBehavior.Error.Set(&linodego.Error{Code: http.StatusServiceUnavailable, Message: retryMessage})

					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())

					poolInstance, err := linodeEnv.LKENodeProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).To(HaveOccurred())
					Expect(poolInstance).To(BeNil())
					Expect(err.Error()).To(ContainSubstring(retryMessage))
					Expect(linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.Calls()).To(Equal(0))
				})

				It("should reject overlong pool tags before calling Linode APIs", func() {
					clusterName := strings.Repeat("c", 23)
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)

					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					cheapestType, err := utils.CheapestInstanceType(instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					tags := utils.GetTagsForLKE(nodeClass, nodeClaim, clusterName)
					clusterTag := fmt.Sprintf("kubernetes.io/cluster/%s=owned", clusterName)

					_, err = linodeEnv.LKENodeProvider.Create(ctx, nodeClass, nodeClaim, tags, instanceTypes)
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).To(ContainSubstring(clusterTag))
					Expect(corecloudprovider.IsInsufficientCapacityError(err)).To(BeFalse())
					Expect(linodeEnv.LinodeAPI.ListInstancesBehavior.Calls()).To(Equal(0))
					Expect(linodeEnv.LinodeAPI.ListLKENodePoolsBehavior.Calls()).To(Equal(0))
					Expect(linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.Calls()).To(Equal(0))
					Expect(linodeEnv.UnavailableOfferingsCache.IsUnavailable(cheapestType.Name, fake.DefaultRegion)).To(BeFalse())
				})

				It("should return an ICE error when all attempted instance types return an ICE error", func() {
					dedicated8GB := dedicated8GBType
					standard8GB := standard8GBType
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)

					linodeEnv.LinodeAPI.InsufficientCapacityPools.Set([]fake.CapacityPool{
						{InstanceType: dedicated8GB, Region: fake.DefaultRegion},
					})

					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					instanceTypes = lo.Filter(instanceTypes, func(i *corecloudprovider.InstanceType, _ int) bool { return i.Name == dedicated8GB })

					tags := map[string]string{}
					poolInstance, err := linodeEnv.LKENodeProvider.Create(ctx, nodeClass, nodeClaim, tags, instanceTypes)
					Expect(err).To(HaveOccurred())
					Expect(poolInstance).To(BeNil())
					Expect(corecloudprovider.IsInsufficientCapacityError(err)).To(BeTrue())

					Expect(linodeEnv.UnavailableOfferingsCache.IsUnavailable(dedicated8GB, fake.DefaultRegion)).To(BeTrue())
					Expect(linodeEnv.UnavailableOfferingsCache.IsUnavailable(standard8GB, fake.DefaultRegion)).To(BeFalse())
				})

				It("should accept the recognized plan-unavailable reason with changed guidance text", func() {
					instanceType := dedicated8GBType
					reason := fmt.Sprintf("The Linode plan %s is not currently available in the selected region. Choose another plan.", instanceType)
					linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.Error.Set(fake.NewLinodeAPIError(
						http.StatusBadRequest,
						linodego.APIErrorReason{Field: "type", Reason: reason},
					))
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					instanceTypes = lo.Filter(instanceTypes, func(i *corecloudprovider.InstanceType, _ int) bool { return i.Name == instanceType })

					poolInstance, err := linodeEnv.LKENodeProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).To(HaveOccurred())
					Expect(poolInstance).To(BeNil())
					Expect(corecloudprovider.IsInsufficientCapacityError(err)).To(BeTrue())
					Expect(linodeEnv.UnavailableOfferingsCache.IsUnavailable(instanceType, fake.DefaultRegion)).To(BeTrue())
				})

				DescribeTable("should not classify unrecognized pool-create errors as capacity",
					func(apiErr *linodego.Error) {
						instanceType := dedicated8GBType
						ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
						nodeClass = ExpectExists(ctx, env.Client, nodeClass)
						linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.Error.Set(apiErr)

						instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
						Expect(err).ToNot(HaveOccurred())
						instanceTypes = lo.Filter(instanceTypes, func(i *corecloudprovider.InstanceType, _ int) bool { return i.Name == instanceType })

						poolInstance, err := linodeEnv.LKENodeProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
						Expect(err).To(HaveOccurred())
						Expect(poolInstance).To(BeNil())
						Expect(corecloudprovider.IsInsufficientCapacityError(err)).To(BeFalse())
						var createError *corecloudprovider.CreateError
						Expect(errors.As(err, &createError)).To(BeTrue())
						Expect(err.Error()).To(ContainSubstring(apiErr.Message))
						Expect(linodeEnv.UnavailableOfferingsCache.IsUnavailable(instanceType, fake.DefaultRegion)).To(BeFalse())
					},
					Entry("field validation", fake.NewLinodeAPIError(http.StatusBadRequest, linodego.APIErrorReason{Field: "tags", Reason: "tag length exceeds 50 characters"})),
					Entry("plan-unavailable text on another field", fake.NewLinodeAPIError(http.StatusBadRequest, linodego.APIErrorReason{Field: "tags", Reason: fake.PlanUnavailableReason(dedicated8GBType).Reason})),
					Entry("unknown plan reason", fake.NewLinodeAPIError(http.StatusBadRequest, linodego.APIErrorReason{Field: "type", Reason: "plan could not be allocated"})),
					Entry("mixed capacity and validation errors", fake.NewLinodeAPIError(http.StatusBadRequest,
						fake.PlanUnavailableReason(dedicated8GBType),
						linodego.APIErrorReason{Field: "tags", Reason: "tag length exceeds 50 characters"},
					)),
				)

				It("should not classify a pool-list error as capacity", func() {
					instanceType := dedicated8GBType
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					linodeEnv.LinodeAPI.ListLKENodePoolsBehavior.Error.Set(fake.NewPlanUnavailableError(instanceType))

					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					instanceTypes = lo.Filter(instanceTypes, func(i *corecloudprovider.InstanceType, _ int) bool { return i.Name == instanceType })

					poolInstance, err := linodeEnv.LKENodeProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).To(HaveOccurred())
					Expect(poolInstance).To(BeNil())
					Expect(corecloudprovider.IsInsufficientCapacityError(err)).To(BeFalse())
					var createError *corecloudprovider.CreateError
					Expect(errors.As(err, &createError)).To(BeTrue())
					Expect(linodeEnv.UnavailableOfferingsCache.IsUnavailable(instanceType, fake.DefaultRegion)).To(BeFalse())
					Expect(linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.Calls()).To(Equal(0))
				})

				It("should create a dedicated nodepool instance", func() {
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)

					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())

					tags := map[string]string{}
					poolInstance, err := linodeEnv.LKENodeProvider.Create(ctx, nodeClass, nodeClaim, tags, instanceTypes)
					Expect(err).To(BeNil())
					Expect(poolInstance).ToNot(BeNil())
					Expect(poolInstance.Type).ToNot(BeEmpty())
					Expect(poolInstance.ID).ToNot(BeZero())
				})

				It("should include NodeClass tags on claimed instances", func() {
					nodeClass.Spec.Tags = []string{productionTag, "team=platform", "opaque-user-tag"}
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)

					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())

					tags := map[string]string{}
					poolInstance, err := linodeEnv.LKENodeProvider.Create(ctx, nodeClass, nodeClaim, tags, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(poolInstance).ToNot(BeNil())
					Expect(poolInstance.Tags).To(ContainElement(productionTag))
					Expect(poolInstance.Tags).To(ContainElement("team=platform"))
					Expect(poolInstance.Tags).To(ContainElement("opaque-user-tag"))
				})

				It("should include caller-provided tags in pool tags", func() {
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)

					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())

					tags := map[string]string{"integration": "true"}
					poolInstance, err := linodeEnv.LKENodeProvider.Create(ctx, nodeClass, nodeClaim, tags, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(poolInstance).ToNot(BeNil())
					Expect(poolInstance.Tags).To(ContainElement("integration=true"))
				})

				It("should send only persistent NodeClaim taints to LKE", func() {
					nodeClaim.Spec.Taints = []corev1.Taint{{Key: "dedicated", Value: "gpu", Effect: corev1.TaintEffectNoSchedule}}
					nodeClaim.Spec.StartupTaints = []corev1.Taint{{Key: "example.com/startup", Value: "waiting", Effect: corev1.TaintEffectNoExecute}}
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)

					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())

					tags := map[string]string{}
					poolInstance, err := linodeEnv.LKENodeProvider.Create(ctx, nodeClass, nodeClaim, tags, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(poolInstance).ToNot(BeNil())

					input := linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.CalledWithInput.At(0)
					Expect(input.Opts.Taints).To(Equal([]linodego.LKENodePoolTaint{{Key: "dedicated", Value: "gpu", Effect: linodego.LKENodePoolTaintEffect(corev1.TaintEffectNoSchedule)}}))
				})

				It("should include supported NodeClaim labels in pool labels", func() {
					nodeClaim.Labels["env"] = "production"
					nodeClaim.Labels[corev1.LabelTopologyZone] = fake.DefaultRegion
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)

					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())

					poolInstance, err := linodeEnv.LKENodeProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(poolInstance).ToNot(BeNil())

					input := linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.CalledWithInput.At(0)
					Expect(input.Opts.Labels[karpv1.NodePoolLabelKey]).To(Equal(nodePoolObj.Name))
					Expect(input.Opts.Labels["env"]).To(Equal("production"))
					Expect(input.Opts.Labels).ToNot(HaveKey(corev1.LabelTopologyZone))
				})
			})

			Context("Idempotency", func() {
				It("should cap nodeclaim claim tag length for long nodeclaim names", func() {
					poolID := 211
					instanceID := 3016
					poolTags := []string{
						fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name),
						fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true"),
					}
					pool := &linodego.LKENodePool{ID: poolID, Type: standardNodeType, Tags: poolTags, Linodes: []linodego.LKENodePoolLinode{{InstanceID: instanceID, ID: "node-3016"}}}
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)

					now := time.Now()
					inst := linodego.Instance{ID: instanceID, Tags: []string{}, Created: &now}
					linodeEnv.LinodeAPI.Instances.Store(instanceID, inst)

					nodeClaim.Name = "consolidation-step-scale-2lrzf-very-long-nodeclaim-name"
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())

					node, err := linodeEnv.LKENodeProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(node).ToNot(BeNil())

					updatedInst, _ := linodeEnv.LinodeAPI.Instances.Load(instanceID)
					var nodeClaimTag string
					for _, tag := range updatedInst.(linodego.Instance).Tags {
						if strings.HasPrefix(tag, v1.NodeClaimTagKey+"=") {
							nodeClaimTag = tag
							break
						}
					}
					Expect(nodeClaimTag).ToNot(BeEmpty())
					Expect(len(nodeClaimTag)).To(BeNumerically("<=", 50))
				})

				It("should reuse an existing instance by nodeclaim tag on the instance", func() {
					poolID := 201
					instanceID := 3001
					nodeClaimTag := utils.NodeClaimTag(nodeClaim.Name)
					poolTags := []string{
						fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name),
						fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true"),
					}
					pool := &linodego.LKENodePool{ID: poolID, Type: standardNodeType, Tags: poolTags, Linodes: []linodego.LKENodePoolLinode{{InstanceID: instanceID, ID: "node-3001"}}}
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)
					now := time.Now()
					inst := linodego.Instance{ID: instanceID, Tags: append(poolTags, nodeClaimTag), Created: &now}
					linodeEnv.LinodeAPI.Instances.Store(instanceID, inst)

					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())

					node, err := linodeEnv.LKENodeProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(node).ToNot(BeNil())
					Expect(node.ID).To(Equal(instanceID))
					Expect(linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.Calls()).To(Equal(0))

					updatedInst, _ := linodeEnv.LinodeAPI.Instances.Load(instanceID)
					Expect(updatedInst.(linodego.Instance).Tags).To(ContainElement(utils.NodeClaimTag(nodeClaim.Name)))
					Expect(updatedInst.(linodego.Instance).Tags).To(ContainElement(fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name)))
					Expect(updatedInst.(linodego.Instance).Tags).To(ContainElement(fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true")))
				})

				DescribeTable("should handle a claimed worker when the ownership lookup misses", func(ownedByClaim bool) {
					nodeClass.Spec.Tags = []string{"team=platform"}
					ownerName := "other-claim"
					if ownedByClaim {
						ownerName = nodeClaim.Name
					}
					poolID, instanceID := 212, 3017
					poolTags := []string{
						fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name),
						fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true"),
					}
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), &linodego.LKENodePool{
						ID: poolID, Type: standardNodeType, Tags: poolTags, Count: 1,
						Linodes: []linodego.LKENodePoolLinode{{InstanceID: instanceID, ID: "node-3017"}},
					})
					now := time.Now()
					linodeEnv.LinodeAPI.Instances.Store(instanceID, linodego.Instance{
						ID: instanceID, Tags: append(slices.Clone(poolTags), utils.NodeClaimTag(ownerName)), Created: &now,
					})
					// Empty LISTs make both ownership lookups (before and under the pool lock) miss the tagged worker.
					enqueueListInstances(linodeEnv, nil, []linodego.Instance{})
					linodeEnv.LinodeAPI.UpdateLKENodePoolBehavior.Error.Set(&linodego.Error{Code: http.StatusBadRequest, Message: "scale disabled"})

					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())

					node, err := linodeEnv.LKENodeProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					if ownedByClaim {
						Expect(err).ToNot(HaveOccurred())
						Expect(node.ID).To(Equal(instanceID))
						// The reused worker goes through the normal claim path, so it gets the NodeClass tags.
						Expect(node.Tags).To(ContainElements(utils.NodeClaimTag(nodeClaim.Name), "team=platform"))
						Expect(linodeEnv.LinodeAPI.UpdateLKENodePoolBehavior.Calls()).To(BeZero())
						Expect(linodeEnv.LinodeAPI.UpdateInstanceBehavior.Calls()).To(Equal(1))
					} else {
						Expect(err).To(HaveOccurred())
						Expect(node).To(BeNil())
						Expect(linodeEnv.LinodeAPI.UpdateLKENodePoolBehavior.Calls()).To(Equal(1))
					}
				},
					Entry("reuses the current claim's worker", true),
					Entry("skips another claim's worker", false),
				)

				It("should claim an unclaimed instance from an existing pool", func() {
					poolID := 202
					instanceID := 3002
					poolTags := []string{
						fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name),
						fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true"),
					}
					pool := &linodego.LKENodePool{ID: poolID, Type: standardNodeType, Tags: poolTags, Linodes: []linodego.LKENodePoolLinode{{InstanceID: instanceID, ID: "node-3002"}}}
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)

					now := time.Now()
					inst := linodego.Instance{ID: instanceID, Tags: []string{}, Created: &now}
					linodeEnv.LinodeAPI.Instances.Store(instanceID, inst)

					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())

					node, err := linodeEnv.LKENodeProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(node).ToNot(BeNil())
					Expect(node.ID).To(Equal(instanceID))
					Expect(linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.Calls()).To(Equal(0))

					updatedInst, _ := linodeEnv.LinodeAPI.Instances.Load(instanceID)
					Expect(updatedInst.(linodego.Instance).Tags).To(ContainElement(utils.NodeClaimTag(nodeClaim.Name)))
					Expect(updatedInst.(linodego.Instance).Tags).ToNot(ContainElement(fmt.Sprintf("%s=%d", v1.LKENodePoolTagKey, poolID)))
				})

				It("should preserve existing instance tags when claiming", func() {
					poolID := 203
					instanceID := 3003
					poolTags := []string{
						fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name),
						fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true"),
					}
					pool := &linodego.LKENodePool{ID: poolID, Type: standardNodeType, Tags: poolTags, Linodes: []linodego.LKENodePoolLinode{{InstanceID: instanceID, ID: "node-3003"}}}
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)
					now := time.Now()
					existingTags := []string{"custom-tag=value", "another-tag=data"}
					inst := linodego.Instance{ID: instanceID, Tags: existingTags, Created: &now}
					linodeEnv.LinodeAPI.Instances.Store(instanceID, inst)

					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())

					node, err := linodeEnv.LKENodeProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(node).ToNot(BeNil())

					updatedInst, _ := linodeEnv.LinodeAPI.Instances.Load(instanceID)
					tags := updatedInst.(linodego.Instance).Tags
					Expect(tags).To(ContainElement("custom-tag=value"))
					Expect(tags).To(ContainElement("another-tag=data"))
					Expect(tags).To(ContainElement(utils.NodeClaimTag(nodeClaim.Name)))
					Expect(tags).To(ContainElement(fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name)))
					Expect(tags).To(ContainElement(fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true")))
					Expect(tags).ToNot(ContainElement(fmt.Sprintf("%s=%d", v1.LKENodePoolTagKey, poolID)))
				})

				It("should handle instances with no existing tags", func() {
					poolID := 204
					instanceID := 3004
					poolTags := []string{
						fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name),
						fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true"),
					}
					pool := &linodego.LKENodePool{ID: poolID, Type: standardNodeType, Tags: poolTags, Linodes: []linodego.LKENodePoolLinode{{InstanceID: instanceID, ID: "node-3004"}}}
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)

					now := time.Now()
					inst := linodego.Instance{ID: instanceID, Tags: nil, Created: &now}
					linodeEnv.LinodeAPI.Instances.Store(instanceID, inst)

					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())

					node, err := linodeEnv.LKENodeProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(node).ToNot(BeNil())

					updatedInst, _ := linodeEnv.LinodeAPI.Instances.Load(instanceID)
					tags := updatedInst.(linodego.Instance).Tags
					Expect(tags).To(ContainElement(fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name)))
					Expect(tags).To(ContainElement(fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true")))
					Expect(tags).To(ContainElement(utils.NodeClaimTag(nodeClaim.Name)))
					Expect(tags).ToNot(ContainElement(fmt.Sprintf("%s=%d", v1.LKENodePoolTagKey, poolID)))
				})

				It("should claim first available unclaimed instance when multiple exist", func() {
					poolID := 205
					instanceID1 := 3010
					instanceID2 := 3005
					instanceID3 := 3015
					poolTags := []string{
						fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name),
						fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true"),
					}
					pool := &linodego.LKENodePool{
						ID:   poolID,
						Type: standardNodeType,
						Tags: poolTags,
						Linodes: []linodego.LKENodePoolLinode{
							{InstanceID: instanceID1, ID: "node-3010"},
							{InstanceID: instanceID2, ID: "node-3005"},
							{InstanceID: instanceID3, ID: "node-3015"},
						},
					}
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)

					now := time.Now()
					linodeEnv.LinodeAPI.Instances.Store(instanceID1, linodego.Instance{ID: instanceID1, Tags: []string{}, Created: &now})
					linodeEnv.LinodeAPI.Instances.Store(instanceID2, linodego.Instance{ID: instanceID2, Tags: []string{}, Created: &now})
					linodeEnv.LinodeAPI.Instances.Store(instanceID3, linodego.Instance{ID: instanceID3, Tags: []string{}, Created: &now})

					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())

					node, err := linodeEnv.LKENodeProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(node).ToNot(BeNil())
					Expect([]int{instanceID1, instanceID2, instanceID3}).To(ContainElement(node.ID))
				})
			})

			Context("Multi-node pool scaling", func() {
				It("should scale pool when no claimable instances exist", func() {
					poolID := 206
					instanceID := 3006
					nodeClaimTag := fmt.Sprintf("%s=%s", v1.NodeClaimTagKey, "other-nodeclaim")
					poolTags := []string{
						fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name),
						fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true"),
					}
					pool := &linodego.LKENodePool{
						ID:      poolID,
						Type:    "g6-standard-2",
						Count:   1,
						Tags:    poolTags,
						Linodes: []linodego.LKENodePoolLinode{{InstanceID: instanceID, ID: "node-3006"}},
					}
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)

					now := time.Now()
					alreadyClaimedInst := linodego.Instance{ID: instanceID, Tags: []string{nodeClaimTag}, Created: &now}
					linodeEnv.LinodeAPI.Instances.Store(instanceID, alreadyClaimedInst)

					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())

					node, err := linodeEnv.LKENodeProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(node).ToNot(BeNil())
					Expect(node.ID).ToNot(Equal(instanceID))

					Expect(linodeEnv.LinodeAPI.UpdateLKENodePoolBehavior.Calls()).To(BeNumerically(">=", 1))
				})

				Context("Region availability check", func() {
					const poolType = "g6-standard-2"
					storeFullPool := func(poolID, instanceID int) {
						pool := &linodego.LKENodePool{
							ID:    poolID,
							Type:  poolType,
							Count: 1,
							Tags: []string{
								fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name),
								fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true"),
							},
							Linodes: []linodego.LKENodePoolLinode{{InstanceID: instanceID, ID: fmt.Sprintf("node-%d", instanceID)}},
						}
						linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)
						now := time.Now()
						linodeEnv.LinodeAPI.Instances.Store(instanceID, linodego.Instance{
							ID:      instanceID,
							Tags:    []string{fmt.Sprintf("%s=%s", v1.NodeClaimTagKey, "other-nodeclaim")},
							Created: &now,
						})
					}
					create := func() (*instance.Instance, error) {
						ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
						nodeClass = ExpectExists(ctx, env.Client, nodeClass)
						instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
						Expect(err).ToNot(HaveOccurred())
						return linodeEnv.LKENodeProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					}

					It("should not scale the pool and should mark the offering unavailable when the plan is unavailable in the region", func() {
						storeFullPool(230, 3030)
						linodeEnv.LinodeAPI.GetRegionAvailabilityOutput.Set(&[]linodego.RegionAvailability{
							{Region: fake.DefaultRegion, Plan: poolType, Available: false},
						})

						node, err := create()
						Expect(err).To(HaveOccurred())
						Expect(node).To(BeNil())
						Expect(corecloudprovider.IsInsufficientCapacityError(err)).To(BeTrue())
						Expect(linodeEnv.UnavailableOfferingsCache.IsUnavailable(poolType, fake.DefaultRegion)).To(BeTrue())
						Expect(linodeEnv.LinodeAPI.UpdateLKENodePoolBehavior.Calls()).To(Equal(0))
					})

					It("should scale the pool when the plan is available in the region", func() {
						storeFullPool(231, 3031)
						linodeEnv.LinodeAPI.GetRegionAvailabilityOutput.Set(&[]linodego.RegionAvailability{
							{Region: fake.DefaultRegion, Plan: poolType, Available: true},
						})

						node, err := create()
						Expect(err).ToNot(HaveOccurred())
						Expect(node).ToNot(BeNil())
						Expect(linodeEnv.LinodeAPI.UpdateLKENodePoolBehavior.Calls()).To(BeNumerically(">=", 1))
					})

					It("should still scale the pool when the availability lookup fails", func() {
						storeFullPool(232, 3032)
						linodeEnv.LinodeAPI.GetRegionAvailabilityBehavior.Error.Set(errors.New("availability API unavailable"))

						node, err := create()
						Expect(err).ToNot(HaveOccurred())
						Expect(node).ToNot(BeNil())
						Expect(linodeEnv.UnavailableOfferingsCache.IsUnavailable(poolType, fake.DefaultRegion)).To(BeFalse())
						Expect(linodeEnv.LinodeAPI.UpdateLKENodePoolBehavior.Calls()).To(BeNumerically(">=", 1))
					})

					It("should not scale the pool when the plan is absent from the availability response", func() {
						storeFullPool(233, 3033)
						linodeEnv.LinodeAPI.GetRegionAvailabilityOutput.Set(&[]linodego.RegionAvailability{
							{Region: fake.DefaultRegion, Plan: "g6-some-other-plan", Available: false},
						})

						node, err := create()
						Expect(err).To(HaveOccurred())
						Expect(node).To(BeNil())
						Expect(corecloudprovider.IsInsufficientCapacityError(err)).To(BeTrue())
						Expect(linodeEnv.UnavailableOfferingsCache.IsUnavailable(poolType, fake.DefaultRegion)).To(BeTrue())
						Expect(linodeEnv.LinodeAPI.UpdateLKENodePoolBehavior.Calls()).To(Equal(0))
					})
				})

				It("should return a create error without marking capacity unavailable when scaling fails", func() {
					poolID := 209
					instanceID := 3010
					poolType := "g6-standard-2"
					nodeClaimTag := fmt.Sprintf("%s=%s", v1.NodeClaimTagKey, "other-nodeclaim")
					poolTags := []string{
						fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name),
						fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true"),
					}
					pool := &linodego.LKENodePool{
						ID:      poolID,
						Type:    poolType,
						Count:   1,
						Tags:    poolTags,
						Linodes: []linodego.LKENodePoolLinode{{InstanceID: instanceID, ID: "node-3010"}},
					}
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)
					linodeEnv.LinodeAPI.UpdateLKENodePoolBehavior.Error.Set(fake.NewLinodeAPIError(
						http.StatusBadRequest,
						linodego.APIErrorReason{Field: "count", Reason: "count exceeds the maximum node count for the networking configuration of this cluster"},
					))

					// The pool's only instance is already claimed by another NodeClaim, so
					// the provider must scale the pool rather than claim an existing node.
					now := time.Now()
					alreadyClaimedInst := linodego.Instance{ID: instanceID, Tags: []string{nodeClaimTag}, Created: &now}
					linodeEnv.LinodeAPI.Instances.Store(instanceID, alreadyClaimedInst)

					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())

					node, err := linodeEnv.LKENodeProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).To(HaveOccurred())
					Expect(node).To(BeNil())
					Expect(corecloudprovider.IsInsufficientCapacityError(err)).To(BeFalse())
					var createError *corecloudprovider.CreateError
					Expect(errors.As(err, &createError)).To(BeTrue())
					Expect(linodeEnv.UnavailableOfferingsCache.IsUnavailable(poolType, fake.DefaultRegion)).To(BeFalse())
					Expect(linodeEnv.LinodeAPI.UpdateLKENodePoolBehavior.Calls()).To(BeNumerically(">=", 1))
				})

				It("should surface retryable pool scale errors", func() {
					poolID := 212
					instanceID := 3011
					poolType := standardNodeType
					poolTags := []string{
						fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name),
						fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true"),
					}
					pool := &linodego.LKENodePool{
						ID:      poolID,
						Type:    poolType,
						Count:   1,
						Tags:    poolTags,
						Linodes: []linodego.LKENodePoolLinode{{InstanceID: instanceID, ID: "node-3011"}},
					}
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)

					now := time.Now()
					alreadyClaimedInst := linodego.Instance{
						ID:      instanceID,
						Type:    poolType,
						Tags:    []string{fmt.Sprintf("%s=%s", v1.NodeClaimTagKey, "other-nodeclaim")},
						Created: &now,
					}
					linodeEnv.LinodeAPI.Instances.Store(instanceID, alreadyClaimedInst)
					linodeEnv.LinodeAPI.UpdateLKENodePoolBehavior.Error.Set(
						&linodego.Error{Code: http.StatusServiceUnavailable, Message: retryMessage},
						fake.MaxCalls(0),
					)

					provider := lke.NewDefaultProvider(
						fake.DefaultClusterID,
						fake.DefaultClusterTier,
						fake.DefaultClusterName,
						fake.DefaultRegion,
						linodeEnv.EventRecorder,
						linodeEnv.LinodeAPI,
						linodeEnv.UnavailableOfferingsCache,
						linodeEnv.NodePoolCache,
						lke.ProviderConfig{CreateDeadline: 25 * time.Millisecond, TagVerificationTimeout: 25 * time.Millisecond, RetryDelay: 0},
					)
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())

					poolInstance, err := provider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).To(HaveOccurred())
					Expect(poolInstance).To(BeNil())
					expectRetryableCreateError(err)
				})

				It("should reuse existing pool for same (nodepool, instanceType)", func() {
					poolID := 207
					instanceID := 3008
					poolTags := []string{
						fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name),
						fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true"),
					}
					pool := &linodego.LKENodePool{ID: poolID, Type: standardNodeType, Tags: poolTags, Linodes: []linodego.LKENodePoolLinode{{InstanceID: instanceID, ID: "node-3008"}}}
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)

					now := time.Now()
					inst := linodego.Instance{ID: instanceID, Tags: []string{}, Created: &now}
					linodeEnv.LinodeAPI.Instances.Store(instanceID, inst)

					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())

					node, err := linodeEnv.LKENodeProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(node).ToNot(BeNil())
					Expect(linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.Calls()).To(Equal(0))
				})
			})

			Context("Tag verification", func() {
				It("should verify tags were applied before returning", func() {
					poolID := 208
					instanceID := 3009
					poolTags := []string{
						fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name),
						fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true"),
					}
					pool := &linodego.LKENodePool{ID: poolID, Type: standardNodeType, Tags: poolTags, Linodes: []linodego.LKENodePoolLinode{{InstanceID: instanceID, ID: "node-3009"}}}
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)

					now := time.Now()
					inst := linodego.Instance{ID: instanceID, Tags: []string{}, Created: &now}
					linodeEnv.LinodeAPI.Instances.Store(instanceID, inst)

					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())

					node, err := linodeEnv.LKENodeProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(node).ToNot(BeNil())

					Expect(linodeEnv.LinodeAPI.GetInstanceBehavior.Calls()).To(BeNumerically(">=", 2))
				})
			})

			Context("Error paths", func() {
				It("should wrap non-retryable get errors when hydrating pools", func() {
					linodeEnv.LinodeAPI.GetLKENodePoolBehavior.Error.Set(&linodego.Error{Code: http.StatusNotFound, Message: "missing"})

					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())

					poolInstance, err := linodeEnv.LKENodeProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).To(HaveOccurred())
					Expect(poolInstance).To(BeNil())
					Expect(err.Error()).To(ContainSubstring("getting node pool"))
				})

				It("should surface instance get errors when scanning for claimable instances", func() {
					// Use a short deadline and no retry delay because retryable API errors (503) are
					// retried within the Create loop. A persistent error with the default 10s
					// deadline would cause the test to block unnecessarily.
					provider := lke.NewDefaultProvider(
						fake.DefaultClusterID,
						fake.DefaultClusterTier,
						fake.DefaultClusterName,
						fake.DefaultRegion,
						linodeEnv.EventRecorder,
						linodeEnv.LinodeAPI,
						linodeEnv.UnavailableOfferingsCache,
						linodeEnv.NodePoolCache,
						lke.ProviderConfig{CreateDeadline: 25 * time.Millisecond, TagVerificationTimeout: 25 * time.Millisecond, RetryDelay: 0},
					)
					poolID := 999
					instanceID := 9991
					poolTags := []string{
						fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name),
						fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true"),
					}
					pool := &linodego.LKENodePool{ID: poolID, Type: standardNodeType, Tags: poolTags, Linodes: []linodego.LKENodePoolLinode{{InstanceID: instanceID, ID: "node-9991"}}}
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)

					linodeEnv.LinodeAPI.GetInstanceBehavior.Error.Set(&linodego.Error{Code: http.StatusServiceUnavailable, Message: "retry"}, fake.MaxCalls(0))

					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())

					poolInstance, err := provider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).To(HaveOccurred())
					Expect(poolInstance).To(BeNil())
					Expect(err.Error()).To(ContainSubstring("timed out"))
				})

				It("should surface retryable create errors", func() {
					// Use a short deadline and no retry delay because retryable API errors (503) are
					// retried within the Create loop. A persistent error with the default 10s
					// deadline would cause the test to block unnecessarily.
					provider := lke.NewDefaultProvider(
						fake.DefaultClusterID,
						fake.DefaultClusterTier,
						fake.DefaultClusterName,
						fake.DefaultRegion,
						linodeEnv.EventRecorder,
						linodeEnv.LinodeAPI,
						linodeEnv.UnavailableOfferingsCache,
						linodeEnv.NodePoolCache,
						lke.ProviderConfig{CreateDeadline: 25 * time.Millisecond, TagVerificationTimeout: 25 * time.Millisecond, RetryDelay: 0},
					)
					linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.Error.Set(&linodego.Error{Code: http.StatusServiceUnavailable, Message: retryMessage}, fake.MaxCalls(0))

					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())

					poolInstance, err := provider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).To(HaveOccurred())
					Expect(poolInstance).To(BeNil())
					expectRetryableCreateError(err)
				})

				Context("pool API backoff", func() {
					var backoffProvider *lke.DefaultProvider
					var instanceTypes []*corecloudprovider.InstanceType

					BeforeEach(func() {
						backoffProvider = lke.NewDefaultProvider(
							fake.DefaultClusterID,
							fake.DefaultClusterTier,
							fake.DefaultClusterName,
							fake.DefaultRegion,
							linodeEnv.EventRecorder,
							linodeEnv.LinodeAPI,
							linodeEnv.UnavailableOfferingsCache,
							linodeEnv.NodePoolCache,
							lke.ProviderConfig{
								CreateDeadline:         25 * time.Millisecond,
								TagVerificationTimeout: 25 * time.Millisecond,
								RetryDelay:             0,
								BackoffBase:            100 * time.Millisecond,
								BackoffMax:             time.Second,
							},
						)
						ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
						nodeClass = ExpectExists(ctx, env.Client, nodeClass)
						var err error
						instanceTypes, err = linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
						Expect(err).ToNot(HaveOccurred())
					})

					expectBackingOff := func(err error) {
						GinkgoHelper()
						var createErr *corecloudprovider.CreateError
						Expect(errors.As(err, &createErr)).To(BeTrue())
						Expect(createErr.ConditionReason).To(Equal("NodePoolBackingOff"))
						Expect(err.Error()).To(ContainSubstring("backing off"))
						// In-call retries count as a single failure.
						Expect(err.Error()).To(ContainSubstring("after 1 failed attempts"))
					}

					It("should not call the pool create API again while backing off", func() {
						linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.Error.Set(&linodego.Error{Code: http.StatusServiceUnavailable, Message: retryMessage}, fake.MaxCalls(0))

						_, err := backoffProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
						Expect(err).To(HaveOccurred())
						createCalls := linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.Calls()
						listCalls := linodeEnv.LinodeAPI.ListLKENodePoolsBehavior.Calls()
						Expect(createCalls).To(BeNumerically(">", 0))

						inst, err := backoffProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
						Expect(inst).To(BeNil())
						expectBackingOff(err)
						Expect(linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.Calls()).To(Equal(createCalls))
						Expect(linodeEnv.LinodeAPI.ListLKENodePoolsBehavior.Calls()).To(Equal(listCalls))
					})

					It("should back off when scaling an existing pool fails with a retryable error", func() {
						poolID := 208
						pool := &linodego.LKENodePool{
							ID:   poolID,
							Type: standardNodeType,
							Tags: []string{
								fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name),
								fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true"),
							},
							Count:   1,
							Linodes: []linodego.LKENodePoolLinode{{InstanceID: 3012, ID: "node-3012"}},
						}
						linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)
						now := time.Now()
						linodeEnv.LinodeAPI.Instances.Store(3012, linodego.Instance{
							ID:      3012,
							Type:    standardNodeType,
							Tags:    []string{fmt.Sprintf("%s=%s", v1.NodeClaimTagKey, "other-nodeclaim")},
							Created: &now,
						})
						linodeEnv.LinodeAPI.UpdateLKENodePoolBehavior.Error.Set(&linodego.Error{Code: http.StatusTooManyRequests, Message: "slow down"}, fake.MaxCalls(0))

						_, err := backoffProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
						Expect(err).To(HaveOccurred())
						updateCalls := linodeEnv.LinodeAPI.UpdateLKENodePoolBehavior.Calls()

						_, err = backoffProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
						expectBackingOff(err)
						Expect(linodeEnv.LinodeAPI.UpdateLKENodePoolBehavior.Calls()).To(Equal(updateCalls))
					})

					It("should not retry scaling an existing pool on a non-retryable error", func() {
						poolID := 209
						pool := &linodego.LKENodePool{
							ID:   poolID,
							Type: standardNodeType,
							Tags: []string{
								fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name),
								fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true"),
							},
							Count:   1,
							Linodes: []linodego.LKENodePoolLinode{{InstanceID: 3013, ID: "node-3013"}},
						}
						linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)
						now := time.Now()
						linodeEnv.LinodeAPI.Instances.Store(3013, linodego.Instance{
							ID:      3013,
							Type:    standardNodeType,
							Tags:    []string{fmt.Sprintf("%s=%s", v1.NodeClaimTagKey, "other-nodeclaim")},
							Created: &now,
						})
						linodeEnv.LinodeAPI.UpdateLKENodePoolBehavior.Error.Set(&linodego.Error{Code: http.StatusForbidden, Message: "forbidden"}, fake.MaxCalls(0))

						_, err := backoffProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
						Expect(err).To(HaveOccurred())
						var createErr *corecloudprovider.CreateError
						Expect(errors.As(err, &createErr)).To(BeTrue())
						Expect(createErr.ConditionReason).To(Equal("NodePoolScaleFailed"))
						Expect(linodeEnv.LinodeAPI.UpdateLKENodePoolBehavior.Calls()).To(Equal(1))
					})

					It("should not back off on non-retryable pool create errors", func() {
						linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.Error.Set(&linodego.Error{Code: http.StatusForbidden, Message: "forbidden"}, fake.MaxCalls(0))

						_, err := backoffProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
						Expect(err).To(HaveOccurred())
						createCalls := linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.Calls()

						_, err = backoffProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
						Expect(err).To(HaveOccurred())
						Expect(err.Error()).ToNot(ContainSubstring("backing off"))
						Expect(linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.Calls()).To(BeNumerically(">", createCalls))
					})

					It("should create the pool once the backoff elapses and clear it", func() {
						linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.Error.Set(&linodego.Error{Code: http.StatusServiceUnavailable, Message: retryMessage}, fake.MaxCalls(0))
						_, err := backoffProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
						Expect(err).To(HaveOccurred())
						linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.Error.Reset()

						Eventually(func() error {
							_, err := backoffProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
							return err
						}).WithTimeout(3 * time.Second).WithPolling(20 * time.Millisecond).Should(Succeed())
					})
				})
			})

			Context("Create options", func() {
				It("should omit the NodeClass firewall ID from the pool request", func() {
					firewallID := 123
					nodeClass.Spec.InstanceMode = &v1.InstanceMode{FirewallID: new(firewallID)}

					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())

					_, _ = linodeEnv.LKENodeProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)

					input := linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.CalledWithInput.At(0)
					Expect(input.Opts.FirewallID).To(BeNil())
					Expect(input.Opts.K8sVersion).To(BeNil())
					Expect(input.Opts.UpdateStrategy).To(BeNil())
				})

				It("should omit the Kubernetes version and update strategy when creating a pool with lkeK8sVersion set", func() {
					version := fake.DefaultClusterVersion
					nodeClass.Spec.LKEMode = &v1.LKEMode{LKEK8sVersion: new(version)}

					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())

					_, _ = linodeEnv.LKENodeProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)

					input := linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.CalledWithInput.At(0)
					Expect(input.Opts.K8sVersion).To(BeNil())
					Expect(input.Opts.UpdateStrategy).To(BeNil())
				})

				It("should not update an existing pool's Kubernetes version", func() {
					version := fake.DefaultClusterVersion
					nodeClass.Spec.LKEMode = &v1.LKEMode{LKEK8sVersion: new(version)}

					poolID := 311
					poolTags := []string{
						fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name),
						fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true"),
					}
					linodeEnv.LinodeAPI.NodePools.Store(
						fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID),
						&linodego.LKENodePool{ID: poolID, Type: standardNodeType, Count: 1, Tags: poolTags, K8sVersion: new("1.30")},
					)

					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())

					_, _ = linodeEnv.LKENodeProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)

					Expect(linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.Calls()).To(Equal(0))
					for i := range linodeEnv.LinodeAPI.UpdateLKENodePoolBehavior.CalledWithInput.Len() {
						input := linodeEnv.LinodeAPI.UpdateLKENodePoolBehavior.CalledWithInput.At(i)
						Expect(input.Opts.K8sVersion).To(BeNil())
						Expect(input.Opts.UpdateStrategy).To(BeNil())
					}
				})

			})
		})

		Context("Enterprise tier", func() {
			var enterpriseProvider *lke.DefaultProvider

			BeforeEach(func() {
				enterpriseProvider = newEnterpriseProvider(linodeEnv, recorder)
			})

			Context("Create", func() {
				DescribeTable("should add only one node while instance discovery is delayed",
					func(initialCount int) {
						ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
						nodeClass = ExpectExists(ctx, env.Client, nodeClass)
						instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
						Expect(err).ToNot(HaveOccurred())
						cheapestType, err := utils.CheapestInstanceType(instanceTypes)
						Expect(err).ToNot(HaveOccurred())

						poolID := 100
						instanceID := 1000 + poolID*10 + initialCount
						if initialCount > 0 {
							pool := &linodego.LKENodePool{
								ID: poolID, Type: cheapestType.Name, Count: initialCount,
								Tags:    enterprisePoolTags(nodePoolObj.Name),
								Linodes: []linodego.LKENodePoolLinode{{InstanceID: instanceID - 1, ID: "existing-node"}},
							}
							linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)
						}
						now := time.Now()
						claimable := linodego.Instance{
							ID: instanceID, Type: cheapestType.Name, Created: &now,
							Tags: enterpriseInstanceTags(nodePoolObj.Name, poolID), LKEClusterID: fake.DefaultClusterID,
						}
						// Initial lookup plus three delayed candidate-discovery responses.
						// The helper inserts each attempt's ownership lookup.
						enqueueListInstances(linodeEnv,
							[]linodego.Instance{},
							[]linodego.Instance{},
							[]linodego.Instance{},
							[]linodego.Instance{claimable})
						provider := lke.NewDefaultProvider(
							fake.DefaultClusterID, linodego.LKEVersionEnterprise, fake.DefaultClusterName,
							fake.DefaultRegion, recorder, linodeEnv.LinodeAPI, linodeEnv.UnavailableOfferingsCache,
							linodeEnv.NodePoolCache, lke.ProviderConfig{RetryDelay: time.Millisecond},
						)

						node, err := provider.Create(ctx, nodeClass, nodeClaim,
							utils.TagListToMap(enterprisePoolTags(nodePoolObj.Name)), instanceTypes)
						Expect(err).ToNot(HaveOccurred())
						Expect(node.ID).To(Equal(instanceID))
						pools, err := linodeEnv.LinodeAPI.ListLKENodePools(ctx, fake.DefaultClusterID, nil)
						Expect(err).ToNot(HaveOccurred())
						Expect(pools).To(HaveLen(1))
						Expect(pools[0].Count).To(Equal(initialCount + 1))
						Expect(pools[0].Linodes).To(HaveLen(initialCount + 1))
					},
					Entry("after creating a new pool", 0),
					Entry("after scaling an existing pool", 1),
				)
				// Models an ownership lookup that misses a worker already tagged with ownerName: the
				// candidate LIST may show the tag or a stale untagged copy, while GET returns the tag.
				createWithMissedOwnerLookup := func(ownerName string, listedTag bool) (*instance.Instance, error) {
					nodeClass.Spec.Tags = []string{"team=platform"}
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					cheapestType, err := utils.CheapestInstanceType(instanceTypes)
					Expect(err).ToNot(HaveOccurred())

					poolID, instanceID := 201, 3001
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), &linodego.LKENodePool{
						ID: poolID, Type: cheapestType.Name, Count: 1, Tags: enterprisePoolTags(nodePoolObj.Name),
					})
					now := time.Now()
					listedInstance := linodego.Instance{
						ID: instanceID, Type: cheapestType.Name, Tags: enterpriseInstanceTags(nodePoolObj.Name, poolID),
						LKEClusterID: fake.DefaultClusterID, Created: &now,
					}
					claimedInstance := listedInstance
					claimedInstance.Tags = append(slices.Clone(listedInstance.Tags), utils.NodeClaimTag(ownerName))
					linodeEnv.LinodeAPI.Instances.Store(instanceID, claimedInstance)
					if listedTag {
						listedInstance = claimedInstance
					}
					enqueueListInstances(linodeEnv, nil, []linodego.Instance{listedInstance})
					// Fail an unexpected scale immediately so a test cannot pass through a later LIST.
					linodeEnv.LinodeAPI.UpdateLKENodePoolBehavior.Error.Set(&linodego.Error{Code: http.StatusBadRequest, Message: "scale disabled"})

					node, err := enterpriseProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					return node, err
				}

				DescribeTable("should reuse the current claim's Enterprise worker when the ownership lookup misses", func(listedTag bool) {
					node, err := createWithMissedOwnerLookup(nodeClaim.Name, listedTag)
					Expect(err).ToNot(HaveOccurred())
					Expect(node).ToNot(BeNil())
					// The reused worker goes through the normal claim path, so it gets the NodeClass tags.
					Expect(node.Tags).To(ContainElements(utils.NodeClaimTag(nodeClaim.Name), "team=platform"))
					Expect(linodeEnv.LinodeAPI.UpdateLKENodePoolBehavior.Calls()).To(BeZero())
					Expect(linodeEnv.LinodeAPI.UpdateInstanceBehavior.Calls()).To(Equal(1))
				},
					Entry("after stale candidate tags", false),
					Entry("when the candidate list already shows the tag", true),
				)

				It("should skip another claim's Enterprise worker when the ownership lookup misses", func() {
					node, err := createWithMissedOwnerLookup("other-claim", false)
					Expect(err).To(HaveOccurred())
					Expect(node).To(BeNil())
					Expect(linodeEnv.LinodeAPI.UpdateLKENodePoolBehavior.Calls()).To(Equal(1))
					Expect(linodeEnv.LinodeAPI.UpdateInstanceBehavior.Calls()).To(BeZero())
				})

				DescribeTable("should not claim ineligible Enterprise workers", func(candidateTags []string, clusterID int) {
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					cheapestType, err := utils.CheapestInstanceType(instanceTypes)
					Expect(err).ToNot(HaveOccurred())

					poolID, instanceID := 202, 3002
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), &linodego.LKENodePool{
						ID: poolID, Type: cheapestType.Name, Count: 1, Tags: enterprisePoolTags(nodePoolObj.Name),
					})
					linodeEnv.LinodeAPI.Instances.Store(instanceID, linodego.Instance{
						ID: instanceID, Type: cheapestType.Name, Tags: candidateTags,
						LKEClusterID: clusterID, Created: new(time.Now()),
					})
					// End Create once it requests capacity instead of claiming the ineligible worker.
					linodeEnv.LinodeAPI.UpdateLKENodePoolBehavior.Error.Set(&linodego.Error{Code: http.StatusBadRequest, Message: "scale disabled"})

					node, err := enterpriseProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).To(HaveOccurred())
					Expect(node).To(BeNil())
					worker, err := linodeEnv.LinodeAPI.GetInstance(ctx, instanceID)
					Expect(err).ToNot(HaveOccurred())
					Expect(worker.Tags).To(Equal(candidateTags))
				},
					Entry("from another pool", enterpriseInstanceTags("other-pool", 203), fake.DefaultClusterID),
					Entry("from another cluster", append(enterprisePoolTags("lke-pool"), "nodepool=202", "lke999"), 999),
					Entry("without a managed tag", []string{"nodepool=202", fmt.Sprintf("lke%d", fake.DefaultClusterID)}, fake.DefaultClusterID),
					Entry("with managed=false", []string{v1.LabelLKEManaged + "=false", "nodepool=202", fmt.Sprintf("lke%d", fake.DefaultClusterID)}, fake.DefaultClusterID),
				)

				It("should preserve distinct worker ownership across concurrent pool claims", func() {
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					cheapestType, err := utils.CheapestInstanceType(instanceTypes)
					Expect(err).ToNot(HaveOccurred())

					poolID, otherPoolID, instanceID := 210, 211, 3100
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), &linodego.LKENodePool{
						ID: poolID, Type: cheapestType.Name, Count: 1, Tags: enterprisePoolTags(nodePoolObj.Name),
						Linodes: []linodego.LKENodePoolLinode{{InstanceID: instanceID}},
					})
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, otherPoolID), &linodego.LKENodePool{
						ID: otherPoolID, Type: cheapestType.Name,
						Tags: enterpriseInstanceTags("other-pool", otherPoolID),
					})
					linodeEnv.LinodeAPI.Instances.Store(instanceID, linodego.Instance{
						ID: instanceID, Type: cheapestType.Name, Tags: enterpriseInstanceTags(nodePoolObj.Name, poolID),
						LKEClusterID: fake.DefaultClusterID, Created: new(time.Now()),
					})
					otherClaim := nodeClaim.DeepCopy()
					otherClaim.Name = "other-claim"
					otherClaim.Labels[karpv1.NodePoolLabelKey] = "other-pool"
					provider := lke.NewDefaultProvider(
						fake.DefaultClusterID, linodego.LKEVersionEnterprise, fake.DefaultClusterName, fake.DefaultRegion,
						recorder, linodeEnv.LinodeAPI, linodeEnv.UnavailableOfferingsCache, linodeEnv.NodePoolCache,
						lke.ProviderConfig{CreateDeadline: 5 * time.Second, RetryDelay: time.Millisecond},
					)

					createCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
					defer cancel()
					snapshots := make(chan struct{}, 2)
					resumeFirst, resumeSecond := make(chan struct{}), make(chan struct{})
					gates := make(chan chan struct{}, 2)
					gates <- resumeFirst
					gates <- resumeSecond
					linodeEnv.LinodeAPI.AfterListInstances = func(listCtx context.Context, opts *linodego.ListOptions) {
						if strings.Contains(opts.Filter, v1.NodeClaimTagKey) {
							return
						}
						select {
						case gate := <-gates:
							snapshots <- struct{}{}
							select {
							case <-gate:
							case <-listCtx.Done():
							}
						default:
						}
					}
					type result struct {
						node *instance.Instance
						err  error
					}
					firstResult, stopFirst := test.StartAsync(createCtx, func(asyncCtx context.Context) result {
						node, err := provider.Create(asyncCtx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
						return result{node: node, err: err}
					})
					defer stopFirst()
					select {
					case <-snapshots:
					case <-createCtx.Done():
						Fail("first claim did not reach candidate discovery")
					}
					secondResult, stopSecond := test.StartAsync(createCtx, func(asyncCtx context.Context) result {
						node, err := provider.Create(asyncCtx, nodeClass, otherClaim, map[string]string{}, instanceTypes)
						return result{node: node, err: err}
					})
					defer stopSecond()
					select {
					case <-snapshots:
					case <-createCtx.Done():
						Fail("second claim did not reach candidate discovery")
					}
					// Capture both unclaimed snapshots, then let the first claim verify
					// before the second can write stale ownership tags.
					close(resumeFirst)
					var first, second result
					select {
					case first = <-firstResult:
					case <-createCtx.Done():
						Fail("first claim did not complete")
					}
					Expect(first.err).ToNot(HaveOccurred())
					Expect(first.node).ToNot(BeNil())
					Expect(first.node.ID).To(Equal(instanceID))
					close(resumeSecond)
					select {
					case second = <-secondResult:
					case <-createCtx.Done():
						Fail("second claim did not complete")
					}
					Expect(second.err).ToNot(HaveOccurred())
					Expect(second.node).ToNot(BeNil())
					Expect(second.node.ID).ToNot(Equal(first.node.ID))
					otherPool, err := linodeEnv.LinodeAPI.GetLKENodePool(ctx, fake.DefaultClusterID, otherPoolID)
					Expect(err).ToNot(HaveOccurred())
					Expect(otherPool.Linodes).To(ContainElement(HaveField("InstanceID", second.node.ID)))
					for claimName, workerID := range map[string]int{nodeClaim.Name: first.node.ID, otherClaim.Name: second.node.ID} {
						worker, err := linodeEnv.LinodeAPI.GetInstance(ctx, workerID)
						Expect(err).ToNot(HaveOccurred())
						Expect(worker.Tags).To(ContainElement(utils.NodeClaimTag(claimName)))
					}
				})

				It("should surface instance lookup errors", func() {
					linodeEnv.LinodeAPI.ListInstancesBehavior.Error.Set(&linodego.Error{Code: http.StatusServiceUnavailable, Message: retryMessage})

					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())

					poolInstance, err := enterpriseProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).To(HaveOccurred())
					Expect(poolInstance).To(BeNil())
					Expect(err.Error()).To(ContainSubstring(retryMessage))
					Expect(linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.Calls()).To(Equal(0))
				})

				It("should return an ICE error when all attempted instance types return an ICE error", func() {
					dedicated8GB := dedicated8GBType
					standard8GB := standard8GBType
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)

					linodeEnv.LinodeAPI.InsufficientCapacityPools.Set([]fake.CapacityPool{{InstanceType: dedicated8GB, Region: fake.DefaultRegion}})

					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					instanceTypes = lo.Filter(instanceTypes, func(i *corecloudprovider.InstanceType, _ int) bool { return i.Name == dedicated8GB })

					tags := map[string]string{}
					poolInstance, err := enterpriseProvider.Create(ctx, nodeClass, nodeClaim, tags, instanceTypes)
					Expect(err).To(HaveOccurred())
					Expect(poolInstance).To(BeNil())

					Expect(linodeEnv.UnavailableOfferingsCache.IsUnavailable(dedicated8GB, fake.DefaultRegion)).To(BeTrue())
					Expect(linodeEnv.UnavailableOfferingsCache.IsUnavailable(standard8GB, fake.DefaultRegion)).To(BeFalse())
				})

				It("should create a dedicated nodepool instance", func() {
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)

					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					cheapestType, err := utils.CheapestInstanceType(instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					poolID := 100
					instanceID := 1000 + poolID*10
					now := time.Now()
					claimable := linodego.Instance{ID: instanceID, Type: cheapestType.Name, Label: defaultNodeLabel, Tags: enterpriseInstanceTags(nodePoolObj.Name, poolID), Created: &now, LKEClusterID: fake.DefaultClusterID}
					enqueueListInstances(linodeEnv, []linodego.Instance{}, []linodego.Instance{claimable})

					poolInstance, err := enterpriseProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(poolInstance).ToNot(BeNil())
					Expect(poolInstance.Type).ToNot(BeEmpty())
					Expect(poolInstance.ID).ToNot(BeZero())
				})

				It("should keep NodeClass tags off the pool and apply them to claimed instances", func() {
					nodeClass.Spec.Tags = []string{productionTag, "team=platform", "opaque-user-tag"}
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)

					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					cheapestType, err := utils.CheapestInstanceType(instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					poolID := 100
					instanceID := 1000 + poolID*10
					now := time.Now()
					claimable := linodego.Instance{ID: instanceID, Type: cheapestType.Name, Label: defaultNodeLabel, Tags: enterpriseInstanceTags(nodePoolObj.Name, poolID), Created: &now, LKEClusterID: fake.DefaultClusterID}
					enqueueListInstances(linodeEnv, []linodego.Instance{}, []linodego.Instance{claimable})

					poolInstance, err := enterpriseProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(poolInstance).ToNot(BeNil())
					Expect(poolInstance.Tags).To(ContainElement(productionTag))
					Expect(poolInstance.Tags).To(ContainElement("team=platform"))
					Expect(poolInstance.Tags).To(ContainElement("opaque-user-tag"))

					input := linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.CalledWithInput.At(0)
					Expect(input.Opts.Tags).ToNot(ContainElement("env=production"))
					Expect(input.Opts.Tags).ToNot(ContainElement("team=platform"))
					Expect(input.Opts.Tags).ToNot(ContainElement("opaque-user-tag"))
				})

				It("should handle tag conflicts with correct precedence (pool > nodeClass > instance)", func() {
					nodeClass.Spec.Tags = []string{productionTag, "conflict=nodeclass-value"}
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)

					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					cheapestType, err := utils.CheapestInstanceType(instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					poolID := 100
					instanceID := 1000 + poolID*10
					now := time.Now()
					// Instance has a conflicting KV tag
					instanceTags := append(enterpriseInstanceTags(nodePoolObj.Name, poolID), "conflict=instance-value")
					claimable := linodego.Instance{ID: instanceID, Type: cheapestType.Name, Label: defaultNodeLabel, Tags: instanceTags, Created: &now, LKEClusterID: fake.DefaultClusterID}
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), &linodego.LKENodePool{ID: poolID, Type: cheapestType.Name, Count: 1, Tags: enterprisePoolTags(nodePoolObj.Name)})
					linodeEnv.LinodeAPI.Instances.Store(instanceID, claimable)
					enqueueListInstances(linodeEnv, []linodego.Instance{}, []linodego.Instance{claimable})

					poolInstance, err := enterpriseProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(poolInstance).ToNot(BeNil())
					// NodeClass tag should override instance tag
					Expect(poolInstance.Tags).To(ContainElement("conflict=nodeclass-value"))
					Expect(poolInstance.Tags).ToNot(ContainElement("conflict=instance-value"))
					// Other tags should be preserved
					Expect(poolInstance.Tags).To(ContainElement(productionTag))
				})

				It("should preserve instance opaque tags when claiming", func() {
					nodeClass.Spec.Tags = []string{productionTag}
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)

					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					cheapestType, err := utils.CheapestInstanceType(instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					poolID := 100
					instanceID := 1000 + poolID*10
					now := time.Now()
					// Instance has opaque tags that should be preserved
					instanceTags := append(enterpriseInstanceTags(nodePoolObj.Name, poolID), "custom-opaque-tag-1", "custom-opaque-tag-2")
					claimable := linodego.Instance{ID: instanceID, Type: cheapestType.Name, Label: defaultNodeLabel, Tags: instanceTags, Created: &now, LKEClusterID: fake.DefaultClusterID}
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), &linodego.LKENodePool{ID: poolID, Type: cheapestType.Name, Count: 1, Tags: enterprisePoolTags(nodePoolObj.Name)})
					linodeEnv.LinodeAPI.Instances.Store(instanceID, claimable)
					enqueueListInstances(linodeEnv, []linodego.Instance{}, []linodego.Instance{claimable})

					poolInstance, err := enterpriseProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(poolInstance).ToNot(BeNil())
					// Opaque tags from instance should be preserved
					Expect(poolInstance.Tags).To(ContainElement("custom-opaque-tag-1"))
					Expect(poolInstance.Tags).To(ContainElement("custom-opaque-tag-2"))
					// NodeClass tags should also be added
					Expect(poolInstance.Tags).To(ContainElement(productionTag))
				})

				It("should deduplicate tags when sources have duplicates", func() {
					nodeClass.Spec.Tags = []string{productionTag, "dedup=test"}
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)

					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					cheapestType, err := utils.CheapestInstanceType(instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					poolID := 100
					instanceID := 1000 + poolID*10
					now := time.Now()
					// Instance has the same KV tag as nodeClass
					instanceTags := append(enterpriseInstanceTags(nodePoolObj.Name, poolID), "dedup=test")
					claimable := linodego.Instance{ID: instanceID, Type: cheapestType.Name, Label: defaultNodeLabel, Tags: instanceTags, Created: &now, LKEClusterID: fake.DefaultClusterID}
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), &linodego.LKENodePool{ID: poolID, Type: cheapestType.Name, Count: 1, Tags: enterprisePoolTags(nodePoolObj.Name)})
					linodeEnv.LinodeAPI.Instances.Store(instanceID, claimable)
					enqueueListInstances(linodeEnv, []linodego.Instance{}, []linodego.Instance{claimable})

					poolInstance, err := enterpriseProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(poolInstance).ToNot(BeNil())
					// Tag should appear only once
					count := 0
					for _, tag := range poolInstance.Tags {
						if tag == "dedup=test" {
							count++
						}
					}
					Expect(count).To(Equal(1))
				})

				It("should include caller-provided tags in pool tags", func() {
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)

					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					cheapestType, err := utils.CheapestInstanceType(instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					poolID := 100
					instanceID := 1000 + poolID*10
					now := time.Now()
					claimable := linodego.Instance{ID: instanceID, Type: cheapestType.Name, Label: defaultNodeLabel, Tags: enterpriseInstanceTags(nodePoolObj.Name, poolID), Created: &now, LKEClusterID: fake.DefaultClusterID}
					enqueueListInstances(linodeEnv, []linodego.Instance{}, []linodego.Instance{claimable})

					poolInstance, err := enterpriseProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{"integration": "true"}, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(poolInstance).ToNot(BeNil())

					input := linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.CalledWithInput.At(0)
					Expect(input.Opts.Tags).To(ContainElement("integration=true"))
				})

				It("should send only persistent NodeClaim taints to LKE", func() {
					nodeClaim.Spec.Taints = []corev1.Taint{{Key: "dedicated", Value: "gpu", Effect: corev1.TaintEffectNoSchedule}}
					nodeClaim.Spec.StartupTaints = []corev1.Taint{{Key: "example.com/startup", Value: "waiting", Effect: corev1.TaintEffectNoExecute}}
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)

					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					cheapestType, err := utils.CheapestInstanceType(instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					poolID := 100
					instanceID := 1000 + poolID*10
					now := time.Now()
					claimable := linodego.Instance{ID: instanceID, Type: cheapestType.Name, Label: "node-0", Tags: enterpriseInstanceTags(nodePoolObj.Name, poolID), Created: &now, LKEClusterID: fake.DefaultClusterID}
					enqueueListInstances(linodeEnv, []linodego.Instance{}, []linodego.Instance{claimable})

					poolInstance, err := enterpriseProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(poolInstance).ToNot(BeNil())

					input := linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.CalledWithInput.At(0)
					Expect(input.Opts.Taints).To(Equal([]linodego.LKENodePoolTaint{{Key: "dedicated", Value: "gpu", Effect: linodego.LKENodePoolTaintEffect(corev1.TaintEffectNoSchedule)}}))
				})

				It("should include NodeClaim labels in lke nodepool labels", func() {
					nodeClaim.Labels["env"] = "production"
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)

					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					cheapestType, err := utils.CheapestInstanceType(instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					poolID := 100
					instanceID := 1000 + poolID*10
					now := time.Now()
					claimable := linodego.Instance{ID: instanceID, Type: cheapestType.Name, Label: "node-0", Tags: enterpriseInstanceTags(nodePoolObj.Name, poolID), Created: &now, LKEClusterID: fake.DefaultClusterID}
					enqueueListInstances(linodeEnv, []linodego.Instance{}, []linodego.Instance{claimable})

					poolInstance, err := enterpriseProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(poolInstance).ToNot(BeNil())

					input := linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.CalledWithInput.At(0)
					Expect(input.Opts.Labels[karpv1.NodePoolLabelKey]).To(Equal(nodePoolObj.Name))
					Expect(input.Opts.Labels["env"]).To(Equal("production"))
				})

				It("should find existing instance by tag in enterprise tier", func() {
					poolID := 203
					instanceID := 7001
					nodeClaimTag := utils.NodeClaimTag(nodeClaim.Name)
					poolTags := []string{
						fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name),
						fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true"),
					}
					pool := &linodego.LKENodePool{ID: poolID, Type: standardNodeType, Tags: poolTags, Linodes: []linodego.LKENodePoolLinode{{InstanceID: instanceID, ID: "node-7001"}}}
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)

					now := time.Now()
					inst := linodego.Instance{ID: instanceID, Tags: []string{nodeClaimTag}, Created: &now}
					linodeEnv.LinodeAPI.Instances.Store(instanceID, inst)

					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())

					node, err := enterpriseProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(node).ToNot(BeNil())
					Expect(node.ID).To(Equal(instanceID))
				})

				It("should resolve pool by nodepool tag in enterprise tier", func() {
					poolID := 204
					instanceID := 7002
					poolTags := []string{
						fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name),
						fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true"),
					}
					pool := &linodego.LKENodePool{ID: poolID, Type: standardNodeType, Tags: poolTags, Linodes: []linodego.LKENodePoolLinode{{InstanceID: instanceID, ID: "node-7002"}}}
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)

					now := time.Now()
					inst := linodego.Instance{ID: instanceID, Tags: append(poolTags, fmt.Sprintf("%s=%d", v1.LKENodePoolTagKey, poolID)), Created: &now}
					linodeEnv.LinodeAPI.Instances.Store(instanceID, inst)

					retrieved, err := enterpriseProvider.Get(ctx, strconv.Itoa(instanceID))
					Expect(err).ToNot(HaveOccurred())
					Expect(retrieved).ToNot(BeNil())
				})
			})

			Context("Idempotency", func() {
				It("should reuse an existing instance by nodeclaim tag on the instance", func() {
					poolID := 201
					instanceID := 3001
					nodeClaimTag := utils.NodeClaimTag(nodeClaim.Name)
					poolTags := enterprisePoolTags(nodePoolObj.Name)
					pool := &linodego.LKENodePool{ID: poolID, Type: standardNodeType, Tags: poolTags, Linodes: []linodego.LKENodePoolLinode{{InstanceID: instanceID, ID: "node-3001"}}}
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)

					now := time.Now()
					inst := linodego.Instance{ID: instanceID, Tags: append(enterpriseInstanceTags(nodePoolObj.Name, poolID), nodeClaimTag), Created: &now, LKEClusterID: fake.DefaultClusterID, Label: "node-3001"}
					linodeEnv.LinodeAPI.Instances.Store(instanceID, inst)
					enqueueListInstances(linodeEnv, []linodego.Instance{inst})

					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())

					node, err := enterpriseProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(node).ToNot(BeNil())
					Expect(node.ID).To(Equal(instanceID))
					Expect(linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.Calls()).To(Equal(0))

					updatedInst, _ := linodeEnv.LinodeAPI.Instances.Load(instanceID)
					Expect(updatedInst.(linodego.Instance).Tags).To(ContainElement(nodeClaimTag))
					Expect(updatedInst.(linodego.Instance).Tags).To(ContainElement(fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name)))
					Expect(updatedInst.(linodego.Instance).Tags).To(ContainElement(fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true")))
				})

				It("should claim an unclaimed instance from an existing pool", func() {
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					cheapestType, err := utils.CheapestInstanceType(instanceTypes)
					Expect(err).ToNot(HaveOccurred())

					poolID := 202
					instanceID := 3002
					poolTags := enterprisePoolTags(nodePoolObj.Name)
					pool := &linodego.LKENodePool{ID: poolID, Type: cheapestType.Name, Tags: poolTags, Linodes: []linodego.LKENodePoolLinode{{InstanceID: instanceID, ID: "node-3002"}}}
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)

					now := time.Now()
					claimable := linodego.Instance{ID: instanceID, Type: cheapestType.Name, Label: "node-3002", Tags: enterpriseInstanceTags(nodePoolObj.Name, poolID), Created: &now, LKEClusterID: fake.DefaultClusterID}
					linodeEnv.LinodeAPI.Instances.Store(instanceID, claimable)
					enqueueListInstances(linodeEnv, []linodego.Instance{}, []linodego.Instance{claimable})

					node, err := enterpriseProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(node).ToNot(BeNil())
					Expect(node.ID).To(Equal(instanceID))
					Expect(linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.Calls()).To(Equal(0))

					updatedInst, _ := linodeEnv.LinodeAPI.Instances.Load(instanceID)
					tags := updatedInst.(linodego.Instance).Tags
					Expect(tags).To(ContainElement(utils.NodeClaimTag(nodeClaim.Name)))
					Expect(tags).To(ContainElement(fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name)))
					Expect(tags).To(ContainElement(fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true")))
					Expect(tags).To(ContainElement(fmt.Sprintf("%s=%d", v1.LKENodePoolTagKey, poolID)))
					Expect(tags).To(ContainElement(fmt.Sprintf("lke%d", fake.DefaultClusterID)))
				})

				It("should preserve existing instance tags when claiming", func() {
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					cheapestType, err := utils.CheapestInstanceType(instanceTypes)
					Expect(err).ToNot(HaveOccurred())

					poolID := 203
					instanceID := 3003
					poolTags := enterprisePoolTags(nodePoolObj.Name)
					pool := &linodego.LKENodePool{ID: poolID, Type: cheapestType.Name, Tags: poolTags, Linodes: []linodego.LKENodePoolLinode{{InstanceID: instanceID, ID: "node-3003"}}}
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)

					now := time.Now()
					existingTags := []string{"custom-tag=value", "another-tag=data"}
					instTags := append(existingTags, enterpriseInstanceTags(nodePoolObj.Name, poolID)...)
					claimable := linodego.Instance{ID: instanceID, Type: cheapestType.Name, Label: "node-3003", Tags: instTags, Created: &now, LKEClusterID: fake.DefaultClusterID}
					linodeEnv.LinodeAPI.Instances.Store(instanceID, claimable)
					enqueueListInstances(linodeEnv, []linodego.Instance{}, []linodego.Instance{claimable})

					node, err := enterpriseProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(node).ToNot(BeNil())
					Expect(node.ID).To(Equal(instanceID))
					Expect(linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.Calls()).To(Equal(0))

					updatedInst, _ := linodeEnv.LinodeAPI.Instances.Load(instanceID)
					tags := updatedInst.(linodego.Instance).Tags
					Expect(tags).To(ContainElement("custom-tag=value"))
					Expect(tags).To(ContainElement("another-tag=data"))
					Expect(tags).To(ContainElement(utils.NodeClaimTag(nodeClaim.Name)))
					Expect(tags).To(ContainElement(fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name)))
					Expect(tags).To(ContainElement(fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true")))
					Expect(tags).To(ContainElement(fmt.Sprintf("%s=%d", v1.LKENodePoolTagKey, poolID)))
					Expect(tags).To(ContainElement(fmt.Sprintf("lke%d", fake.DefaultClusterID)))
				})

				It("should handle instances with no existing tags", func() {
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					cheapestType, err := utils.CheapestInstanceType(instanceTypes)
					Expect(err).ToNot(HaveOccurred())

					poolID := 204
					instanceID := 3004
					poolTags := enterprisePoolTags(nodePoolObj.Name)
					pool := &linodego.LKENodePool{ID: poolID, Type: cheapestType.Name, Tags: poolTags, Linodes: []linodego.LKENodePoolLinode{{InstanceID: instanceID, ID: "node-3004"}}}
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)

					now := time.Now()
					claimable := linodego.Instance{ID: instanceID, Type: cheapestType.Name, Label: "node-3004", Tags: enterpriseInstanceTags(nodePoolObj.Name, poolID), Created: &now, LKEClusterID: fake.DefaultClusterID}
					linodeEnv.LinodeAPI.Instances.Store(instanceID, claimable)
					enqueueListInstances(linodeEnv, []linodego.Instance{}, []linodego.Instance{claimable})

					node, err := enterpriseProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(node).ToNot(BeNil())
					Expect(node.ID).To(Equal(instanceID))

					updatedInst, _ := linodeEnv.LinodeAPI.Instances.Load(instanceID)
					tags := updatedInst.(linodego.Instance).Tags
					Expect(tags).To(ContainElement(utils.NodeClaimTag(nodeClaim.Name)))
					Expect(tags).To(ContainElement(fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name)))
					Expect(tags).To(ContainElement(fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true")))
					Expect(tags).To(ContainElement(fmt.Sprintf("%s=%d", v1.LKENodePoolTagKey, poolID)))
					Expect(tags).To(ContainElement(fmt.Sprintf("lke%d", fake.DefaultClusterID)))
				})

				It("should claim first available unclaimed instance when multiple exist", func() {
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					cheapestType, err := utils.CheapestInstanceType(instanceTypes)
					Expect(err).ToNot(HaveOccurred())

					poolID := 205
					instanceID1 := 3010
					instanceID2 := 3005
					instanceID3 := 3015
					poolTags := enterprisePoolTags(nodePoolObj.Name)
					pool := &linodego.LKENodePool{
						ID:   poolID,
						Type: cheapestType.Name,
						Tags: poolTags,
						Linodes: []linodego.LKENodePoolLinode{
							{InstanceID: instanceID1, ID: "node-3010"},
							{InstanceID: instanceID2, ID: "node-3005"},
							{InstanceID: instanceID3, ID: "node-3015"},
						},
					}
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)

					now := time.Now()
					claimedTags := append(enterpriseInstanceTags(nodePoolObj.Name, poolID), fmt.Sprintf("%s=%s", v1.NodeClaimTagKey, "other-claim"))
					inst1 := linodego.Instance{ID: instanceID1, Type: cheapestType.Name, Label: "node-3010", Tags: claimedTags, Created: &now, LKEClusterID: fake.DefaultClusterID}
					inst2 := linodego.Instance{ID: instanceID2, Type: cheapestType.Name, Label: "node-3005", Tags: enterpriseInstanceTags(nodePoolObj.Name, poolID), Created: &now, LKEClusterID: fake.DefaultClusterID}
					inst3 := linodego.Instance{ID: instanceID3, Type: cheapestType.Name, Label: "node-3015", Tags: enterpriseInstanceTags(nodePoolObj.Name, poolID), Created: &now, LKEClusterID: fake.DefaultClusterID}
					linodeEnv.LinodeAPI.Instances.Store(instanceID1, inst1)
					linodeEnv.LinodeAPI.Instances.Store(instanceID2, inst2)
					linodeEnv.LinodeAPI.Instances.Store(instanceID3, inst3)
					enqueueListInstances(linodeEnv, []linodego.Instance{}, []linodego.Instance{inst1, inst2, inst3})

					node, err := enterpriseProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(node).ToNot(BeNil())
					Expect(node.ID).To(Equal(instanceID2))
				})
			})

			Context("Multi-node pool scaling", func() {
				It("should scale pool when no claimable instances exist", func() {
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					cheapestType, err := utils.CheapestInstanceType(instanceTypes)
					Expect(err).ToNot(HaveOccurred())

					poolID := 206
					instanceID := 3006
					newInstanceID := 3011
					nodeClaimTag := fmt.Sprintf("%s=%s", v1.NodeClaimTagKey, "other-nodeclaim")
					poolTags := enterprisePoolTags(nodePoolObj.Name)
					pool := &linodego.LKENodePool{
						ID:      poolID,
						Type:    cheapestType.Name,
						Count:   1,
						Tags:    poolTags,
						Linodes: []linodego.LKENodePoolLinode{{InstanceID: instanceID, ID: "node-3006"}},
					}
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)

					now := time.Now()
					claimedTags := append(enterpriseInstanceTags(nodePoolObj.Name, poolID), nodeClaimTag)
					alreadyClaimed := linodego.Instance{ID: instanceID, Type: cheapestType.Name, Label: "node-3006", Tags: claimedTags, Created: &now, LKEClusterID: fake.DefaultClusterID}
					claimable := linodego.Instance{ID: newInstanceID, Type: cheapestType.Name, Label: "node-3011", Tags: enterpriseInstanceTags(nodePoolObj.Name, poolID), Created: &now, LKEClusterID: fake.DefaultClusterID}
					linodeEnv.LinodeAPI.Instances.Store(instanceID, alreadyClaimed)
					linodeEnv.LinodeAPI.Instances.Store(newInstanceID, claimable)
					enqueueListInstances(linodeEnv, []linodego.Instance{}, []linodego.Instance{alreadyClaimed}, []linodego.Instance{claimable})

					node, err := enterpriseProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(node).ToNot(BeNil())
					Expect(node.ID).To(Equal(newInstanceID))
					Expect(linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.Calls()).To(Equal(0))
					Expect(linodeEnv.LinodeAPI.UpdateLKENodePoolBehavior.Calls()).To(BeNumerically(">=", 1))
				})

				It("should reuse existing pool for same (nodepool, instanceType)", func() {
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					cheapestType, err := utils.CheapestInstanceType(instanceTypes)
					Expect(err).ToNot(HaveOccurred())

					poolID := 207
					instanceID := 3008
					poolTags := enterprisePoolTags(nodePoolObj.Name)
					pool := &linodego.LKENodePool{ID: poolID, Type: cheapestType.Name, Tags: poolTags, Linodes: []linodego.LKENodePoolLinode{{InstanceID: instanceID, ID: "node-3008"}}}
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)

					now := time.Now()
					claimable := linodego.Instance{ID: instanceID, Type: cheapestType.Name, Label: "node-3008", Tags: enterpriseInstanceTags(nodePoolObj.Name, poolID), Created: &now, LKEClusterID: fake.DefaultClusterID}
					linodeEnv.LinodeAPI.Instances.Store(instanceID, claimable)
					enqueueListInstances(linodeEnv, []linodego.Instance{}, []linodego.Instance{claimable})

					node, err := enterpriseProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(node).ToNot(BeNil())
					Expect(node.ID).To(Equal(instanceID))

					Expect(linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.Calls()).To(Equal(0))
				})
			})

			Context("Tag verification", func() {
				It("should verify tags were applied before returning", func() {
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					cheapestType, err := utils.CheapestInstanceType(instanceTypes)
					Expect(err).ToNot(HaveOccurred())

					poolID := 208
					instanceID := 3009
					poolTags := enterprisePoolTags(nodePoolObj.Name)
					pool := &linodego.LKENodePool{ID: poolID, Type: cheapestType.Name, Tags: poolTags, Linodes: []linodego.LKENodePoolLinode{{InstanceID: instanceID, ID: "node-3009"}}}
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)

					now := time.Now()
					claimable := linodego.Instance{ID: instanceID, Type: cheapestType.Name, Label: "node-3009", Tags: enterpriseInstanceTags(nodePoolObj.Name, poolID), Created: &now, LKEClusterID: fake.DefaultClusterID}
					linodeEnv.LinodeAPI.Instances.Store(instanceID, claimable)
					enqueueListInstances(linodeEnv, []linodego.Instance{}, []linodego.Instance{claimable})

					node, err := enterpriseProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(node).ToNot(BeNil())
					Expect(node.ID).To(Equal(instanceID))
					Expect(linodeEnv.LinodeAPI.UpdateInstanceBehavior.Calls()).To(Equal(1))
					Expect(linodeEnv.LinodeAPI.GetInstanceBehavior.Calls()).To(BeNumerically(">=", 1))
				})
			})

			Context("Enterprise tier error paths", func() {
				It("should wrap non-retryable list errors when scanning for claimable instances", func() {
					linodeEnv.LinodeAPI.ListInstancesBehavior.Error.Set(&linodego.Error{Code: http.StatusNotFound, Message: "missing"})

					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())

					poolInstance, err := enterpriseProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).To(HaveOccurred())
					Expect(poolInstance).To(BeNil())
					Expect(err.Error()).To(ContainSubstring("missing"))
					Expect(linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.Calls()).To(Equal(0))
				})

				It("should surface instance list errors when scanning for claimable instances", func() {
					linodeEnv.LinodeAPI.ListInstancesBehavior.Error.Set(fmt.Errorf("list fail"))

					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())

					poolInstance, err := enterpriseProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).To(HaveOccurred())
					Expect(poolInstance).To(BeNil())
					Expect(err.Error()).To(ContainSubstring("list fail"))
				})
			})

			Context("Error paths", func() {
				It("should surface retryable create errors", func() {
					// Use a short deadline and no retry delay because retryable API errors (503) are
					// retried within the Create loop. A persistent error with the default 10s
					// deadline would cause the test to block unnecessarily.
					provider := lke.NewDefaultProvider(
						fake.DefaultClusterID,
						linodego.LKEVersionEnterprise,
						fake.DefaultClusterName,
						fake.DefaultRegion,
						recorder,
						linodeEnv.LinodeAPI,
						linodeEnv.UnavailableOfferingsCache,
						linodeEnv.NodePoolCache,
						lke.ProviderConfig{CreateDeadline: 25 * time.Millisecond, TagVerificationTimeout: 25 * time.Millisecond, RetryDelay: 0},
					)
					linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.Error.Set(&linodego.Error{Code: http.StatusServiceUnavailable, Message: retryMessage}, fake.MaxCalls(0))

					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())

					poolInstance, err := provider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).To(HaveOccurred())
					Expect(poolInstance).To(BeNil())
					expectRetryableCreateError(err)
				})
			})

			Context("Create options", func() {
				It("should omit the NodeClass firewall ID while propagating the Kubernetes version", func() {
					firewallID := 123
					version := fake.DefaultClusterVersion
					nodeClass.Spec.InstanceMode = &v1.InstanceMode{FirewallID: new(firewallID)}
					nodeClass.Spec.LKEMode = &v1.LKEMode{LKEK8sVersion: new(version)}

					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					cheapestType, err := utils.CheapestInstanceType(instanceTypes)
					Expect(err).ToNot(HaveOccurred())

					poolID := 100
					instanceID := 1000 + poolID*10
					now := time.Now()
					claimable := linodego.Instance{ID: instanceID, Type: cheapestType.Name, Label: "node-0", Tags: enterpriseInstanceTags(nodePoolObj.Name, poolID), Created: &now, LKEClusterID: fake.DefaultClusterID}
					linodeEnv.LinodeAPI.Instances.Store(instanceID, claimable)
					enqueueListInstances(linodeEnv, []linodego.Instance{}, []linodego.Instance{claimable})

					_, _ = enterpriseProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)

					input := linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.CalledWithInput.At(0)
					Expect(input.Opts.FirewallID).To(BeNil())
					Expect(input.Opts.K8sVersion).ToNot(BeNil())
					Expect(*input.Opts.K8sVersion).To(Equal(version))
					Expect(input.Opts.UpdateStrategy).ToNot(BeNil())
					Expect(*input.Opts.UpdateStrategy).To(Equal(linodego.LKENodePoolOnRecycle))
				})

				It("should update an existing pool to the desired kubernetes version before reuse", func() {
					version := fake.DefaultClusterVersion
					nodeClass.Spec.LKEMode = &v1.LKEMode{LKEK8sVersion: new(version)}

					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					cheapestType, err := utils.CheapestInstanceType(instanceTypes)
					Expect(err).ToNot(HaveOccurred())

					poolID := 301
					poolTags := enterprisePoolTags(nodePoolObj.Name)
					oldVersion := "1.30"
					linodeEnv.LinodeAPI.NodePools.Store(
						fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID),
						&linodego.LKENodePool{ID: poolID, Type: cheapestType.Name, Count: 1, Tags: poolTags, K8sVersion: new(oldVersion)},
					)

					now := time.Now()
					claimable := linodego.Instance{
						ID:           1000 + poolID*10,
						Type:         cheapestType.Name,
						Label:        "node-0",
						Tags:         enterpriseInstanceTags(nodePoolObj.Name, poolID),
						Created:      &now,
						LKEClusterID: fake.DefaultClusterID,
					}
					linodeEnv.LinodeAPI.Instances.Store(claimable.ID, claimable)
					enqueueListInstances(linodeEnv, []linodego.Instance{}, []linodego.Instance{claimable})

					_, err = enterpriseProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).ToNot(HaveOccurred())

					input := linodeEnv.LinodeAPI.UpdateLKENodePoolBehavior.CalledWithInput.At(0)
					Expect(input.PoolID).To(Equal(poolID))
					Expect(input.Opts.K8sVersion).ToNot(BeNil())
					Expect(*input.Opts.K8sVersion).To(Equal(version))
					Expect(input.Opts.UpdateStrategy).ToNot(BeNil())
					Expect(*input.Opts.UpdateStrategy).To(Equal(linodego.LKENodePoolOnRecycle))
				})

				It("should not update an existing pool already at the desired kubernetes version", func() {
					version := fake.DefaultClusterVersion
					nodeClass.Spec.LKEMode = &v1.LKEMode{LKEK8sVersion: new(version)}

					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					cheapestType, err := utils.CheapestInstanceType(instanceTypes)
					Expect(err).ToNot(HaveOccurred())

					poolID := 303
					linodeEnv.LinodeAPI.NodePools.Store(
						fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID),
						&linodego.LKENodePool{ID: poolID, Type: cheapestType.Name, Count: 1, Tags: enterprisePoolTags(nodePoolObj.Name), K8sVersion: new(version)},
					)

					now := time.Now()
					claimable := linodego.Instance{
						ID:           1000 + poolID*10,
						Type:         cheapestType.Name,
						Label:        "node-0",
						Tags:         enterpriseInstanceTags(nodePoolObj.Name, poolID),
						Created:      &now,
						LKEClusterID: fake.DefaultClusterID,
					}
					linodeEnv.LinodeAPI.Instances.Store(claimable.ID, claimable)
					enqueueListInstances(linodeEnv, []linodego.Instance{}, []linodego.Instance{claimable})

					_, err = enterpriseProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).ToNot(HaveOccurred())
					Expect(linodeEnv.LinodeAPI.UpdateLKENodePoolBehavior.Calls()).To(Equal(0))
				})

				It("should not classify pool-version reconciliation errors as capacity", func() {
					version := fake.DefaultClusterVersion
					nodeClass.Spec.LKEMode = &v1.LKEMode{LKEK8sVersion: new(version)}
					ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
					nodeClass = ExpectExists(ctx, env.Client, nodeClass)
					instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
					Expect(err).ToNot(HaveOccurred())
					cheapestType, err := utils.CheapestInstanceType(instanceTypes)
					Expect(err).ToNot(HaveOccurred())

					poolID := 302
					poolTags := enterprisePoolTags(nodePoolObj.Name)
					linodeEnv.LinodeAPI.NodePools.Store(
						fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID),
						&linodego.LKENodePool{ID: poolID, Type: cheapestType.Name, Count: 1, Tags: poolTags, K8sVersion: new("1.30")},
					)
					linodeEnv.LinodeAPI.UpdateLKENodePoolBehavior.Error.Set(fake.NewPlanUnavailableError(cheapestType.Name))

					poolInstance, err := enterpriseProvider.Create(ctx, nodeClass, nodeClaim, map[string]string{}, instanceTypes)
					Expect(err).To(HaveOccurred())
					Expect(poolInstance).To(BeNil())
					Expect(corecloudprovider.IsInsufficientCapacityError(err)).To(BeFalse())
					var createError *corecloudprovider.CreateError
					Expect(errors.As(err, &createError)).To(BeTrue())
					Expect(linodeEnv.UnavailableOfferingsCache.IsUnavailable(cheapestType.Name, fake.DefaultRegion)).To(BeFalse())
					Expect(linodeEnv.LinodeAPI.CreateLKENodePoolBehavior.Calls()).To(Equal(0))
				})

			})
		})
	})

	Context("Get", func() {
		Context("Standard tier", func() {
			It("should return node when available", func() {
				ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)

				instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())

				tags := map[string]string{}
				createdNode, err := linodeEnv.LKENodeProvider.Create(ctx, nodeClass, nodeClaim, tags, instanceTypes)
				Expect(err).ToNot(HaveOccurred())
				Expect(createdNode).ToNot(BeNil())

				id := fmt.Sprintf("%d", createdNode.ID)
				retrievedNode, err := linodeEnv.LKENodeProvider.Get(ctx, id)
				Expect(err).ToNot(HaveOccurred())
				Expect(retrievedNode).ToNot(BeNil())
				Expect(retrievedNode.ID).To(Equal(createdNode.ID))
			})

			It("should return error for invalid instance ID format", func() {
				_, err := linodeEnv.LKENodeProvider.Get(ctx, "invalid-id")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("parsing instance ID"))
			})

			It("should return error when instance not found in any pool", func() {
				_, err := linodeEnv.LKENodeProvider.Get(ctx, "999999")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("not found"))
			})

			It("should surface instance lookup errors", func() {
				linodeEnv.LinodeAPI.GetInstanceBehavior.Error.Set(fmt.Errorf("get fail"))

				_, err := linodeEnv.LKENodeProvider.Get(ctx, "1234")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("get fail"))
			})
		})

		Context("Enterprise tier", func() {
			var enterpriseProvider *lke.DefaultProvider

			BeforeEach(func() {
				enterpriseProvider = newEnterpriseProvider(linodeEnv, recorder)
			})

			It("should return node when available", func() {
				poolID := 1301
				instanceID := 2301
				poolTags := enterprisePoolTags(nodePoolObj.Name)
				pool := &linodego.LKENodePool{ID: poolID, Type: standardNodeType, Tags: poolTags, Linodes: []linodego.LKENodePoolLinode{{InstanceID: instanceID, ID: "node-2301"}}}
				linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)

				now := time.Now()
				inst := linodego.Instance{ID: instanceID, Tags: enterpriseInstanceTags(nodePoolObj.Name, poolID), Created: &now, LKEClusterID: fake.DefaultClusterID, Label: "node-2301"}
				linodeEnv.LinodeAPI.Instances.Store(instanceID, inst)

				retrievedNode, err := enterpriseProvider.Get(ctx, strconv.Itoa(instanceID))
				Expect(err).ToNot(HaveOccurred())
				Expect(retrievedNode).ToNot(BeNil())
				Expect(retrievedNode.ID).To(Equal(instanceID))
			})

			It("should return error for invalid instance ID format", func() {
				_, err := enterpriseProvider.Get(ctx, "invalid-id")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("parsing instance ID"))
			})

			It("should return error when instance not found in any pool", func() {
				_, err := enterpriseProvider.Get(ctx, "999999")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("not found"))
			})

			It("should surface instance lookup errors", func() {
				linodeEnv.LinodeAPI.GetInstanceBehavior.Error.Set(fmt.Errorf("get fail"))

				_, err := enterpriseProvider.Get(ctx, "1234")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("get fail"))
			})

		})
	})

	Context("List", func() {
		Context("Standard tier", func() {
			It("should return all nodes from all pools", func() {
				poolID := 301
				instanceID1 := 4001
				instanceID2 := 4002
				poolTags := []string{
					fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name),
					fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true"),
				}
				pool := &linodego.LKENodePool{
					ID:   poolID,
					Type: standard8GBType,
					Tags: poolTags,
					Linodes: []linodego.LKENodePoolLinode{
						{InstanceID: instanceID1, ID: "node-4001"},
						{InstanceID: instanceID2, ID: "node-4002"},
					},
				}
				linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)
				now := time.Now()
				inst1 := linodego.Instance{ID: instanceID1, Tags: append(poolTags, fmt.Sprintf("%s=%s", v1.NodeClaimTagKey, "nodeclaim-1")), Created: &now, LKEClusterID: fake.DefaultClusterID}
				inst2 := linodego.Instance{ID: instanceID2, Tags: append(poolTags, fmt.Sprintf("%s=%s", v1.NodeClaimTagKey, "nodeclaim-2")), Created: &now, LKEClusterID: fake.DefaultClusterID}
				linodeEnv.LinodeAPI.Instances.Store(instanceID1, inst1)
				linodeEnv.LinodeAPI.Instances.Store(instanceID2, inst2)

				nodes, err := linodeEnv.LKENodeProvider.List(ctx)
				Expect(err).ToNot(HaveOccurred())
				Expect(len(nodes)).To(Equal(2))

				instanceIDs := lo.Map(nodes, func(n *instance.Instance, _ int) int { return n.ID })
				Expect(instanceIDs).To(ContainElement(instanceID1))
				Expect(instanceIDs).To(ContainElement(instanceID2))
			})

			It("should return empty list when no pools exist", func() {
				nodes, err := linodeEnv.LKENodeProvider.List(ctx)
				Expect(err).ToNot(HaveOccurred())
				Expect(nodes).To(BeEmpty())
			})

			It("should surface list errors", func() {
				linodeEnv.LinodeAPI.ListInstancesBehavior.Error.Set(fmt.Errorf("list fail"))

				nodes, err := linodeEnv.LKENodeProvider.List(ctx)
				Expect(err).To(HaveOccurred())
				Expect(nodes).To(BeNil())
				Expect(err.Error()).To(ContainSubstring("list fail"))
			})
		})

		Context("Enterprise tier", func() {
			var enterpriseProvider *lke.DefaultProvider

			BeforeEach(func() {
				enterpriseProvider = newEnterpriseProvider(linodeEnv, recorder)
			})

			DescribeTable("should return only managed nodes from all pools", func(excludedTags []string, excludedClusterID int) {
				poolID1 := 331
				poolID2 := 332
				instanceID1 := 4301
				instanceID2 := 4302
				poolTags1 := enterprisePoolTags(nodePoolObj.Name)
				poolTags2 := enterprisePoolTags(nodePoolObj.Name)
				pool1 := &linodego.LKENodePool{
					ID:   poolID1,
					Type: standard8GBType,
					Tags: poolTags1,
					Linodes: []linodego.LKENodePoolLinode{
						{InstanceID: instanceID1, ID: "node-4301"},
					},
				}
				pool2 := &linodego.LKENodePool{
					ID:   poolID2,
					Type: standard8GBType,
					Tags: poolTags2,
					Linodes: []linodego.LKENodePoolLinode{
						{InstanceID: instanceID2, ID: "node-4302"},
					},
				}
				linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID1), pool1)
				linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID2), pool2)

				now := time.Now()
				inst1 := linodego.Instance{ID: instanceID1, Tags: enterpriseInstanceTags(nodePoolObj.Name, poolID1), Created: &now, LKEClusterID: fake.DefaultClusterID, Label: "node-4301"}
				inst2 := linodego.Instance{ID: instanceID2, Tags: enterpriseInstanceTags(nodePoolObj.Name, poolID2), Created: &now, LKEClusterID: fake.DefaultClusterID, Label: "node-4302"}
				linodeEnv.LinodeAPI.Instances.Store(instanceID1, inst1)
				linodeEnv.LinodeAPI.Instances.Store(instanceID2, inst2)
				linodeEnv.LinodeAPI.Instances.Store(4303, linodego.Instance{
					ID: 4303, Tags: excludedTags, LKEClusterID: excludedClusterID,
				})

				nodes, err := enterpriseProvider.List(ctx)
				Expect(err).ToNot(HaveOccurred())
				Expect(len(nodes)).To(Equal(2))

				instanceIDs := lo.Map(nodes, func(n *instance.Instance, _ int) int { return n.ID })
				Expect(instanceIDs).To(ContainElement(instanceID1))
				Expect(instanceIDs).To(ContainElement(instanceID2))
			},
				Entry("excluding seed workers", []string{fmt.Sprintf("lke%d", fake.DefaultClusterID)}, fake.DefaultClusterID),
				Entry("excluding managed=false", []string{v1.LabelLKEManaged + "=false", fmt.Sprintf("lke%d", fake.DefaultClusterID)}, fake.DefaultClusterID),
				Entry("excluding another cluster", []string{v1.LabelLKEManaged + "=true", "lke999"}, 999),
			)

			It("should return empty list when no pools exist", func() {
				nodes, err := enterpriseProvider.List(ctx)
				Expect(err).ToNot(HaveOccurred())
				Expect(nodes).To(BeEmpty())
			})

			It("should surface list errors", func() {
				linodeEnv.LinodeAPI.ListInstancesBehavior.Error.Set(fmt.Errorf("list fail"))

				nodes, err := enterpriseProvider.List(ctx)
				Expect(err).To(HaveOccurred())
				Expect(nodes).To(BeNil())
				Expect(err.Error()).To(ContainSubstring("list fail"))
			})

		})
	})

	Context("Delete", func() {
		DescribeTable("should preserve a concurrently created worker when deleting from a stale pool snapshot",
			func(tier linodego.LKEVersionTier) {
				ExpectApplied(ctx, env.Client, nodeClaim, nodePoolObj, nodeClass)
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)

				instanceTypes, err := linodeEnv.InstanceTypesProvider.List(ctx, nodeClass)
				Expect(err).ToNot(HaveOccurred())
				instanceTypes = lo.Filter(instanceTypes, func(instanceType *corecloudprovider.InstanceType, _ int) bool {
					return instanceType.Name == standard8GBType
				})
				Expect(instanceTypes).ToNot(BeEmpty())

				poolID := 450
				instanceID := 5501
				poolTags := []string{
					fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name),
					fmt.Sprintf("%s=true", v1.LabelLKEManaged),
				}
				linodeEnv.LinodeAPI.ClusterTier = tier
				if tier == linodego.LKEVersionEnterprise {
					poolTags = append(poolTags, fmt.Sprintf("nodepool=%d", poolID), fmt.Sprintf("lke%d", fake.DefaultClusterID))
				}
				pool := &linodego.LKENodePool{
					ID:    poolID,
					Count: 1,
					Type:  standard8GBType,
					Tags:  poolTags,
					Linodes: []linodego.LKENodePoolLinode{
						{InstanceID: instanceID, ID: "node-5501"},
					},
				}
				linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)
				now := time.Now()
				instanceTags := append(append([]string(nil), poolTags...), utils.NodeClaimTag(nodeClaim.Name))
				linodeEnv.LinodeAPI.Instances.Store(instanceID, linodego.Instance{
					ID:           instanceID,
					Type:         standard8GBType,
					Tags:         instanceTags,
					Created:      &now,
					LKEClusterID: fake.DefaultClusterID,
				})

				pauseFirstList := make(chan struct{}, 1)
				pauseFirstList <- struct{}{}
				firstListRead := make(chan struct{})
				resumeFirstList := make(chan struct{})
				var resumeOnce sync.Once
				resumeList := func() { resumeOnce.Do(func() { close(resumeFirstList) }) }
				linodeEnv.LinodeAPI.AfterListLKENodePools = func(listCtx context.Context) {
					select {
					case <-pauseFirstList:
						close(firstListRead)
						select {
						case <-resumeFirstList:
						case <-listCtx.Done():
						}
					default:
					}
				}
				provider := lke.NewDefaultProvider(
					fake.DefaultClusterID,
					tier,
					fake.DefaultClusterName,
					fake.DefaultRegion,
					recorder,
					linodeEnv.LinodeAPI,
					linodeEnv.UnavailableOfferingsCache,
					linodeEnv.NodePoolCache,
					lke.ProviderConfig{CreateDeadline: 5 * time.Second, RetryDelay: time.Millisecond},
				)

				deleteResult, stopDelete := test.StartAsync(ctx, func(asyncCtx context.Context) error {
					return provider.Delete(asyncCtx, strconv.Itoa(instanceID))
				})
				defer stopDelete()
				defer resumeList()
				select {
				case <-firstListRead:
				case <-time.After(5 * time.Second):
					Fail("Delete did not complete its initial pool lookup")
				}

				createNodeClaim := nodeClaim.DeepCopy()
				createNodeClaim.Name = "concurrent-create"
				createdInstance, err := provider.Create(ctx, nodeClass, createNodeClaim, map[string]string{}, instanceTypes)
				Expect(err).ToNot(HaveOccurred())
				Expect(createdInstance).ToNot(BeNil())

				resumeList()
				select {
				case err := <-deleteResult:
					Expect(err).ToNot(HaveOccurred())
				case <-time.After(5 * time.Second):
					Fail("Delete did not finish after the stale lookup was released")
				}

				storedPool, ok := linodeEnv.LinodeAPI.NodePools.Load(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID))
				Expect(ok).To(BeTrue())
				updatedPool, ok := storedPool.(*linodego.LKENodePool)
				Expect(ok).To(BeTrue())
				Expect(updatedPool.Linodes).To(HaveLen(1))
				Expect(updatedPool.Linodes[0].InstanceID).To(Equal(createdInstance.ID))
				_, oldInstanceExists := linodeEnv.LinodeAPI.Instances.Load(instanceID)
				Expect(oldInstanceExists).To(BeFalse())
				Expect(linodeEnv.LinodeAPI.DeleteLKENodePoolNodeBehavior.Calls()).To(Equal(1))
				Expect(linodeEnv.LinodeAPI.DeleteLKENodePoolBehavior.Calls()).To(Equal(0))
				Expect(updatedPool.Count).To(Equal(1))
			},
			Entry("Standard LKE", linodego.LKEVersionStandard),
			Entry("LKE-E", linodego.LKEVersionEnterprise),
		)

		Context("Standard tier", func() {
			It("should delete individual node when pool has multiple nodes", func() {
				poolID := 401
				instanceID1 := 5001
				instanceID2 := 5002
				poolTags := []string{
					fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name),
					fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true"),
				}
				pool := &linodego.LKENodePool{
					ID:   poolID,
					Type: standard8GBType,
					Tags: poolTags,
					Linodes: []linodego.LKENodePoolLinode{
						{InstanceID: instanceID1, ID: "node-5001"},
						{InstanceID: instanceID2, ID: "node-5002"},
					},
				}
				linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)
				now := time.Now()
				inst := linodego.Instance{ID: instanceID1, Tags: append(poolTags, utils.NodeClaimTag(nodeClaim.Name)), Created: &now}
				linodeEnv.LinodeAPI.Instances.Store(instanceID1, inst)
				inst2 := linodego.Instance{ID: instanceID2, Tags: append(poolTags, fmt.Sprintf("%s=%s", v1.NodeClaimTagKey, "other")), Created: &now}
				linodeEnv.LinodeAPI.Instances.Store(instanceID2, inst2)

				err := linodeEnv.LKENodeProvider.Delete(ctx, strconv.Itoa(instanceID1))
				Expect(err).ToNot(HaveOccurred())

				Expect(linodeEnv.LinodeAPI.DeleteLKENodePoolNodeBehavior.Calls()).To(Equal(1))
				Expect(linodeEnv.LinodeAPI.DeleteLKENodePoolBehavior.Calls()).To(Equal(0))
			})

			It("should delete pool when it's the last node", func() {
				poolID := 402
				instanceID := 5003
				poolTags := []string{
					fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name),
					fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true"),
				}
				pool := &linodego.LKENodePool{
					ID:   poolID,
					Type: standard8GBType,
					Tags: poolTags,
					Linodes: []linodego.LKENodePoolLinode{
						{InstanceID: instanceID, ID: "node-5003"},
					},
				}
				linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)
				now := time.Now()
				inst := linodego.Instance{ID: instanceID, Tags: append(poolTags, utils.NodeClaimTag(nodeClaim.Name)), Created: &now}
				linodeEnv.LinodeAPI.Instances.Store(instanceID, inst)

				err := linodeEnv.LKENodeProvider.Delete(ctx, strconv.Itoa(instanceID))
				Expect(err).ToNot(HaveOccurred())
				Expect(linodeEnv.LinodeAPI.DeleteLKENodePoolBehavior.Calls()).To(Equal(1))
			})

			It("should return not found for an invalid instance ID", func() {
				err := linodeEnv.LKENodeProvider.Delete(ctx, "invalid-id")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("parsing instance ID"))
				Expect(corecloudprovider.IsNodeClaimNotFoundError(err)).To(BeTrue())
			})

			It("should return not found when the pool list confirms instance absence", func() {
				err := linodeEnv.LKENodeProvider.Delete(ctx, "999999")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("not found"))
				Expect(corecloudprovider.IsNodeClaimNotFoundError(err)).To(BeTrue())
			})

			It("should preserve pool-list failures as retryable errors", func() {
				listErr := &linodego.Error{Code: http.StatusTooManyRequests, Message: "rate limited"}
				linodeEnv.LinodeAPI.ListLKENodePoolsBehavior.Error.Set(listErr)

				// Distinct ID: the 429 puts this instance into delete backoff on the shared provider.
				err := linodeEnv.LKENodeProvider.Delete(ctx, "999998")
				Expect(err).To(HaveOccurred())
				Expect(corecloudprovider.IsNodeClaimNotFoundError(err)).To(BeFalse())
				Expect(linodeEnv.LinodeAPI.DeleteLKENodePoolBehavior.Calls()).To(Equal(0))
			})

			It("should return not found when the pool-list API returns 404", func() {
				linodeEnv.LinodeAPI.ListLKENodePoolsBehavior.Error.Set(&linodego.Error{Code: http.StatusNotFound, Message: "cluster not found"})

				err := linodeEnv.LKENodeProvider.Delete(ctx, "999999")
				Expect(err).To(HaveOccurred())
				Expect(corecloudprovider.IsNodeClaimNotFoundError(err)).To(BeTrue())
			})

			It("should return not found when deleting the last-node pool returns 404", func() {
				poolID := 403
				instanceID := 5004
				pool := &linodego.LKENodePool{
					ID: poolID,
					Tags: []string{
						fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name),
						fmt.Sprintf("%s=true", v1.LabelLKEManaged),
					},
					Linodes: []linodego.LKENodePoolLinode{{InstanceID: instanceID, ID: "node-5004"}},
				}
				linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)
				linodeEnv.LinodeAPI.DeleteLKENodePoolBehavior.Error.Set(&linodego.Error{Code: http.StatusNotFound, Message: "pool not found"})

				err := linodeEnv.LKENodeProvider.Delete(ctx, strconv.Itoa(instanceID))
				Expect(err).To(HaveOccurred())
				Expect(corecloudprovider.IsNodeClaimNotFoundError(err)).To(BeTrue())
			})

			It("should return not found when deleting a pool node returns 404", func() {
				poolID := 404
				instanceID := 5005
				pool := &linodego.LKENodePool{
					ID: poolID,
					Tags: []string{
						fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name),
						fmt.Sprintf("%s=true", v1.LabelLKEManaged),
					},
					Linodes: []linodego.LKENodePoolLinode{
						{InstanceID: instanceID, ID: "node-5005"},
						{InstanceID: 5006, ID: "node-5006"},
					},
				}
				linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)
				linodeEnv.LinodeAPI.DeleteLKENodePoolNodeBehavior.Error.Set(&linodego.Error{Code: http.StatusNotFound, Message: "pool node not found"})

				err := linodeEnv.LKENodeProvider.Delete(ctx, strconv.Itoa(instanceID))
				Expect(err).To(HaveOccurred())
				Expect(corecloudprovider.IsNodeClaimNotFoundError(err)).To(BeTrue())
			})

			It("should surface delete errors", func() {
				pool := &linodego.LKENodePool{ID: 777, Tags: []string{fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name), fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true")}, Linodes: []linodego.LKENodePoolLinode{{InstanceID: 888, ID: "node-888"}}}
				linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, pool.ID), pool)
				linodeEnv.LinodeAPI.DeleteLKENodePoolBehavior.Error.Set(fmt.Errorf("delete fail"))

				now := time.Now()
				inst := linodego.Instance{ID: 888, Tags: append(pool.Tags, utils.NodeClaimTag(nodeClaim.Name)), Created: &now}
				linodeEnv.LinodeAPI.Instances.Store(inst.ID, inst)

				err := linodeEnv.LKENodeProvider.Delete(ctx, "888")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("delete fail"))
			})

			Context("delete backoff", func() {
				const instanceID = 9001
				var backoffProvider *lke.DefaultProvider

				BeforeEach(func() {
					backoffProvider = lke.NewDefaultProvider(
						fake.DefaultClusterID,
						linodego.LKEVersionStandard,
						fake.DefaultClusterName,
						fake.DefaultRegion,
						recorder,
						linodeEnv.LinodeAPI,
						linodeEnv.UnavailableOfferingsCache,
						linodeEnv.NodePoolCache,
						lke.ProviderConfig{BackoffBase: 50 * time.Millisecond, BackoffMax: time.Second},
					)
					pool := &linodego.LKENodePool{
						ID: 900,
						Tags: []string{
							fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name),
							fmt.Sprintf("%s=true", v1.LabelLKEManaged),
						},
						Linodes: []linodego.LKENodePoolLinode{
							{InstanceID: instanceID, ID: "node-9001"},
							{InstanceID: 9002, ID: "node-9002"},
						},
					}
					linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, pool.ID), pool)
				})

				It("should not call the API again while backing off after a retryable error", func() {
					linodeEnv.LinodeAPI.DeleteLKENodePoolNodeBehavior.Error.Set(&linodego.Error{Code: http.StatusServiceUnavailable, Message: "unavailable"}, fake.MaxCalls(1))

					err := backoffProvider.Delete(ctx, strconv.Itoa(instanceID))
					Expect(err).To(HaveOccurred())
					Expect(linodeEnv.LinodeAPI.DeleteLKENodePoolNodeBehavior.Calls()).To(Equal(1))
					listCalls := linodeEnv.LinodeAPI.ListLKENodePoolsBehavior.Calls()

					err = backoffProvider.Delete(ctx, strconv.Itoa(instanceID))
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).To(ContainSubstring("backing off"))
					Expect(err.Error()).To(ContainSubstring("unavailable"))
					Expect(linodeEnv.LinodeAPI.DeleteLKENodePoolNodeBehavior.Calls()).To(Equal(1))
					Expect(linodeEnv.LinodeAPI.ListLKENodePoolsBehavior.Calls()).To(Equal(listCalls))
				})

				It("should retry and clear the backoff once the delay elapses", func() {
					linodeEnv.LinodeAPI.DeleteLKENodePoolNodeBehavior.Error.Set(&linodego.Error{Code: http.StatusServiceUnavailable, Message: "unavailable"}, fake.MaxCalls(1))
					Expect(backoffProvider.Delete(ctx, strconv.Itoa(instanceID))).ToNot(Succeed())

					Eventually(func() error {
						return backoffProvider.Delete(ctx, strconv.Itoa(instanceID))
					}).WithTimeout(2 * time.Second).WithPolling(10 * time.Millisecond).Should(Succeed())
					Expect(linodeEnv.LinodeAPI.DeleteLKENodePoolNodeBehavior.Calls()).To(Equal(2))
				})

				for name, retryableErr := range map[string]error{
					"429":               &linodego.Error{Code: http.StatusTooManyRequests, Message: "slow down"},
					"500":               &linodego.Error{Code: http.StatusInternalServerError, Message: "internal"},
					"502":               &linodego.Error{Code: http.StatusBadGateway, Message: "bad gateway"},
					"503":               &linodego.Error{Code: http.StatusServiceUnavailable, Message: "unavailable"},
					"504":               &linodego.Error{Code: http.StatusGatewayTimeout, Message: "gateway timeout"},
					"408":               &linodego.Error{Code: http.StatusRequestTimeout, Message: "request timeout"},
					"error-sourced":     &linodego.Error{Code: linodego.ErrorFromError, Message: "wrapped error"},
					"network timeout":   &net.DNSError{Err: "i/o timeout", IsTimeout: true},
					"deadline exceeded": context.DeadlineExceeded,
					"unexpected EOF":    io.ErrUnexpectedEOF,
				} {
					It(fmt.Sprintf("should back off on retryable error: %s", name), func() {
						linodeEnv.LinodeAPI.DeleteLKENodePoolNodeBehavior.Error.Set(retryableErr, fake.MaxCalls(1))

						Expect(backoffProvider.Delete(ctx, strconv.Itoa(instanceID))).ToNot(Succeed())
						err := backoffProvider.Delete(ctx, strconv.Itoa(instanceID))
						Expect(err).To(HaveOccurred())
						Expect(err.Error()).To(ContainSubstring("backing off"))
						Expect(linodeEnv.LinodeAPI.DeleteLKENodePoolNodeBehavior.Calls()).To(Equal(1))
					})
				}

				for name, nonRetryableErr := range map[string]error{
					"403":           &linodego.Error{Code: http.StatusForbidden, Message: "forbidden"},
					"non-API error": fmt.Errorf("unknown"),
				} {
					It(fmt.Sprintf("should not back off on non-retryable error: %s", name), func() {
						linodeEnv.LinodeAPI.DeleteLKENodePoolNodeBehavior.Error.Set(nonRetryableErr, fake.MaxCalls(1))

						Expect(backoffProvider.Delete(ctx, strconv.Itoa(instanceID))).ToNot(Succeed())
						Expect(backoffProvider.Delete(ctx, strconv.Itoa(instanceID))).To(Succeed())
						Expect(linodeEnv.LinodeAPI.DeleteLKENodePoolNodeBehavior.Calls()).To(Equal(2))
					})
				}
			})
		})

		Context("Enterprise tier", func() {
			var enterpriseProvider *lke.DefaultProvider

			BeforeEach(func() {
				enterpriseProvider = newEnterpriseProvider(linodeEnv, recorder)
			})

			It("should delete individual node when pool has multiple nodes", func() {
				poolID := 411
				instanceID1 := 5101
				instanceID2 := 5102
				poolTags := enterprisePoolTags(nodePoolObj.Name)
				pool := &linodego.LKENodePool{
					ID:   poolID,
					Type: standard8GBType,
					Tags: poolTags,
					Linodes: []linodego.LKENodePoolLinode{
						{InstanceID: instanceID1, ID: "node-5101"},
						{InstanceID: instanceID2, ID: "node-5102"},
					},
				}
				linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)
				now := time.Now()
				inst := linodego.Instance{ID: instanceID1, Tags: enterpriseInstanceTags(nodePoolObj.Name, poolID), Created: &now, LKEClusterID: fake.DefaultClusterID}
				linodeEnv.LinodeAPI.Instances.Store(instanceID1, inst)
				inst2 := linodego.Instance{ID: instanceID2, Tags: enterpriseInstanceTags(nodePoolObj.Name, poolID), Created: &now, LKEClusterID: fake.DefaultClusterID}
				linodeEnv.LinodeAPI.Instances.Store(instanceID2, inst2)

				err := enterpriseProvider.Delete(ctx, strconv.Itoa(instanceID1))
				Expect(err).ToNot(HaveOccurred())

				Expect(linodeEnv.LinodeAPI.DeleteLKENodePoolNodeBehavior.Calls()).To(Equal(1))
				Expect(linodeEnv.LinodeAPI.DeleteLKENodePoolBehavior.Calls()).To(Equal(0))
			})

			It("should delete pool when it's the last node", func() {
				poolID := 412
				instanceID := 5103
				poolTags := enterprisePoolTags(nodePoolObj.Name)
				pool := &linodego.LKENodePool{
					ID:   poolID,
					Type: standard8GBType,
					Tags: poolTags,
					Linodes: []linodego.LKENodePoolLinode{
						{InstanceID: instanceID, ID: "node-5103"},
					},
				}
				linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)
				now := time.Now()
				inst := linodego.Instance{ID: instanceID, Tags: enterpriseInstanceTags(nodePoolObj.Name, poolID), Created: &now, LKEClusterID: fake.DefaultClusterID}
				linodeEnv.LinodeAPI.Instances.Store(instanceID, inst)

				err := enterpriseProvider.Delete(ctx, strconv.Itoa(instanceID))
				Expect(err).ToNot(HaveOccurred())

				Expect(linodeEnv.LinodeAPI.DeleteLKENodePoolBehavior.Calls()).To(Equal(1))
			})

			It("should return error for invalid instance ID", func() {
				err := enterpriseProvider.Delete(ctx, "invalid-id")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("parsing instance ID"))
			})

			It("should return error when instance not found", func() {
				err := enterpriseProvider.Delete(ctx, "999999")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("not found"))
			})

			It("should surface delete errors", func() {
				poolID := 777
				instanceID := 888
				poolTags := enterprisePoolTags(nodePoolObj.Name)
				pool := &linodego.LKENodePool{ID: poolID, Tags: poolTags, Linodes: []linodego.LKENodePoolLinode{{InstanceID: instanceID, ID: "node-888"}}}
				linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)
				linodeEnv.LinodeAPI.DeleteLKENodePoolBehavior.Error.Set(fmt.Errorf("delete fail"))

				now := time.Now()
				inst := linodego.Instance{ID: instanceID, Tags: enterpriseInstanceTags(nodePoolObj.Name, poolID), Created: &now, LKEClusterID: fake.DefaultClusterID}
				linodeEnv.LinodeAPI.Instances.Store(inst.ID, inst)

				err := enterpriseProvider.Delete(ctx, strconv.Itoa(instanceID))
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("delete fail"))
			})
		})
	})

	Context("CreateTags", func() {
		It("should update instance tags", func() {
			poolID := 501
			instanceID := 6001
			poolTags := []string{
				fmt.Sprintf("%s=%s", karpv1.NodePoolLabelKey, nodePoolObj.Name),
				fmt.Sprintf("%s=%s", v1.LabelLKEManaged, "true"),
			}
			pool := &linodego.LKENodePool{
				ID:      poolID,
				Type:    standard8GBType,
				Tags:    poolTags,
				Linodes: []linodego.LKENodePoolLinode{{InstanceID: instanceID, ID: "node-6001"}},
			}
			linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)

			now := time.Now()
			inst := linodego.Instance{ID: instanceID, Tags: []string{"existing-tag"}, Created: &now}
			linodeEnv.LinodeAPI.Instances.Store(instanceID, inst)

			newTags := map[string]string{
				v1.NameTagKey:      "test-node",
				v1.NodeClaimTagKey: "test-claim",
			}
			err := linodeEnv.LKENodeProvider.CreateTags(ctx, strconv.Itoa(instanceID), newTags)
			Expect(err).ToNot(HaveOccurred())

			Expect(linodeEnv.LinodeAPI.UpdateInstanceBehavior.Calls()).To(Equal(1))

			updatedInst, _ := linodeEnv.LinodeAPI.Instances.Load(instanceID)
			Expect(updatedInst.(linodego.Instance).Tags).To(ContainElement("existing-tag"))
			Expect(updatedInst.(linodego.Instance).Tags).To(ContainElement(fmt.Sprintf("%s=test-node", v1.NameTagKey)))
			Expect(updatedInst.(linodego.Instance).Tags).To(ContainElement(fmt.Sprintf("%s=test-claim", v1.NodeClaimTagKey)))
		})

		It("should return not found when fetching a missing instance returns 404", func() {
			err := linodeEnv.LKENodeProvider.CreateTags(ctx, "999999", map[string]string{"test": "value"})
			Expect(err).To(HaveOccurred())
			Expect(corecloudprovider.IsNodeClaimNotFoundError(err)).To(BeTrue())
		})

		It("should return error for invalid instance ID", func() {
			err := linodeEnv.LKENodeProvider.CreateTags(ctx, "bad-id", map[string]string{fooKey: barValue})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("parsing instance ID"))
		})

		It("should surface errors when fetching instance", func() {
			linodeEnv.LinodeAPI.GetInstanceBehavior.Error.Set(fmt.Errorf("get fail"))

			err := linodeEnv.LKENodeProvider.CreateTags(ctx, "2001", map[string]string{fooKey: barValue})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("get fail"))
			Expect(corecloudprovider.IsNodeClaimNotFoundError(err)).To(BeFalse())
		})

		It("should surface update failures", func() {
			instanceID := 9101
			now := time.Now()
			inst := linodego.Instance{ID: instanceID, Tags: []string{}, Created: &now}
			linodeEnv.LinodeAPI.Instances.Store(instanceID, inst)
			linodeEnv.LinodeAPI.UpdateInstanceBehavior.Error.Set(fmt.Errorf("boom"))

			err := linodeEnv.LKENodeProvider.CreateTags(ctx, strconv.Itoa(instanceID), map[string]string{fooKey: barValue})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("boom"))
			Expect(corecloudprovider.IsNodeClaimNotFoundError(err)).To(BeFalse())
		})

		It("should return not found when updating tags returns 404", func() {
			instanceID := 9102
			now := time.Now()
			inst := linodego.Instance{ID: instanceID, Tags: []string{}, Created: &now}
			linodeEnv.LinodeAPI.Instances.Store(instanceID, inst)
			linodeEnv.LinodeAPI.UpdateInstanceBehavior.Error.Set(&linodego.Error{Code: http.StatusNotFound, Message: "instance not found"})

			err := linodeEnv.LKENodeProvider.CreateTags(ctx, strconv.Itoa(instanceID), map[string]string{fooKey: barValue})
			Expect(err).To(HaveOccurred())
			Expect(corecloudprovider.IsNodeClaimNotFoundError(err)).To(BeTrue())
		})

		Context("Enterprise tier", func() {
			var enterpriseProvider *lke.DefaultProvider

			BeforeEach(func() {
				enterpriseProvider = newEnterpriseProvider(linodeEnv, recorder)
			})

			It("should update instance tags", func() {
				poolID := 501
				instanceID := 6001
				poolTags := enterprisePoolTags(nodePoolObj.Name)
				pool := &linodego.LKENodePool{ID: poolID, Tags: poolTags, Linodes: []linodego.LKENodePoolLinode{{InstanceID: instanceID, ID: "node-6001"}}}
				linodeEnv.LinodeAPI.NodePools.Store(fmt.Sprintf("%d-%d", fake.DefaultClusterID, poolID), pool)

				now := time.Now()
				inst := linodego.Instance{ID: instanceID, Tags: enterpriseInstanceTags(nodePoolObj.Name, poolID), Created: &now, LKEClusterID: fake.DefaultClusterID}
				linodeEnv.LinodeAPI.Instances.Store(instanceID, inst)

				newTags := map[string]string{
					v1.NameTagKey:      "test-node",
					v1.NodeClaimTagKey: "test-claim",
				}
				err := enterpriseProvider.CreateTags(ctx, strconv.Itoa(instanceID), newTags)
				Expect(err).ToNot(HaveOccurred())

				Expect(linodeEnv.LinodeAPI.UpdateInstanceBehavior.Calls()).To(Equal(1))

				updatedInst, _ := linodeEnv.LinodeAPI.Instances.Load(instanceID)
				Expect(updatedInst.(linodego.Instance).Tags).To(ContainElement(fmt.Sprintf("%s=test-node", v1.NameTagKey)))
				Expect(updatedInst.(linodego.Instance).Tags).To(ContainElement(fmt.Sprintf("%s=test-claim", v1.NodeClaimTagKey)))
			})

			It("should return error when instance not found", func() {
				err := enterpriseProvider.CreateTags(ctx, "999999", map[string]string{"test": "value"})
				Expect(err).To(HaveOccurred())
			})

			It("should return error for invalid instance ID", func() {
				err := enterpriseProvider.CreateTags(ctx, "bad-id", map[string]string{"foo": "bar"})
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("parsing instance ID"))
			})

			It("should surface errors when fetching instance", func() {
				linodeEnv.LinodeAPI.GetInstanceBehavior.Error.Set(fmt.Errorf("get fail"))

				err := enterpriseProvider.CreateTags(ctx, "2001", map[string]string{"foo": "bar"})
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("get fail"))
			})

			It("should surface update failures", func() {
				instanceID := 9101
				now := time.Now()
				inst := linodego.Instance{ID: instanceID, Tags: []string{}, Created: &now}
				linodeEnv.LinodeAPI.Instances.Store(instanceID, inst)
				linodeEnv.LinodeAPI.UpdateInstanceBehavior.Error.Set(fmt.Errorf("boom"))

				err := enterpriseProvider.CreateTags(ctx, strconv.Itoa(instanceID), map[string]string{"foo": "bar"})
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("boom"))
			})
		})
	})

})
