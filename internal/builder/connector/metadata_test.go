/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package connector_test

import (
	"testing"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
	"github.com/OmniTrustILM/operator/internal/builder/connector"
)

const (
	testSharedKey = "example.com/shared"
	testOwnKey    = "example.com/own"
	testGlobalKey = "example.com/global"
	testFromConn  = "connector"
	testFromAll   = "operator"
)

// metadataConnector renders all six child objects and names its own common metadata.
func metadataConnector() *otilmv1alpha1.Connector {
	conn := newTestConnector()
	conn.Spec.CommonLabels = map[string]otilmv1alpha1.LabelValue{testSharedKey: testFromConn, testOwnKey: testFromConn}
	conn.Spec.CommonAnnotations = map[string]string{testSharedKey: testFromConn, testOwnKey: testFromConn}
	conn.Spec.Lifecycle = &otilmv1alpha1.LifecycleSpec{PodDisruptionBudget: &otilmv1alpha1.PDBSpec{Enabled: true}}
	conn.Spec.Metrics = &otilmv1alpha1.MetricsSpec{
		Enabled:        true,
		ServiceMonitor: &otilmv1alpha1.ServiceMonitorSpec{Enabled: true},
	}
	return conn
}

func globalMetadata() connector.CommonMetadata {
	return connector.CommonMetadata{
		Labels:      map[string]string{testSharedKey: testFromAll, testGlobalKey: testFromAll},
		Annotations: map[string]string{testSharedKey: testFromAll, testGlobalKey: testFromAll},
	}
}

func childObjects(t *testing.T, conn *otilmv1alpha1.Connector) []client.Object {
	t.Helper()
	sm := connector.BuildServiceMonitor(conn)
	require.IsType(t, &monitoringv1.ServiceMonitor{}, sm)
	require.NotNil(t, sm)
	pdb := connector.BuildPDB(conn)
	require.NotNil(t, pdb)
	return []client.Object{
		connector.BuildServiceAccount(conn),
		connector.BuildDeployment(conn, testChecksum),
		connector.BuildService(conn),
		connector.BuildNetworkPolicy(conn, testOperatorNamespace),
		pdb,
		sm,
	}
}

func assertCommonMetadata(t *testing.T, got map[string]string) {
	t.Helper()
	assert.Equal(t, testFromConn, got[testSharedKey], "the connector wins over the operator setting")
	assert.Equal(t, testFromConn, got[testOwnKey])
	assert.Equal(t, testFromAll, got[testGlobalKey])
}

func TestApplyCommonMetadata(t *testing.T) {
	conn := metadataConnector()
	for _, obj := range childObjects(t, conn) {
		connector.ApplyCommonMetadata(obj, conn, globalMetadata())

		assertCommonMetadata(t, obj.GetLabels())
		assertCommonMetadata(t, obj.GetAnnotations())
		assert.Equal(t, testConnectorName, obj.GetLabels()[connector.NameLabel])
		if dep, ok := obj.(*appsv1.Deployment); ok {
			assertCommonMetadata(t, dep.Spec.Template.Labels)
			assertCommonMetadata(t, dep.Spec.Template.Annotations)
			assert.Equal(t, testChecksum, dep.Spec.Template.Annotations[connector.ChecksumAnnotation])
			assert.Equal(t, connector.SelectorLabels(conn), dep.Spec.Selector.MatchLabels)
		}
	}
}

