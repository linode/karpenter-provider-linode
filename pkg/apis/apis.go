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

// Package apis contains Kubernetes API groups.
package apis

import (
	"github.com/awslabs/operatorpkg/object"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"

	_ "embed"
)

//go:generate controller-gen crd:omitToolVersion=true object:headerFile="../../hack/boilerplate.go.txt" paths="./..." output:crd:artifacts:config=crds
//go:generate conversion-gen --go-header-file ../../hack/boilerplate.go.txt --output-file zz_generated.conversion.go github.com/linode/karpenter-provider-linode/pkg/apis/v1alpha1
var (
	Group              = "karpenter.k8s.linode"
	CompatibilityGroup = "compatibility." + Group
	//go:embed crds/karpenter.k8s.linode_linodenodeclasses.yaml
	LinodeNodeClassCRD []byte
	//go:embed crds/karpenter.sh_nodepools.yaml
	NodePoolCRD []byte
	//go:embed crds/karpenter.sh_nodeclaims.yaml
	NodeClaimCRD []byte
	//go:embed crds/karpenter.sh_nodeoverlays.yaml
	NodeOverlayCRD []byte
	CRDs           = []*apiextensionsv1.CustomResourceDefinition{
		object.Unmarshal[apiextensionsv1.CustomResourceDefinition](LinodeNodeClassCRD),
		object.Unmarshal[apiextensionsv1.CustomResourceDefinition](NodeClaimCRD),
		object.Unmarshal[apiextensionsv1.CustomResourceDefinition](NodePoolCRD),
		object.Unmarshal[apiextensionsv1.CustomResourceDefinition](NodeOverlayCRD),
	}
)
