/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package registration

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"unicode"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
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

// Attr is one attribute of a registration. The platform takes its content as a list of values.
// Version is unset for an authentication attribute: the platform defines those in the older version,
// which is its default and has no content type on the values.
type Attr struct {
	Name    string        `json:"name"`
	Version string        `json:"version,omitempty"`
	Content []AttrContent `json:"content"`
}

// AttrContent is one value of an attribute.
type AttrContent struct {
	ContentType otilmv1alpha1.AttributeContentType `json:"contentType,omitempty"`
	Data        json.RawMessage                    `json:"data"`
}

// Response represents the platform's response to a registration request.
type Response struct {
	UUID   string `json:"uuid"`
	Name   string `json:"name"`
	Status string `json:"status"`

	// PlatformURL is the base URL of the platform that issued the UUID. It is empty when a redirect
	// leaves that unclear.
	PlatformURL string `json:"-"`
}

const (
	registrationPath = "/v2/connector/register"

	// customAttributeVersion is the version in which the platform defines custom attributes.
	customAttributeVersion = "v3"

	// maxReasonLength bounds, in characters, the platform's reason in an error message.
	maxReasonLength = 512
)

// Register calls POST /v2/connector/register on the platform.
func Register(ctx context.Context, client *Client, req *Request) (*Response, error) {
	var resp Response
	if err := client.Post(ctx, registrationPath, req, &resp); err != nil {
		var platformErr *Error
		if errors.As(err, &platformErr) {
			platformErr.Message += reasonSuffix(platformErr.reason, req.AuthAttributes)
		}
		return nil, err
	}
	if resp.UUID == "" {
		return nil, &Error{StatusCode: http.StatusOK, Message: "the platform answered without a connector UUID", Retryable: true}
	}
	resp.PlatformURL = client.issuer(registrationPath)
	return &resp, nil
}

// reasonSuffix is reason on one line, cut to maxReasonLength. It is empty when reason is, or when
// reason repeats a value of the authentication attributes, which can be a credential.
func reasonSuffix(reason string, auth []Attr) string {
	text, unescaped := oneLine(reason), oneLine(jsonUnescaped(reason))
	if text == "" {
		return ""
	}
	for _, attr := range auth {
		for _, content := range attr.Content {
			var value any
			decoder := json.NewDecoder(bytes.NewReader(content.Data))
			decoder.UseNumber()
			if decoder.Decode(&value) != nil || repeatsValue(text, value) || repeatsValue(unescaped, value) {
				return ""
			}
		}
	}
	if runes := []rune(text); len(runes) > maxReasonLength {
		text = string(runes[:maxReasonLength]) + "…"
	}
	return ": " + text
}

// oneLine replaces each run of white space and unprintable characters with one space.
func oneLine(text string) string {
	return strings.Join(strings.FieldsFunc(text, func(r rune) bool {
		return unicode.IsSpace(r) || !unicode.IsPrint(r)
	}), " ")
}

// repeatsValue reports that text, which is on one line, contains a string or a number of value at any
// depth.
func repeatsValue(text string, value any) bool {
	repeats := func(nested any) bool { return repeatsValue(text, nested) }
	switch v := value.(type) {
	case map[string]any:
		return slices.ContainsFunc(slices.Collect(maps.Values(v)), repeats)
	case []any:
		return slices.ContainsFunc(v, repeats)
	case json.Number:
		return strings.Contains(text, v.String())
	case string:
		plain := oneLine(v)
		return plain != "" && strings.Contains(text, plain)
	default:
		return false
	}
}

// jsonEscapes matches escapes of a JSON string. Adjacent \u escapes stay together, as two can form one
// character.
var jsonEscapes = regexp.MustCompile(`(?:\\u[0-9a-fA-F]{4})+|\\["\\/bfnrt]`)

// jsonUnescaped is text with its JSON escapes decoded.
func jsonUnescaped(text string) string {
	return jsonEscapes.ReplaceAllStringFunc(text, func(escapes string) string {
		var decoded string
		_ = json.Unmarshal([]byte(`"`+escapes+`"`), &decoded) // the pattern matches only valid escapes
		return decoded
	})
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
		AuthAttributes:   convertAuthAttributes(reg.AuthAttributes),
		CustomAttributes: convertCustomAttributes(reg.CustomAttributes),
	}
}

// convertAttributes converts the attributes of the spec to those of the request. A JSON list gives one
// value per element, anything else a single value.
func convertAttributes(attrs []otilmv1alpha1.RegistrationAttribute) []Attr {
	if len(attrs) == 0 {
		return nil
	}
	result := make([]Attr, 0, len(attrs))
	for _, a := range attrs {
		var values []json.RawMessage
		if json.Unmarshal(a.Content.Raw, &values) != nil || values == nil {
			values = []json.RawMessage{a.Content.Raw}
		}
		content := make([]AttrContent, 0, len(values))
		for _, value := range values {
			content = append(content, AttrContent{Data: value})
		}
		result = append(result, Attr{Name: a.Name, Content: content})
	}
	return result
}

// convertAuthAttributes is convertAttributes for authentication attributes. Content already written as
// the platform's list of values is kept.
func convertAuthAttributes(attrs []otilmv1alpha1.RegistrationAttribute) []Attr {
	result := convertAttributes(attrs)
	for i, a := range attrs {
		var values []map[string]json.RawMessage
		if json.Unmarshal(a.Content.Raw, &values) != nil {
			continue
		}
		if slices.ContainsFunc(values, func(v map[string]json.RawMessage) bool { return v["data"] == nil }) {
			continue
		}
		for j, value := range values {
			result[i].Content[j].Data = value["data"]
		}
	}
	return result
}

// convertCustomAttributes is convertAttributes for custom attributes, whose values carry a content type.
func convertCustomAttributes(attrs []otilmv1alpha1.RegistrationAttribute) []Attr {
	result := convertAttributes(attrs)
	for i, a := range attrs {
		result[i].Version = customAttributeVersion
		for j := range result[i].Content {
			content := &result[i].Content[j]
			content.ContentType = cmp.Or(a.ContentType, contentTypeOf(content.Data))
		}
	}
	return result
}

// contentTypeOf is the content type that follows from a JSON value.
func contentTypeOf(value json.RawMessage) otilmv1alpha1.AttributeContentType {
	decoder := json.NewDecoder(bytes.NewReader(value))
	decoder.UseNumber()
	token, _ := decoder.Token()
	switch t := token.(type) {
	case json.Delim:
		return otilmv1alpha1.AttributeContentTypeObject
	case bool:
		return otilmv1alpha1.AttributeContentTypeBoolean
	case json.Number:
		if strings.ContainsAny(t.String(), ".eE") {
			return otilmv1alpha1.AttributeContentTypeFloat
		}
		return otilmv1alpha1.AttributeContentTypeInteger
	default:
		return otilmv1alpha1.AttributeContentTypeString
	}
}
