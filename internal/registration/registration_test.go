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
	"strings"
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
	assert.Equal(t, server.URL, resp.PlatformURL)
}

func TestRegisterRecordsWhereARedirectLed(t *testing.T) {
	platform := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"uuid":"abc-123"}`))
	}))
	defer platform.Close()
	for name, tc := range map[string]struct {
		status int
		target string
		want   string
	}{
		"same request":   {http.StatusPermanentRedirect, "/ilm/api/v2/connector/register", platform.URL + "/ilm/api"},
		"another path":   {http.StatusTemporaryRedirect, "/ilm/api/v2/connectors/abc-123", ""},
		"another method": {http.StatusFound, "/ilm/api/v2/connector/register", ""},
	} {
		t.Run(name, func(t *testing.T) {
			front := httptest.NewServer(http.RedirectHandler(platform.URL+tc.target, tc.status))
			defer front.Close()
			resp, err := Register(context.Background(), NewClient(front.URL), &Request{})
			require.NoError(t, err)
			assert.Equal(t, "abc-123", resp.UUID)
			assert.Equal(t, tc.want, resp.PlatformURL)
		})
	}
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

func TestRegisterRefusalReason(t *testing.T) {
	const plain = "registration failed with status 422"
	attributes := func(value string) []Attr {
		return convertAttributes([]otilmv1alpha1.RegistrationAttribute{
			{Name: "password", Content: apiextensionsv1.JSON{Raw: []byte(value)}},
		})
	}
	tests := []struct {
		name string
		body string
		auth []Attr
		want string
	}{
		{name: "message object", body: `{"message":"Name already exists."}`, want: plain + ": Name already exists."},
		{name: "list of messages", body: `["first","second"]`, want: plain + ": first; second"},
		{name: "white space and control characters", body: `{"message":" a\n\tb\u0000\u001b[31m c "}`, want: plain + ": a b [31m c"},
		{name: "long reason", body: `{"message":"` + strings.Repeat("é", maxReasonLength+1) + `"}`, want: plain + ": " + strings.Repeat("é", maxReasonLength) + "…"},
		{name: "empty body", body: "", want: plain},
		{name: "empty message", body: `{"message":" "}`, want: plain},
		{name: "empty list", body: `[]`, want: plain},
		{name: "other JSON", body: `{"error":"detail"}`, want: plain},
		{name: "message of another type", body: `{"message":{"a":1}}`, want: plain},
		{name: "not JSON", body: "<html>proxy</html>", want: plain},
		{name: "body over the size limit", body: `{"message":"` + strings.Repeat("a", maxErrorBody) + `"}`, want: plain},
		{name: "authentication value in the reason", body: `{"message":"wrong value s3cret"}`, auth: attributes(`"s3cret"`), want: plain},
		{name: "nested authentication value", body: `["wrong value s3cret"]`, auth: attributes(`[{"secret":"s3cret"}]`), want: plain},
		{name: "numeric authentication value", body: `["wrong value 123456"]`, auth: attributes(`123456`), want: plain},
		{name: "authentication value past the length limit", body: `{"message":"` + strings.Repeat("a", maxReasonLength-2) + `s3cret"}`, auth: attributes(`"s3cret"`), want: plain},
		{name: "authentication value with a line break", body: `{"message":"wrong value a\nb"}`, auth: attributes(`"a\nb"`), want: plain},
		{name: "authentication value split by a line break", body: `["wrong value alpha\nbeta"]`, auth: attributes(`"alpha beta"`), want: plain},
		{name: "escaped authentication value", body: `["wrong value abc\\\"def"]`, auth: attributes(`"abc\"def"`), want: plain},
		{name: "escaped line break in an authentication value", body: `["wrong value a<\\nb"]`, auth: attributes(`"a<\nb"`), want: plain},
		{name: "authentication value with HTML escapes", body: `["wrong value p\\u003css\\u0026word"]`, auth: attributes(`"p<ss&word"`), want: plain},
		{name: "authentication value with Unicode escapes", body: `["wrong value p\\u00e4ss\\ud83d\\ude00"]`, auth: attributes(`"päss😀"`), want: plain},
		{name: "authentication value with a backslash", body: `["wrong value a\\nb"]`, auth: attributes(`"a\\nb"`), want: plain},
		{name: "escapes in the reason", body: `["No \\\"name\\\""]`, auth: attributes(`"s3cret"`), want: plain + `: No \"name\"`},
		{name: "key of an authentication object", body: `["Missing secret field"]`, auth: attributes(`{"secret":"s3cret"}`), want: plain + ": Missing secret field"},
		{name: "empty authentication value", body: `["No password"]`, auth: attributes(`" "`), want: plain + ": No password"},
		{name: "unrelated authentication value", body: `{"message":"Name already exists."}`, auth: attributes(`"s3cret"`), want: plain + ": Name already exists."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()

			_, err := Register(context.Background(), NewClient(server.URL), &Request{Name: testConnectorName, AuthAttributes: tt.auth})

			var platformErr *Error
			require.ErrorAs(t, err, &platformErr)
			assert.Equal(t, tt.want, platformErr.Message)
			assert.Equal(t, http.StatusUnprocessableEntity, platformErr.StatusCode)
			assert.False(t, platformErr.Retryable)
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
	assert.Equal(t, []AttrContent{{Data: json.RawMessage(`"admin"`)}}, req.AuthAttributes[0].Content)

	require.Len(t, req.CustomAttributes, 1)
	assert.Equal(t, "region", req.CustomAttributes[0].Name)
	assert.Equal(t, "v3", req.CustomAttributes[0].Version)
	assert.Equal(t, []AttrContent{{ContentType: "string", Data: json.RawMessage(`"eu-west-1"`)}}, req.CustomAttributes[0].Content)
}

