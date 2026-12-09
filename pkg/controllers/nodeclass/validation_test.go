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

package nodeclass_test

import (
	"fmt"
	"strings"
	"time"

	"github.com/awslabs/operatorpkg/status"
	"github.com/linode/linodego/v2"

	v1 "github.com/linode/karpenter-provider-linode/pkg/apis/v1beta1"
	"github.com/linode/karpenter-provider-linode/pkg/controllers/nodeclass"
	"github.com/linode/karpenter-provider-linode/pkg/fake"
	"github.com/linode/karpenter-provider-linode/pkg/operator/options"
	"github.com/linode/karpenter-provider-linode/pkg/test"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
)

var _ = Describe("NodeClass Validation", func() {
	BeforeEach(func() {
		nodeClass = test.LinodeNodeClass()
	})

	DescribeTable("should fail validation for restricted tags", func(tag string) {
		nodeClass.Spec.Tags = []string{tag}

		ExpectApplied(ctx, env.Client, nodeClass)
		err := ExpectObjectReconcileFailed(ctx, env.Client, controller, nodeClass)
		Expect(err).To(HaveOccurred())

		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsFalse()).To(BeTrue())
		Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).Reason).To(Equal(nodeclass.ConditionReasonTagValidationFailed))
		Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).Message).To(ContainSubstring(tag))
		Expect(nodeClass.StatusConditions().Get(status.ConditionReady).IsFalse()).To(BeTrue())
		Expect(linodeEnv.EventRecorder.Events()).To(BeEmpty())
	},
		Entry("nodepool key", "karpenter.sh/nodepool=test"),
		Entry("nodeclass key", "karpenter.k8s.linode/linodenodeclass=test"),
		Entry("lke managed key", "karpenter.k8s.linode/lke-managed=true"),
		Entry("nodeclaim key", "karpenter.sh/nodeclaim=test"),
		Entry("cluster name key", "lke-cluster-name=test"),
		Entry("Name key", "Name=test"),
	)

	It("should allow non-restricted tags", func() {
		nodeClass.Spec.Tags = []string{"owner=platform", "opaque-user-tag"}

		ExpectApplied(ctx, env.Client, nodeClass)
		res := ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)

		Expect(res.RequeueAfter).To(Equal(10 * time.Minute))
		Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsTrue()).To(BeTrue())
		Expect(nodeClass.StatusConditions().Get(status.ConditionReady).IsTrue()).To(BeTrue())
	})

	DescribeTable("should fail validation when instance-only fields are set in LKE mode", func(mutate func(*v1.LinodeNodeClass), field string) {
		mutate(nodeClass)

		ExpectApplied(ctx, env.Client, nodeClass)
		err := ExpectObjectReconcileFailed(ctx, env.Client, controller, nodeClass)
		Expect(err).To(HaveOccurred())

		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		condition := nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded)
		Expect(condition.IsFalse()).To(BeTrue())
		Expect(condition.Reason).To(Equal(nodeclass.ConditionReasonUnsupportedInstanceFields))
		Expect(condition.Message).To(ContainSubstring(field))
		Expect(nodeClass.StatusConditions().Get(status.ConditionReady).IsFalse()).To(BeTrue())
	},
		Entry("image", func(nc *v1.LinodeNodeClass) {
			nc.Spec.InstanceMode = &v1.InstanceMode{Image: "linode/ubuntu22.04"}
		}, "image"),
		Entry("authorizedKeys", func(nc *v1.LinodeNodeClass) {
			nc.Spec.InstanceMode = &v1.InstanceMode{AuthorizedKeys: []string{"ssh-rsa AAAA"}}
		}, "authorizedKeys"),
		Entry("authorizedUsers", func(nc *v1.LinodeNodeClass) {
			nc.Spec.InstanceMode = &v1.InstanceMode{AuthorizedUsers: []string{"admin"}}
		}, "authorizedUsers"),
		Entry("backupsEnabled", func(nc *v1.LinodeNodeClass) {
			nc.Spec.InstanceMode = &v1.InstanceMode{BackupsEnabled: true}
		}, "backupsEnabled"),
		Entry("placementGroup", func(nc *v1.LinodeNodeClass) {
			nc.Spec.InstanceMode = &v1.InstanceMode{PlacementGroup: &v1.InstanceCreatePlacementGroupOptions{ID: 1}}
		}, "placementGroup"),
		Entry("vpcID", func(nc *v1.LinodeNodeClass) {
			id := 123
			nc.Spec.InstanceMode = &v1.InstanceMode{VPCID: &id}
		}, "vpcID"),
		Entry("ipv6Options", func(nc *v1.LinodeNodeClass) {
			nc.Spec.InstanceMode = &v1.InstanceMode{IPv6Options: &v1.IPv6CreateOptions{}}
		}, "ipv6Options"),
		Entry("configuration", func(nc *v1.LinodeNodeClass) {
			nc.Spec.InstanceMode = &v1.InstanceMode{Configuration: &v1.InstanceConfiguration{}}
		}, "configuration"),
		Entry("swapSize", func(nc *v1.LinodeNodeClass) {
			size := 512
			nc.Spec.InstanceMode = &v1.InstanceMode{SwapSize: &size}
		}, "swapSize"),
		Entry("diskEncryption", func(nc *v1.LinodeNodeClass) {
			nc.Spec.InstanceMode = &v1.InstanceMode{DiskEncryption: linodego.InstanceDiskEncryption("enabled")}
		}, "diskEncryption"),
		Entry("kubelet", func(nc *v1.LinodeNodeClass) {
			nc.Spec.InstanceMode = &v1.InstanceMode{Kubelet: &v1.KubeletConfiguration{}}
		}, "kubelet"),
	)

	It("should report all unsupported instance-only fields set in LKE mode", func() {
		vpcID := 7
		nodeClass.Spec.InstanceMode = &v1.InstanceMode{
			Image:          "linode/ubuntu22.04",
			BackupsEnabled: true,
			VPCID:          &vpcID,
			Kubelet:        &v1.KubeletConfiguration{},
		}

		ExpectApplied(ctx, env.Client, nodeClass)
		err := ExpectObjectReconcileFailed(ctx, env.Client, controller, nodeClass)
		Expect(err).To(HaveOccurred())

		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		condition := nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded)
		Expect(condition.IsFalse()).To(BeTrue())
		Expect(condition.Reason).To(Equal(nodeclass.ConditionReasonUnsupportedInstanceFields))
		Expect(condition.Message).To(And(ContainSubstring("image"), ContainSubstring("backupsEnabled"), ContainSubstring("vpcID"), ContainSubstring("kubelet")))
		Expect(nodeClass.StatusConditions().Get(status.ConditionReady).IsFalse()).To(BeTrue())
	})

	It("should fail validation when LKE-only fields are set in instance mode", func() {
		mode := "instance"
		ctx = options.ToContext(ctx, test.Options(test.OptionsFields{Mode: &mode}))
		nodeClass.Spec.LKEMode = &v1.LKEMode{LKEK8sVersion: new("v1.31.9+lke7")}

		ExpectApplied(ctx, env.Client, nodeClass)
		err := ExpectObjectReconcileFailed(ctx, env.Client, controller, nodeClass)
		Expect(err).To(HaveOccurred())

		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		condition := nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded)
		Expect(condition.IsFalse()).To(BeTrue())
		Expect(condition.Reason).To(Equal(nodeclass.ConditionReasonUnsupportedLKEFields))
		Expect(condition.Message).To(ContainSubstring("lkeK8sVersion"))
		Expect(nodeClass.StatusConditions().Get(status.ConditionReady).IsFalse()).To(BeTrue())
	})

	It("should allow instance-only fields when not in LKE mode", func() {
		mode := "instance"
		ctx = options.ToContext(ctx, test.Options(test.OptionsFields{Mode: &mode}))
		nodeClass.Spec.InstanceMode = &v1.InstanceMode{
			Image:      "linode/ubuntu22.04",
			FirewallID: new(123),
		}

		ExpectApplied(ctx, env.Client, nodeClass)
		res := ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)

		Expect(res.RequeueAfter).To(Equal(10 * time.Minute))
		Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsTrue()).To(BeTrue())
		Expect(nodeClass.StatusConditions().Get(status.ConditionReady).IsTrue()).To(BeTrue())
	})

	It("should reject overlong user tags before LKE API validation", func() {
		tag := "env=" + strings.Repeat("a", 47)
		nodeClass.Spec.Tags = []string{tag}
		nodeClass.Spec.LKEMode = &v1.LKEMode{LKEK8sVersion: new("v1.31.9+lke7")}

		ExpectApplied(ctx, env.Client, nodeClass)
		err := ExpectObjectReconcileFailed(ctx, env.Client, controller, nodeClass)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(tag))
		Expect(linodeEnv.LinodeAPI.GetLKEClusterBehavior.Calls()).To(Equal(0))
	})

	It("should reject an overlong generated cluster tag before LKE API validation", func() {
		clusterName := strings.Repeat("c", 23)
		ctx = options.ToContext(ctx, test.Options(test.OptionsFields{ClusterName: &clusterName}))
		nodeClass.Spec.LKEMode = &v1.LKEMode{LKEK8sVersion: new("v1.31.9+lke7")}

		ExpectApplied(ctx, env.Client, nodeClass)
		err := ExpectObjectReconcileFailed(ctx, env.Client, controller, nodeClass)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("kubernetes.io/cluster/" + clusterName + "=owned"))

		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsFalse()).To(BeTrue())
		Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).Reason).To(Equal(nodeclass.ConditionReasonTagValidationFailed))
		Expect(linodeEnv.LinodeAPI.GetLKEClusterBehavior.Calls()).To(Equal(0))
	})

	It("should report all tag validation failures", func() {
		clusterName := strings.Repeat("c", 23)
		ctx = options.ToContext(ctx, test.Options(test.OptionsFields{ClusterName: &clusterName}))
		restrictedTag := "karpenter.sh/nodepool=test"
		overlongUserTag := "env=" + strings.Repeat("a", 47)
		overlongClusterTag := "kubernetes.io/cluster/" + clusterName + "=owned"
		nodeClass.Spec.Tags = []string{restrictedTag, overlongUserTag}
		nodeClass.Spec.LKEMode = &v1.LKEMode{LKEK8sVersion: new("v1.31.9+lke7")}

		ExpectApplied(ctx, env.Client, nodeClass)
		err := ExpectObjectReconcileFailed(ctx, env.Client, controller, nodeClass)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(restrictedTag))
		Expect(err.Error()).To(ContainSubstring(overlongUserTag))
		Expect(err.Error()).To(ContainSubstring(overlongClusterTag))

		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		condition := nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded)
		Expect(condition.IsFalse()).To(BeTrue())
		Expect(condition.Message).To(ContainSubstring(restrictedTag))
		Expect(condition.Message).To(ContainSubstring(overlongUserTag))
		Expect(condition.Message).To(ContainSubstring(overlongClusterTag))
		Expect(linodeEnv.LinodeAPI.GetLKEClusterBehavior.Calls()).To(Equal(0))
	})

	DescribeTable("should accept lkeK8sVersion when it matches the control plane",
		func(tier linodego.LKEVersionTier, version string) {
			nodeClass.Spec.LKEMode = &v1.LKEMode{LKEK8sVersion: new(version)}
			linodeEnv.LinodeAPI.ClusterTier = tier
			linodeEnv.LinodeAPI.ClusterVersion = version

			ExpectApplied(ctx, env.Client, nodeClass)
			res := ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)

			Expect(res.RequeueAfter).To(Equal(10 * time.Minute))
			Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsTrue()).To(BeTrue())
			Expect(nodeClass.StatusConditions().Get(status.ConditionReady).IsTrue()).To(BeTrue())
			Expect(linodeEnv.EventRecorder.Events()).To(BeEmpty())
		},
		Entry("Standard tier", linodego.LKEVersionStandard, fake.DefaultClusterVersion),
		Entry("Enterprise tier", linodego.LKEVersionEnterprise, "v1.31.9+lke7"),
	)

	DescribeTable("should set ValidationSucceeded false when lkeK8sVersion does not match the control plane",
		func(tier linodego.LKEVersionTier, clusterVersion, desired string) {
			nodeClass.Spec.LKEMode = &v1.LKEMode{LKEK8sVersion: new(desired)}
			linodeEnv.LinodeAPI.ClusterTier = tier
			linodeEnv.LinodeAPI.ClusterVersion = clusterVersion

			ExpectApplied(ctx, env.Client, nodeClass)
			res := ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)

			Expect(res.RequeueAfter).To(Equal(time.Minute))
			condition := nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded)
			Expect(condition.IsFalse()).To(BeTrue())
			Expect(condition.Reason).To(Equal(nodeclass.ConditionReasonLKEK8sVersionControlPlaneMismatch))
			Expect(condition.Message).To(ContainSubstring(fmt.Sprintf("control plane version %q", clusterVersion)))
			Expect(nodeClass.StatusConditions().Get(status.ConditionReady).IsFalse()).To(BeTrue())
			Expect(linodeEnv.EventRecorder.Calls(nodeclass.ConditionReasonLKEK8sVersionControlPlaneMismatch)).To(Equal(1))
		},
		Entry("Standard tier, invalid version", linodego.LKEVersionStandard, fake.DefaultClusterVersion, "notaversion"),
		Entry("Standard tier, different version", linodego.LKEVersionStandard, fake.DefaultClusterVersion, "1.32"),
		Entry("Enterprise tier, invalid version", linodego.LKEVersionEnterprise, "v1.31.9+lke7", "notaversion"),
		Entry("Enterprise tier, different version", linodego.LKEVersionEnterprise, "v1.31.9+lke7", "v1.32.8+lke13"),
		Entry("Enterprise tier, different LKE build", linodego.LKEVersionEnterprise, "v1.31.9+lke7", "v1.31.9+lke8"),
	)

	DescribeTable("should reject firewallID in LKE mode",
		func(tier linodego.LKEVersionTier) {
			nodeClass.Spec.InstanceMode = &v1.InstanceMode{FirewallID: new(123)}
			linodeEnv.LinodeAPI.ClusterTier = tier

			ExpectApplied(ctx, env.Client, nodeClass)
			err := ExpectObjectReconcileFailed(ctx, env.Client, controller, nodeClass)
			Expect(err).To(HaveOccurred())
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)

			condition := nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded)
			Expect(condition.IsFalse()).To(BeTrue())
			Expect(condition.Reason).To(Equal(nodeclass.ConditionReasonUnsupportedInstanceFields))
			Expect(condition.Message).To(ContainSubstring("firewallID"))
			Expect(nodeClass.StatusConditions().Get(status.ConditionReady).IsFalse()).To(BeTrue())
			Expect(linodeEnv.LinodeAPI.GetLKEClusterBehavior.Calls()).To(Equal(0))
		},
		Entry("Standard tier", linodego.LKEVersionStandard),
		Entry("Enterprise tier", linodego.LKEVersionEnterprise),
	)

	It("should not look up the cluster when lkeK8sVersion is not set", func() {
		linodeEnv.LinodeAPI.ClusterTier = linodego.LKEVersionStandard

		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)

		Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsTrue()).To(BeTrue())
		Expect(linodeEnv.LinodeAPI.GetLKEClusterBehavior.Calls()).To(Equal(0))
	})

	It("should return an error on transient GetLKECluster failures without setting a false condition", func() {
		nodeClass.Spec.LKEMode = &v1.LKEMode{LKEK8sVersion: new("v1.31.9+lke7")}
		linodeEnv.LinodeAPI.ClusterTier = linodego.LKEVersionEnterprise
		linodeEnv.LinodeAPI.GetLKEClusterBehavior.Error.Set(fmt.Errorf("boom"))

		ExpectApplied(ctx, env.Client, nodeClass)
		err := ExpectObjectReconcileFailed(ctx, env.Client, controller, nodeClass)
		Expect(err).To(HaveOccurred())

		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsFalse()).To(BeFalse())
		Expect(linodeEnv.EventRecorder.Events()).To(BeEmpty())
	})

	It("should return an error without calling the Linode API when the LKE cluster ID is not configured", func() {
		controller = nodeclass.NewController(
			env.Client,
			cloudProvider,
			linodeEnv.EventRecorder,
			fake.DefaultRegion,
			0,
			linodeEnv.InstanceTypesProvider,
			linodeEnv.LinodeAPI,
			linodeEnv.ValidationCache,
			options.FromContext(ctx).DisableDryRun,
		)
		nodeClass.Spec.LKEMode = &v1.LKEMode{LKEK8sVersion: new("v1.31.9+lke7")}

		ExpectApplied(ctx, env.Client, nodeClass)
		err := ExpectObjectReconcileFailed(ctx, env.Client, controller, nodeClass)
		Expect(err).To(MatchError(ContainSubstring("LKE cluster ID is not configured")))
		Expect(linodeEnv.LinodeAPI.GetLKEClusterBehavior.Calls()).To(Equal(0))
	})

	It("should revalidate lkeK8sVersion on spec updates", func() {
		nodeClass.Spec.LKEMode = &v1.LKEMode{LKEK8sVersion: new("v1.32.8+lke13")}
		linodeEnv.LinodeAPI.ClusterTier = linodego.LKEVersionEnterprise
		linodeEnv.LinodeAPI.ClusterVersion = "v1.31.9+lke7"

		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsFalse()).To(BeTrue())

		nodeClass.Spec.LKEMode = &v1.LKEMode{LKEK8sVersion: new("v1.31.9+lke7")}
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, controller, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)

		Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeValidationSucceeded).IsTrue()).To(BeTrue())
		Expect(nodeClass.StatusConditions().Get(status.ConditionReady).IsTrue()).To(BeTrue())
	})
})
