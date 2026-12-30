/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package connector

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
	connbuilder "github.com/OmniTrustILM/operator/internal/builder/connector"
	"github.com/OmniTrustILM/operator/internal/registration"
)

// saveFixture stores a Connector and returns it as read, with a Reconciler whose first status write
// fails.
func saveFixture(t *testing.T) (*Reconciler, *otilmv1alpha1.Connector) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, otilmv1alpha1.AddToScheme(scheme))
	conn := newConnector("save", "default")
	conn.UID, conn.Generation = "original", 1
	failed := false
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(conn).WithStatusSubresource(conn).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if !failed {
					failed = true
					return errors.New("connection refused")
				}
				return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(conn), conn))
	return &Reconciler{Client: c, APIReader: c}, conn
}

func storedConnector(t *testing.T, r *Reconciler, conn *otilmv1alpha1.Connector) *otilmv1alpha1.Connector {
	t.Helper()
	var stored otilmv1alpha1.Connector
	require.NoError(t, r.Get(context.Background(), client.ObjectKeyFromObject(conn), &stored))
	return &stored
}

func TestSaveRegistrationRepeatsAFailedWrite(t *testing.T) {
	r, conn := saveFixture(t)

	require.NoError(t, r.saveRegistration(context.Background(), conn, &otilmv1alpha1.RegistrationStatus{UUID: "uuid"}))

	stored := storedConnector(t, r, conn)
	require.NotNil(t, stored.Status.Registration)
	assert.Equal(t, "uuid", stored.Status.Registration.UUID)
	assert.Equal(t, stored.ResourceVersion, conn.ResourceVersion)
}

func TestSaveRegistrationAfterASpecChange(t *testing.T) {
	r, conn := saveFixture(t)
	conn.Generation = 0
	before := conn.ResourceVersion

	require.NoError(t, r.saveRegistration(context.Background(), conn, &otilmv1alpha1.RegistrationStatus{UUID: "uuid"}))

	require.NotNil(t, storedConnector(t, r, conn).Status.Registration)
	assert.Equal(t, before, conn.ResourceVersion, "the final status write must still conflict")
}

func TestRegistrationLeavesAReplacementAlone(t *testing.T) {
	r, conn := saveFixture(t)
	conn.UID = "deleted"

	unchanged, err := r.readRegistration(context.Background(), conn)
	require.NoError(t, err)
	assert.False(t, unchanged)
	require.Error(t, r.saveRegistration(context.Background(), conn, &otilmv1alpha1.RegistrationStatus{UUID: "uuid"}))
	assert.Nil(t, storedConnector(t, r, conn).Status.Registration)
}

func TestRolloutComplete(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	conn := newConnector("rollout", "default")
	complete := appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 2, UpdatedReplicas: 2, AvailableReplicas: 2}
	tests := []struct {
		name    string
		desired int32
		change  func(*appsv1.DeploymentStatus)
		want    bool
	}{
		{"all pods are new and available", 2, func(*appsv1.DeploymentStatus) {}, true},
		{"the new template was not seen yet", 2, func(s *appsv1.DeploymentStatus) { s.ObservedGeneration = 1 }, false},
		{"an old pod is left", 2, func(s *appsv1.DeploymentStatus) { s.Replicas = 3 }, false},
		{"a new pod is not available", 2, func(s *appsv1.DeploymentStatus) { s.AvailableReplicas = 1 }, false},
		{"scaled to zero", 0, func(s *appsv1.DeploymentStatus) {
			*s = appsv1.DeploymentStatus{ObservedGeneration: 2}
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deploy := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: connbuilder.ChildResourceName(conn), Namespace: conn.Namespace, Generation: 2},
				Spec:       appsv1.DeploymentSpec{Replicas: &tt.desired},
				Status:     complete,
			}
			tt.change(&deploy.Status)
			r := &Reconciler{APIReader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(deploy).Build()}

			got, err := r.rolloutComplete(context.Background(), conn)

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestRegistrationStatusKeepsAVersionNotSentYet(t *testing.T) {
	waiting := otilmv1alpha1.RegistrationVersionStatus{Version: v2, Message: "later", FailedAttempts: 3}
	registered := otilmv1alpha1.RegistrationVersionStatus{Version: v1, UUID: "uuid"}
	targets := []registration.Target{{Version: v1}, {Version: v2}}

	status := registrationStatus(targets, replaceResult([]otilmv1alpha1.RegistrationVersionStatus{waiting}, registered))

	assert.Equal(t, "uuid", status.UUID)
	assert.Equal(t, []otilmv1alpha1.RegistrationVersionStatus{registered, waiting}, status.Versions)
}