func TestApplyCommonMetadataKeepsMoreSpecificKeys(t *testing.T) {
	conn := metadataConnector()
	conn.Spec.CommonLabels[connector.ManagedByLabel] = "someone-else"
	conn.Spec.CommonLabels[connector.NameLabel] = "someone-else"
	conn.Spec.CommonAnnotations[connector.ChecksumAnnotation] = "stale"
	conn.Spec.PodLabels = map[string]string{testSharedKey: "pod"}
	conn.Spec.PodAnnotations = map[string]string{testSharedKey: "pod"}
	conn.Spec.Metrics.ServiceMonitor.Labels = map[string]string{testSharedKey: "monitor"}
	conn.Spec.ServiceAccount = &otilmv1alpha1.ConnectorServiceAccountSpec{Annotations: map[string]string{testSharedKey: "account"}}

	dep := connector.BuildDeployment(conn, testChecksum)
	connector.ApplyCommonMetadata(dep, conn, globalMetadata())
	assert.Equal(t, connector.ManagerName, dep.Labels[connector.ManagedByLabel])
	assert.Equal(t, testConnectorName, dep.Spec.Template.Labels[connector.NameLabel])
	assert.Equal(t, "pod", dep.Spec.Template.Labels[testSharedKey])
	assert.Equal(t, "pod", dep.Spec.Template.Annotations[testSharedKey])
	assert.Equal(t, testChecksum, dep.Spec.Template.Annotations[connector.ChecksumAnnotation])

	sm := connector.BuildServiceMonitor(conn)
	connector.ApplyCommonMetadata(sm, conn, globalMetadata())
	assert.Equal(t, "monitor", sm.Labels[testSharedKey])

	sa := connector.BuildServiceAccount(conn)
	connector.ApplyCommonMetadata(sa, conn, globalMetadata())
	assert.Equal(t, "account", sa.Annotations[testSharedKey])
}

func TestApplyCommonMetadataLeavesTheSpecAlone(t *testing.T) {
	conn := metadataConnector()
	conn.Spec.ServiceAccount = &otilmv1alpha1.ConnectorServiceAccountSpec{Annotations: map[string]string{"example.com/role": "a"}}
	before := conn.DeepCopy()
	global := globalMetadata()

	for _, obj := range childObjects(t, conn) {
		connector.ApplyCommonMetadata(obj, conn, global)
	}

	assert.Equal(t, before, conn)
	assert.Equal(t, globalMetadata(), global)
}

func TestApplyCommonMetadataUnsetChangesNothing(t *testing.T) {
	conn := metadataConnector()
	conn.Spec.CommonLabels, conn.Spec.CommonAnnotations = nil, nil

	want := childObjects(t, conn)
	got := childObjects(t, conn)
	for i := range got {
		connector.ApplyCommonMetadata(got[i], conn, connector.CommonMetadata{})
		assert.Equal(t, want[i], got[i])
	}
}

func TestCommonMetadataFromEnv(t *testing.T) {
	env := func(labels, annotations string) func(string) string {
		return func(name string) string {
			return map[string]string{
				connector.EnvCommonLabels:      labels,
				connector.EnvCommonAnnotations: annotations,
			}[name]
		}
	}

	got, err := connector.CommonMetadataFromEnv(env("", ""))
	require.NoError(t, err)
	assert.Empty(t, got.Labels)
	assert.Empty(t, got.Annotations)

	got, err = connector.CommonMetadataFromEnv(env(`{"team":"pki"}`, `{"Example.com/Owner":"PKI team, room 1"}`))
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"team": "pki"}, got.Labels)
	assert.Equal(t, map[string]string{"Example.com/Owner": "PKI team, room 1"}, got.Annotations)

	invalid := []struct{ name, labels, annotations, variable string }{
		{"labels not JSON", "team=pki", "", connector.EnvCommonLabels},
		{"labels not strings", `{"team":1}`, "", connector.EnvCommonLabels},
		{"labels null", "null", "", connector.EnvCommonLabels},
		{"label value null", `{"team":null}`, "", connector.EnvCommonLabels},
		{"label key", `{"a b":"c"}`, "", connector.EnvCommonLabels},
		{"label value", `{"team":"a b"}`, "", connector.EnvCommonLabels},
		{"annotations not an object", "", `["a"]`, connector.EnvCommonAnnotations},
		{"annotation key", "", `{"a/b/c":"d"}`, connector.EnvCommonAnnotations},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			_, err := connector.CommonMetadataFromEnv(env(tc.labels, tc.annotations))
			assert.ErrorContains(t, err, tc.variable)
		})
	}
}

func TestApplyCommonMetadataLeavesTheRevisionToKubernetes(t *testing.T) {
	const revision = "deployment.kubernetes.io/revision"
	conn := &otilmv1alpha1.Connector{}
	conn.Spec.CommonAnnotations = map[string]string{revision: "7", "team": "pki"}
	deploy := &appsv1.Deployment{}

	connector.ApplyCommonMetadata(deploy, conn, connector.CommonMetadata{Annotations: map[string]string{revision: "8"}})

	assert.Equal(t, map[string]string{"team": "pki"}, deploy.Annotations)
}
