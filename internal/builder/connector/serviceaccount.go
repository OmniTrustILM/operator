/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package connector

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
	"github.com/OmniTrustILM/operator/internal/builder/common"
)

// ExistingServiceAccount returns the name of the ServiceAccount the connector uses without the
// operator managing it, or "" when spec.serviceAccount.create is not false.
func ExistingServiceAccount(conn *otilmv1alpha1.Connector) string {
	sa := conn.Spec.ServiceAccount
	if sa == nil || ptr.Deref(sa.Create, true) {
		return ""
	}
	return ptr.Deref(sa.Name, "")
}

// BuildServiceAccount constructs a ServiceAccount for the given Connector via the
// shared Component builder. Returns nil when the connector uses an existing one.
func BuildServiceAccount(conn *otilmv1alpha1.Connector) *corev1.ServiceAccount {
	if ExistingServiceAccount(conn) != "" {
		return nil
	}
	return common.BuildServiceAccount(component(conn, ""))
}
