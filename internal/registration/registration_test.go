/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package registration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
)

const (
	testConnectorName = "my-connector"
	testAPIVersion    = "v2"
	testConnectorURL  = "http://my-connector.default.svc.cluster.local:8080"
	testAuthTypeBasic = "basic"
)

func TestRegisterSuccess(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/v2/connector/register", r.URL.Path)

		var req Request
		err := json.NewDecoder(r.Body).Decode(&req)
		require.NoError(t, err)
		assert.Equal(t, testConnectorName, req.Name)
		assert.Equal(t, testAPIVersion, req.Version)
		assert.Equal(t, testConnectorURL, req.URL)
		assert.Equal(t, testAuthTypeBasic, req.AuthType)

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		require.NoError(t, json.NewEncoder(w).Encode(Response{
			UUID:   "abc-123",
			Name:   testConnectorName,
			Status: "waitingForApproval",
		}))
	}))
	defer server.Close()

	client := NewClient(server.URL)
	resp, err := Register(context.Background(), client, &Request{
		Name:     testConnectorName,
		Version:  testAPIVersion,
		URL:      testConnectorURL,
		AuthType: testAuthTypeBasic,
	})
	require.NoError(t, err)
	assert.Equal(t, "abc-123", resp.UUID)
	assert.Equal(t, testConnectorName, resp.Name)
	assert.Equal(t, "waitingForApproval", resp.Status)
}

func TestRegisterErrors(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		body       string
		retryable  bool
	}{
		{
			name:       "already exists returns non-retryable error",
			statusCode: http.StatusBadRequest,
			body:       `{"error":"connector already registered"}`,
			retryable:  false,
		},
		{
			name:       "server error returns retryable error",
			statusCode: http.StatusInternalServerError,
			body:       `{"error":"internal error"}`,
			retryable:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.statusCode)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()

			client := NewClient(server.URL)
			resp, err := Register(context.Background(), client, &Request{
				Name:    testConnectorName,
				Version: testAPIVersion,
			})
			require.Error(t, err)
			assert.Nil(t, resp)

			var pErr *Error
			require.ErrorAs(t, err, &pErr)
			assert.Equal(t, tt.statusCode, pErr.StatusCode)
			assert.Equal(t, tt.retryable, pErr.Retryable)
		})
	}
}

func TestRegisterWithoutUUID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, err := w.Write([]byte(`{"status":"connected"}`))
		assert.NoError(t, err)
	}))
	defer server.Close()

	resp, err := Register(context.Background(), NewClient(server.URL), &Request{Name: testConnectorName})
	assert.Nil(t, resp)
	var platformErr *Error
	require.ErrorAs(t, err, &platformErr)
	assert.True(t, platformErr.Retryable)
}

func TestBuildRequest(t *testing.T) {
	reg := &otilmv1alpha1.RegistrationSpec{
		Name:     testConnectorName,
		AuthType: otilmv1alpha1.AuthTypeBasic,
		AuthAttributes: []otilmv1alpha1.RegistrationAttribute{
			{
				Name:    "username",
				Content: apiextensionsv1.JSON{Raw: []byte(`"admin"`)},
			},
		},
		CustomAttributes: []otilmv1alpha1.RegistrationAttribute{
			{
				Name:    "region",
				Content: apiextensionsv1.JSON{Raw: []byte(`"eu-west-1"`)},
			},
		},
	}

	req := BuildRequest(testConnectorURL, reg, Targets(reg)[0])
	assert.Equal(t, testConnectorName, req.Name)
	assert.Equal(t, testAPIVersion, req.Version)
	assert.Equal(t, testConnectorURL, req.URL)
	assert.Equal(t, testAuthTypeBasic, req.AuthType)

	require.Len(t, req.AuthAttributes, 1)
	assert.Equal(t, "username", req.AuthAttributes[0].Name)
	assert.Equal(t, "admin", req.AuthAttributes[0].Content)

	require.Len(t, req.CustomAttributes, 1)
	assert.Equal(t, "region", req.CustomAttributes[0].Name)
	assert.Equal(t, "eu-west-1", req.CustomAttributes[0].Content)
}

func TestBuildRequestAuthNone(t *testing.T) {
	reg := &otilmv1alpha1.RegistrationSpec{
		Name:     "simple-connector",
		AuthType: otilmv1alpha1.AuthTypeNone,
	}

	req := BuildRequest("http://simple.default.svc.cluster.local:8080", reg, Targets(reg)[0])
	assert.Equal(t, "simple-connector", req.Name)
	assert.Equal(t, testAPIVersion, req.Version)
	assert.Equal(t, "http://simple.default.svc.cluster.local:8080", req.URL)
	assert.Equal(t, "none", req.AuthType)
	assert.Empty(t, req.AuthAttributes)
	assert.Empty(t, req.CustomAttributes)
}

func TestTargets(t *testing.T) {
	v1, v2 := otilmv1alpha1.ConnectorVersionV1, otilmv1alpha1.ConnectorVersionV2
	tests := []struct {
		name     string
		versions []otilmv1alpha1.RegistrationVersion
		want     []Target
	}{
		{"unset list is v2 under the registration name", nil, []Target{{v2, testConnectorName}}},
		{"v1 only", []otilmv1alpha1.RegistrationVersion{{Version: v1}}, []Target{{v1, testConnectorName}}},
		{
			"both keep the spec order and their own names",
			[]otilmv1alpha1.RegistrationVersion{{Version: v2}, {Version: v1, Name: "legacy"}},
			[]Target{{v2, testConnectorName}, {v1, "legacy"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := &otilmv1alpha1.RegistrationSpec{Name: testConnectorName, Versions: tt.versions}
			assert.Equal(t, tt.want, Targets(reg))
		})
	}
}

func TestBuildRequestTarget(t *testing.T) {
	reg := &otilmv1alpha1.RegistrationSpec{Name: testConnectorName, AuthType: otilmv1alpha1.AuthTypeNone}

	req := BuildRequest(testConnectorURL, reg, Target{Version: otilmv1alpha1.ConnectorVersionV1, Name: "legacy"})

	assert.Equal(t, "v1", req.Version)
	assert.Equal(t, "legacy", req.Name)
}
