/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package registration

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Request represents a connector registration request to the platform.
type Request struct {
	Name             string `json:"name"`
	Version          string `json:"version"`
	URL              string `json:"url"`
	AuthType         string `json:"authType"`
	AuthAttributes   []Attr `json:"authAttributes"`
	CustomAttributes []Attr `json:"customAttributes"`
}

// Attr represents a name/content attribute pair for registration.
type Attr struct {
	Name    string `json:"name"`
	Content any    `json:"content"`
}

// Response represents the platform's response to a registration request.
type Response struct {
	UUID   string `json:"uuid"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

const registrationPath = "/v2/connector/register"

// Register calls POST /v2/connector/register on the platform.
func Register(ctx context.Context, client *Client, req *Request) (*Response, error) {
	var resp Response
	if err := client.Post(ctx, registrationPath, req, &resp); err != nil {
		return nil, err
	}
	if resp.UUID == "" {
		return nil, &Error{StatusCode: http.StatusOK, Message: "the platform answered without a connector UUID", Retryable: true}
	}
	return &resp, nil
}

// Target is one connector interface version to register and the name it registers under.
type Target struct {
	Version otilmv1alpha1.ConnectorVersion
	Name    string
}

// Targets lists the versions reg asks for, in its order. An empty list means v2.
func Targets(reg *otilmv1alpha1.RegistrationSpec) []Target {
	versions := reg.Versions
	if len(versions) == 0 {
		versions = []otilmv1alpha1.RegistrationVersion{{Version: otilmv1alpha1.ConnectorVersionV2}}
	}
	targets := make([]Target, 0, len(versions))
	for _, v := range versions {
		targets = append(targets, Target{Version: v.Version, Name: cmp.Or(v.Name, reg.Name)})
	}
	return targets
}

// BuildRequest creates the Request that registers target at serviceEndpoint.
func BuildRequest(serviceEndpoint string, reg *otilmv1alpha1.RegistrationSpec, target Target) *Request {
	return &Request{
		Name:             target.Name,
		Version:          string(target.Version),
		URL:              serviceEndpoint,
		AuthType:         string(reg.AuthType),
		AuthAttributes:   convertAttributes(reg.AuthAttributes),
		CustomAttributes: convertAttributes(reg.CustomAttributes),
	}
}

// convertAttributes converts CRD RegistrationAttribute slices to registration Attr slices.
func convertAttributes(attrs []otilmv1alpha1.RegistrationAttribute) []Attr {
	if len(attrs) == 0 {
		return nil
	}
	result := make([]Attr, 0, len(attrs))
	for _, a := range attrs {
		var content any
		// Unmarshal the raw JSON to get a native Go value
		if a.Content.Raw != nil {
			if err := json.Unmarshal(a.Content.Raw, &content); err != nil {
				log.Log.Info("failed to unmarshal registration attribute content, using raw value",
					"name", a.Name, "error", err)
				content = string(a.Content.Raw)
			}
		}
		result = append(result, Attr{
			Name:    a.Name,
			Content: content,
		})
	}
	return result
}
