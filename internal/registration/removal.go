/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package registration

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"time"
)

const (
	removalPath = "/v2/connectors/"

	// removalTimeout is short because a removal holds a reconcile worker and is repeated soon.
	removalTimeout = 10 * time.Second
)

// ErrNotFound reports that the platform has no connector with the UUID.
var ErrNotFound = errors.New("the platform has no such connector")

// uuidPattern keeps any other text out of the request path, where it could name another resource.
var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

// Remove deletes the connector with the given UUID from the platform at platformURL, authenticated
// with token. It returns ErrNotFound for an unknown UUID and a *Error for any other failure.
//
// SECURITY: the token goes to platformURL alone, so a redirect is a failure and not followed.
func Remove(ctx context.Context, platformURL, uuid, token string) error {
	if !uuidPattern.MatchString(uuid) {
		return &Error{Message: "the recorded UUID is not valid"}
	}
	base, err := url.Parse(platformURL)
	if err != nil {
		return &Error{Message: invalidURL}
	}
	target := base.JoinPath(removalPath, uuid).String() //nolint:gosec // G125: uuidPattern admits no path separator
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, target, nil)
	if err != nil {
		return &Error{Message: invalidURL}
	}
	req.Header.Set("Authorization", "Bearer "+token)

	client := &http.Client{
		Timeout:       removalTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return transportError()
	}
	defer func() { _ = resp.Body.Close() }()

	switch {
	case resp.StatusCode == http.StatusNotFound:
		return ErrNotFound
	case resp.StatusCode >= http.StatusMultipleChoices:
		platformErr := responseError(resp, "removal")
		platformErr.Message += reasonSuffix(platformErr.reason, withheld(token, base.Hostname()))
		return platformErr
	default:
		return nil
	}
}

// withheld makes reasonSuffix drop an answer that repeats one of values.
func withheld(values ...string) []Attr {
	data, _ := json.Marshal(values) // strings always encode
	return []Attr{{Content: []AttrContent{{Data: data}}}}
}
