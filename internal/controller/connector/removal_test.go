/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package connector

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
	"github.com/OmniTrustILM/operator/internal/monitoring"
)

const (
	testUUIDv1   = "11111111-1111-4111-8111-111111111111"
	testUUIDv2   = "22222222-2222-4222-8222-222222222222"
	testToken    = "header.payload.signature"
	testOperator = "system:serviceaccount:operator-ns:operator-sa"
)

// removalFixture is a deleted Connector, the platform it is registered with and the operator's
// identity in the cluster.
type removalFixture struct {
	conn     *otilmv1alpha1.Connector
	username string
	tokenErr error
	answer   func(uuid string) (status int, body string)

	platform string
	removed  []string
	audience []string
	recorder *record.FakeRecorder
	client   client.Client
}

func newRemovalFixture() *removalFixture {
	conn := newConnector("removal", "default")
	conn.UID = "removal-uid"
	conn.Finalizers = []string{finalizerName}
	conn.Spec.Registration = &otilmv1alpha1.RegistrationSpec{
		Name: "removal", AuthType: "none", RemoveOnDelete: true, PlatformURL: "http://changed.invalid/api",
	}
	conn.Status.Registration = &otilmv1alpha1.RegistrationStatus{Versions: []otilmv1alpha1.RegistrationVersionStatus{
		{Version: otilmv1alpha1.ConnectorVersionV2, UUID: testUUIDv2},
	}}
	return &removalFixture{
		conn: conn, username: testOperator,
		answer: func(string) (int, string) { return http.StatusNoContent, "" },
	}
}

// platformOf is the platform that issued uuid, a different one for each.
func (f *removalFixture) platformOf(uuid string) string { return f.platform + "/platform-" + uuid }

// reconcile stores the Connector, deleted the given time ago, and reconciles it once.
func (f *removalFixture) reconcile(t *testing.T, deletedAgo time.Duration) ctrl.Result {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodDelete, r.Method)
		assert.Equal(t, "Bearer "+testToken, r.Header.Get("Authorization"))
		_, uuid, _ := strings.Cut(r.URL.Path, "/v2/connectors/")
		assert.Equal(t, f.platformOf(uuid)+"/v2/connectors/"+uuid, "http://"+r.Host+r.URL.Path)
		f.removed = append(f.removed, uuid)
		status, body := f.answer(uuid)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	f.platform = server.URL
	if status := f.conn.Status.Registration; status != nil {
		for i, version := range status.Versions {
			status.Versions[i].PlatformURL = f.platformOf(version.UUID)
		}
	}
	deleted := metav1.NewTime(time.Now().Add(-deletedAgo))
	f.conn.DeletionTimestamp = &deleted

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, otilmv1alpha1.AddToScheme(scheme))
	f.client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(f.conn).WithStatusSubresource(f.conn).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
				obj.(*authenticationv1.SelfSubjectReview).Status.UserInfo.Username = f.username
				return nil
			},
			SubResourceCreate: func(ctx context.Context, _ client.Client, sub string, obj, body client.Object, _ ...client.SubResourceCreateOption) error {
				assert.Equal(t, "token", sub)
				assert.False(t, log.FromContext(ctx).Enabled(), "the client must not log the answer")
				assert.Equal(t, client.ObjectKey{Namespace: "operator-ns", Name: "operator-sa"}, client.ObjectKeyFromObject(obj))
				request := body.(*authenticationv1.TokenRequest)
				f.audience = append(f.audience, request.Spec.Audiences...)
				assert.EqualValues(t, 600, *request.Spec.ExpirationSeconds)
				request.Status.Token = testToken
				return f.tokenErr
			},
		}).Build()
	f.recorder = record.NewFakeRecorder(20)
	r := &Reconciler{Client: f.client, APIReader: f.client, Scheme: scheme, Recorder: f.recorder}
	ctx := log.IntoContext(context.Background(), zap.New(zap.WriteTo(io.Discard)))
	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.conn)})
	require.NoError(t, err)
	return result
}

func (f *removalFixture) released() bool {
	err := f.client.Get(context.Background(), client.ObjectKeyFromObject(f.conn), &otilmv1alpha1.Connector{})
	return apierrors.IsNotFound(err)
}

// events returns the events so far, one per line.
func (f *removalFixture) events() string {
	close(f.recorder.Events)
	var lines []string
	for event := range f.recorder.Events {
		lines = append(lines, event)
	}
	return strings.Join(lines, "\n")
}