func TestConvertAttributes(t *testing.T) {
	tests := []struct{ name, content, want string }{
		{"string", `"a"`, `[{"data":"a"}]`},
		{"number", `9007199254740993`, `[{"data":9007199254740993}]`},
		{"boolean", `true`, `[{"data":true}]`},
		{"object", `{"secret":"a"}`, `[{"data":{"secret":"a"}}]`},
		{"list", `["a","b"]`, `[{"data":"a"},{"data":"b"}]`},
		{"empty list", `[]`, `[]`},
		{"null", `null`, `[{"data":null}]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			attrs := convertAttributes([]otilmv1alpha1.RegistrationAttribute{
				{Name: "a", Content: apiextensionsv1.JSON{Raw: []byte(tt.content)}},
			})
			got, err := json.Marshal(attrs)
			require.NoError(t, err)
			assert.Equal(t, `[{"name":"a","content":`+tt.want+`}]`, string(got))
		})
	}
}

func TestConvertAuthAttributes(t *testing.T) {
	tests := []struct{ name, content, want string }{
		{"plain value", `"a"`, `[{"data":"a"}]`},
		{"platform form", `[{"data":"a"}]`, `[{"data":"a"}]`},
		{"platform form of an object", `[{"data":{"secret":"a"}}]`, `[{"data":{"secret":"a"}}]`},
		{"list of other objects", `[{"secret":"a"}]`, `[{"data":{"secret":"a"}}]`},
		{"mixed list", `[{"data":"a"},"b"]`, `[{"data":{"data":"a"}},{"data":"b"}]`},
		{"empty list", `[]`, `[]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			attrs := convertAuthAttributes([]otilmv1alpha1.RegistrationAttribute{
				{Name: "a", Content: apiextensionsv1.JSON{Raw: []byte(tt.content)}},
			})
			got, err := json.Marshal(attrs)
			require.NoError(t, err)
			assert.Equal(t, `[{"name":"a","content":`+tt.want+`}]`, string(got))
		})
	}
}

func TestConvertCustomAttributes(t *testing.T) {
	tests := []struct {
		name, content string
		contentType   otilmv1alpha1.AttributeContentType
		want          string
	}{
		{"string", `"a"`, "", `[{"contentType":"string","data":"a"}]`},
		{"integer", `-3`, "", `[{"contentType":"integer","data":-3}]`},
		{"float", `1.5`, "", `[{"contentType":"float","data":1.5}]`},
		{"exponent", `1e3`, "", `[{"contentType":"float","data":1e3}]`},
		{"boolean", `false`, "", `[{"contentType":"boolean","data":false}]`},
		{"object", `{"a":1}`, "", `[{"contentType":"object","data":{"a":1}}]`},
		{"null", `null`, "", `[{"contentType":"string","data":null}]`},
		{"list", `["a","b"]`, "", `[{"contentType":"string","data":"a"},{"contentType":"string","data":"b"}]`},
		{"set content type", `"2027-03-01"`, "date", `[{"contentType":"date","data":"2027-03-01"}]`},
		{"set content type of a list", `[1,2.5]`, "float", `[{"contentType":"float","data":1},{"contentType":"float","data":2.5}]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			attrs := convertCustomAttributes([]otilmv1alpha1.RegistrationAttribute{
				{Name: "a", Content: apiextensionsv1.JSON{Raw: []byte(tt.content)}, ContentType: tt.contentType},
			})
			got, err := json.Marshal(attrs)
			require.NoError(t, err)
			assert.Equal(t, `[{"name":"a","version":"v3","content":`+tt.want+`}]`, string(got))
		})
	}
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
