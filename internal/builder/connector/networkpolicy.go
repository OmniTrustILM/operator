/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package connector

import (
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
	"github.com/OmniTrustILM/operator/internal/builder/common"
)

// BuildNetworkPolicy constructs the Connector's NetworkPolicy via the shared Component builder: the
// connector's Service ports accept traffic only from pods in its namespace, from the operator's pods
// in operatorNamespace and from the sources in spec.networkPolicy.ingressFrom. An additional port
// with its own ingressFrom gets a further rule for that port alone. Returns nil when
// spec.networkPolicy.enabled is false.
func BuildNetworkPolicy(conn *otilmv1alpha1.Connector, operatorNamespace string) *networkingv1.NetworkPolicy {
	if !common.WorkloadNetworkPolicyEnabled(conn.Spec.NetworkPolicy) {
		return nil
	}
	np := common.BuildNetworkPolicy(component(conn, ""), operatorNamespace, common.WorkloadNetworkPolicyPeers(conn.Spec.NetworkPolicy)...)
	for _, p := range conn.Spec.AdditionalPorts {
		if len(p.IngressFrom) == 0 {
			continue
		}
		// By name, the rule does not match a pod of an earlier revision that serves the API on this number.
		np.Spec.Ingress = append(np.Spec.Ingress, networkingv1.NetworkPolicyIngressRule{
			Ports: []networkingv1.NetworkPolicyPort{{Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(intstr.FromString(p.Name))}},
			From:  p.IngressFrom,
		})
	}
	return np
}