func TestRemovalSendsTheRecordedVersions(t *testing.T) {
	both := []otilmv1alpha1.RegistrationVersionStatus{
		{Version: otilmv1alpha1.ConnectorVersionV1, UUID: testUUIDv1},
		{Version: otilmv1alpha1.ConnectorVersionV2, UUID: testUUIDv2},
	}
	tests := map[string]struct {
		status *otilmv1alpha1.RegistrationStatus
		change func(*otilmv1alpha1.Connector)
		want   []string
	}{
		"one version, one refused before": {
			status: &otilmv1alpha1.RegistrationStatus{Versions: []otilmv1alpha1.RegistrationVersionStatus{
				both[0], {Version: otilmv1alpha1.ConnectorVersionV2, Status: otilmv1alpha1.RegistrationStatusFailed},
			}},
			want: []string{testUUIDv1},
		},
		"two versions, one no longer in the spec": {
			status: &otilmv1alpha1.RegistrationStatus{UUID: testUUIDv1, Versions: both},
			want:   []string{testUUIDv1, testUUIDv2},
		},
		"never registered": {},
		"not asked for": {
			status: &otilmv1alpha1.RegistrationStatus{Versions: both},
			change: func(c *otilmv1alpha1.Connector) { c.Spec.Registration.RemoveOnDelete = false },
		},
		"no registration in the spec": {
			status: &otilmv1alpha1.RegistrationStatus{Versions: both},
			change: func(c *otilmv1alpha1.Connector) { c.Spec.Registration = nil },
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := newRemovalFixture()
			f.conn.Status.Registration = tc.status
			if tc.change != nil {
				tc.change(f.conn)
			}
			assert.Zero(t, f.reconcile(t, time.Second))
			assert.Equal(t, tc.want, f.removed)
			assert.True(t, f.released())
			events := f.events()
			assert.Equal(t, len(tc.want), strings.Count(events, monitoring.ReasonRemoved))
			assert.NotContains(t, events, monitoring.ReasonRemovalFailed)
			var audience []string
			for _, uuid := range tc.want {
				audience = append(audience, f.platformOf(uuid))
			}
			assert.Equal(t, audience, f.audience)
		})
	}
}

func TestRemovalOutcomes(t *testing.T) {
	forbidden := apierrors.NewForbidden(corev1.Resource("serviceaccounts/token"), "operator-sa", errors.New("no role"))
	tests := map[string]struct {
		status     int
		body       string
		username   string
		tokenErr   error
		deletedAgo time.Duration
		wantRetry  bool
		wantEvent  string
	}{
		"unknown to the platform": {status: http.StatusNotFound},
		"in use": {
			status: http.StatusUnprocessableEntity, body: `["Dependent Credentials: a"]`,
			wantEvent: "it stays in the platform: removal failed with status 422: Dependent Credentials: a",
		},
		"no login":              {status: http.StatusUnauthorized, wantEvent: "status 401"},
		"no permission":         {status: http.StatusForbidden, wantEvent: "status 403"},
		"server error":          {status: http.StatusBadGateway, wantRetry: true, wantEvent: "tries again: removal failed with status 502"},
		"server error too long": {status: http.StatusBadGateway, deletedAgo: 3 * time.Minute, wantEvent: "it stays in the platform: removal failed with status 502"},
		"token refused":         {tokenErr: forbidden, wantEvent: "no role"},
		"apiserver busy":        {tokenErr: apierrors.NewTooManyRequests("busy", 1), wantRetry: true, wantEvent: "tries again"},
		"apiserver unreachable": {tokenErr: errors.New("connection refused"), wantRetry: true, wantEvent: "tries again"},
		"not a ServiceAccount":  {username: "kubernetes-admin", wantEvent: "does not run under a ServiceAccount"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := newRemovalFixture()
			f.answer = func(string) (int, string) { return tc.status, tc.body }
			f.tokenErr = tc.tokenErr
			if tc.username != "" {
				f.username = tc.username
			}
			result := f.reconcile(t, tc.deletedAgo)
			assert.Equal(t, !tc.wantRetry, f.released())
			assert.Equal(t, tc.wantRetry, result.RequeueAfter == removalRetryDelay)
			events := f.events()
			assert.NotContains(t, events, testToken)
			if tc.wantEvent == "" {
				assert.NotContains(t, events, monitoring.ReasonRemovalFailed)
				return
			}
			assert.Contains(t, events, monitoring.ReasonRemovalFailed)
			assert.Contains(t, events, testUUIDv2)
			assert.Contains(t, events, tc.wantEvent)
		})
	}
}

func TestRemovalOfOneVersionDoesNotStopTheOther(t *testing.T) {
	f := newRemovalFixture()
	f.conn.Status.Registration.Versions = append(f.conn.Status.Registration.Versions,
		otilmv1alpha1.RegistrationVersionStatus{Version: otilmv1alpha1.ConnectorVersionV1, UUID: testUUIDv1})
	f.answer = func(uuid string) (int, string) {
		if uuid == testUUIDv2 {
			return http.StatusUnprocessableEntity, ""
		}
		return http.StatusNoContent, ""
	}
	f.reconcile(t, 0)
	assert.Equal(t, []string{testUUIDv2, testUUIDv1}, f.removed)
	assert.True(t, f.released())
}

func TestRemovalNeedsTheRecordedPlatform(t *testing.T) {
	f := newRemovalFixture()
	f.conn.Status.Registration = &otilmv1alpha1.RegistrationStatus{UUID: testUUIDv2}
	f.reconcile(t, 0)
	assert.Empty(t, f.removed)
	assert.Empty(t, f.audience)
	assert.True(t, f.released())
	assert.Contains(t, f.events(), "does not record the platform")
}

func TestVersionsToRemoveReadsTheLiveConnector(t *testing.T) {
	cached := newRemovalFixture().conn
	for name, change := range map[string]func(*otilmv1alpha1.Connector){
		"replaced":       func(c *otilmv1alpha1.Connector) { c.UID = "new-uid" },
		"no longer asks": func(c *otilmv1alpha1.Connector) { c.Spec.Registration.RemoveOnDelete = false },
	} {
		t.Run(name, func(t *testing.T) {
			live := cached.DeepCopy()
			change(live)
			scheme := runtime.NewScheme()
			require.NoError(t, otilmv1alpha1.AddToScheme(scheme))
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(live).Build()
			versions, err := (&Reconciler{APIReader: c}).versionsToRemove(context.Background(), cached)
			require.NoError(t, err)
			assert.Empty(t, versions)
		})
	}
}
