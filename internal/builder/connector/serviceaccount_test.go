/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package connector_test

import (
	"testing"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
	"github.com/OmniTrustILM/operator/internal/builder/connector"
	"github.com/stretchr/testify/assert"
	"k8s.io/utils/ptr"
)

func TestBuildServiceAccount(t *testing.T) {
	conn := newTestConnector()
	sa := connector.BuildServiceAccount(conn)

	assert.Equal(t, testConnectorName, sa.Name)
	assert.Equal(t, "default", sa.Namespace)
	assert.Equal(t, testConnectorName, sa.Labels[connector.NameLabel])
	assert.Equal(t, "ilm-operator", sa.Labels[connector.ManagedByLabel])
}

func TestExistingServiceAccount(t *testing.T) {
	const name = "workload-identity"
	cases := []struct {
		name     string
		spec     *otilmv1alpha1.ConnectorServiceAccountSpec
		existing string
	}{
		{"absent block", nil, ""},
		{"name alone", &otilmv1alpha1.ConnectorServiceAccountSpec{Name: ptr.To(name)}, ""},
		{"create", &otilmv1alpha1.ConnectorServiceAccountSpec{Create: ptr.To(true), Name: ptr.To(name)}, ""},
		{"do not create", &otilmv1alpha1.ConnectorServiceAccountSpec{Create: ptr.To(false), Name: ptr.To(name)}, name},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conn := newTestConnector()
			conn.Spec.ServiceAccount = tc.spec

			assert.Equal(t, tc.existing, connector.ExistingServiceAccount(conn))
			assert.Equal(t, tc.existing == "", connector.BuildServiceAccount(conn) != nil)
			if tc.spec != nil {
				assert.Equal(t, name, connector.BuildDeployment(conn, testChecksum).Spec.Template.Spec.ServiceAccountName)
			}
		})
	}
}
