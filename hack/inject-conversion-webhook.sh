#!/bin/bash
# Copyright 2026 Akamai Technologies, Inc.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Adds the (Helm templated) conversion webhook config to the chart's LinodeNodeClass CRD.
# controller-gen cannot generate spec.conversion, so this runs after the CRDs are copied into the chart.
# The CA bundle is intentionally absent: the Karpenter controller injects it at runtime.
set -eu -o pipefail

crd="${1:-charts/karpenter-crd/templates/karpenter.k8s.linode_linodenodeclasses.yaml}"

if grep -q "^  conversion:$" "$crd"; then
  exit 0
fi

awk '
  { print }
  /^spec:$/ {
    print "  conversion:"
    print "    strategy: Webhook"
    print "    webhook:"
    print "      conversionReviewVersions:"
    print "        - v1"
    print "      clientConfig:"
    print "        service:"
    print "          name: {{ .Values.webhook.serviceName }}"
    print "          namespace: {{ .Values.webhook.serviceNamespace | default .Release.Namespace }}"
    print "          path: /convert"
    print "          port: {{ .Values.webhook.port }}"
  }
' "$crd" >"$crd.new" && mv "$crd.new" "$crd"
