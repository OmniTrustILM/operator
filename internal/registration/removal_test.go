/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package registration

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testRemovalUUID  = "908e3a12-9097-4bd6-a20b-e95ad2270a0d"
	testRemovalToken = "header.payload.signature"
)

func TestRemoveSendsTheTokenToTheConnector(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodDelete, r.Method)
		assert.Equal(t, "/ilm/api/v2/connectors/"+testRemovalUUID, r.URL.Path)
		assert.Equal(t, "Bearer "+testRemovalToken, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	require.NoError(t, Remove(context.Background(), server.URL+"/ilm/api/", testRemovalUUID, testRemovalToken))
}

func TestRemoveRefusals(t *testing.T) {
	tests := map[string]struct {
		status    int
		body      string
		message   string
		retryable bool
	}{
		"in use": {
			status: http.StatusUnprocessableEntity, body: `["Dependent Compliance Profiles: probe","Dependent Credentials: a"]`,
			message: "removal failed with status 422: Dependent Compliance Profiles: probe; Dependent Credentials: a",
		},
		"no login":      {status: http.StatusUnauthorized, message: "removal failed with status 401"},
		"no permission": {status: http.StatusForbidden, body: `{"message":"Access Denied"}`, message: "removal failed with status 403: Access Denied"},
		"token repeated": {
			status: http.StatusBadRequest, body: `{"message":"bad token ` + testRemovalToken + `"}`,
			message: "removal failed with status 400",
		},
		"platform URL repeated": {
			status: http.StatusUnauthorized, body: `{"message":"audience http://127.0.0.1/api is not accepted"}`,
			message: "removal failed with status 401",
		},
		"server error": {status: http.StatusBadGateway, message: "removal failed with status 502", retryable: true},
		"rate limit":   {status: http.StatusTooManyRequests, message: "removal failed with status 429", retryable: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			var platformErr *Error
			require.ErrorAs(t, Remove(context.Background(), server.URL, testRemovalUUID, testRemovalToken), &platformErr)
			assert.Equal(t, tc.message, platformErr.Message)
			assert.Equal(t, tc.retryable, platformErr.Retryable)
		})
	}
}

func TestRemoveUnknownConnector(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	require.ErrorIs(t, Remove(context.Background(), server.URL, testRemovalUUID, testRemovalToken), ErrNotFound)
}

func TestRemoveDoesNotFollowARedirect(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	var platformErr *Error
	require.ErrorAs(t, Remove(context.Background(), server.URL, testRemovalUUID, testRemovalToken), &platformErr)
	assert.Equal(t, http.StatusTemporaryRedirect, platformErr.StatusCode)
	assert.False(t, platformErr.Retryable)
	assert.Equal(t, 1, requests)
}

func TestRemoveUnreachablePlatform(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()
	err := Remove(context.Background(), server.URL, testRemovalUUID, testRemovalToken)
	var platformErr *Error
	require.ErrorAs(t, err, &platformErr)
	assert.True(t, platformErr.Retryable)
	assert.NotContains(t, err.Error(), server.URL)
}

func TestRemoveSendsNothingForInvalidInput(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests++ }))
	defer server.Close()
	for name, input := range map[string]struct{ url, uuid string }{
		"another path":  {server.URL, "../../v1/users/" + testRemovalUUID},
		"empty UUID":    {server.URL, ""},
		"unparsable":    {"http://bad host", testRemovalUUID},
		"no valid host": {"http://%zz", testRemovalUUID},
	} {
		t.Run(name, func(t *testing.T) {
			var platformErr *Error
			require.True(t, errors.As(Remove(context.Background(), input.url, input.uuid, testRemovalToken), &platformErr))
			assert.False(t, platformErr.Retryable)
			assert.NotContains(t, platformErr.Message, input.url)
		})
	}
	assert.Zero(t, requests)
}
