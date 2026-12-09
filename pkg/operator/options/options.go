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

package options

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	coreoptions "sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/karpenter/pkg/utils/env"

	"github.com/linode/karpenter-provider-linode/pkg/utils"
)

func init() {
	coreoptions.Injectables = append(coreoptions.Injectables, &Options{})
}

type optionsKey struct{}

type Options struct {
	ClusterName               string
	ClusterRegion             string
	ClusterEndpoint           string
	VMMemoryOverheadPercent   float64
	DisableDryRun             bool
	Mode                      string
	LKECreateDeadline         time.Duration
	LKETagVerificationTimeout time.Duration
	LKERetryDelay             time.Duration
	DisableWebhook            bool
	WebhookPort               int
	SystemNamespace           string
}

func (o *Options) AddFlags(fs *coreoptions.FlagSet) {
	fs.StringVar(&o.ClusterName, "cluster-name", env.WithDefaultString("CLUSTER_NAME", ""), "[REQUIRED] The kubernetes cluster name for resource discovery.")
	fs.StringVar(&o.ClusterRegion, "cluster-region", env.WithDefaultString("CLUSTER_REGION", ""), "The region the kubernetes cluster is deployed in. [REQUIRED in instance mode]")
	fs.StringVar(&o.ClusterEndpoint, "cluster-endpoint", env.WithDefaultString("CLUSTER_ENDPOINT", ""), "The external kubernetes cluster endpoint for new nodes to connect with. If not specified, will discover the cluster endpoint using DescribeCluster API.")
	fs.Float64Var(&o.VMMemoryOverheadPercent, "vm-memory-overhead-percent", utils.WithDefaultFloat64("VM_MEMORY_OVERHEAD_PERCENT", 0.075), "The VM memory overhead as a percent that will be subtracted from the total memory for all instance types when cached information is unavailable.")
	fs.BoolVarWithEnv(&o.DisableDryRun, "disable-dry-run", "DISABLE_DRY_RUN", false, "If true, then disable dry run validation for LinodeNodeClasses.")
	fs.StringVar(&o.Mode, "mode", env.WithDefaultString("KARPENTER_MODE", "lke"), "Operating mode: 'lke' for LKE NodePool provisioning, 'instance' for direct Linode instances.")
	fs.DurationVar(&o.LKECreateDeadline, "lke-create-deadline", env.WithDefaultDuration("LKE_CREATE_DEADLINE", 10*time.Second), "Maximum time to wait for an LKE node pool instance to become claimable.")
	fs.DurationVar(&o.LKETagVerificationTimeout, "lke-tag-verification-timeout", env.WithDefaultDuration("LKE_TAG_VERIFICATION_TIMEOUT", 4*time.Second), "Maximum time to wait for LKE instance tags to be observed after claim.")
	fs.DurationVar(&o.LKERetryDelay, "lke-retry-delay", env.WithDefaultDuration("LKE_RETRY_DELAY", 2*time.Second), "Delay between LKE create retries when claimable instances are not yet available.")
	fs.BoolVarWithEnv(&o.DisableWebhook, "disable-webhook", "DISABLE_WEBHOOK", true, "If true, then do not serve the CRD conversion webhook.")
	fs.IntVar(&o.WebhookPort, "webhook-port", env.WithDefaultInt("WEBHOOK_PORT", 8443), "The port the CRD conversion webhook listens on.")
	fs.StringVar(&o.SystemNamespace, "system-namespace", env.WithDefaultString("SYSTEM_NAMESPACE", ""), "The namespace Karpenter runs in, used to locate the conversion webhook certificate secret. [REQUIRED when the webhook is enabled]")
}

func (o *Options) Parse(fs *coreoptions.FlagSet, args ...string) error {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		return fmt.Errorf("parsing flags, %w", err)
	}
	if err := o.Validate(); err != nil {
		return fmt.Errorf("validating options, %w", err)
	}
	return nil
}

func (o *Options) ToContext(ctx context.Context) context.Context {
	return ToContext(ctx, o)
}

func ToContext(ctx context.Context, opts *Options) context.Context {
	return context.WithValue(ctx, optionsKey{}, opts)
}

func FromContext(ctx context.Context) *Options {
	retval := ctx.Value(optionsKey{})
	if retval == nil {
		return nil
	}
	return retval.(*Options)
}
