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
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
)

func TestSaveRegistrationRepeatsAFailedWrite(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, otilmv1alpha1.AddToScheme(scheme))
	conn := newConnector("save", "default")
	writes := 0
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(conn).WithStatusSubresource(conn).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if writes++; writes == 1 {
					return errors.New("connection refused")
				}
				return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	ctx := context.Background()
	key := client.ObjectKeyFromObject(conn)
	require.NoError(t, c.Get(ctx, key, conn))

	(&Reconciler{Client: c}).saveRegistration(ctx, conn, &otilmv1alpha1.RegistrationStatus{UUID: "uuid"})

	var stored otilmv1alpha1.Connector
	require.NoError(t, c.Get(ctx, key, &stored))
	require.NotNil(t, stored.Status.Registration)
	assert.Equal(t, "uuid", stored.Status.Registration.UUID)
	assert.Equal(t, stored.ResourceVersion, conn.ResourceVersion)
	assert.Equal(t, 2, writes)
}
