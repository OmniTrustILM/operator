/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

// Package registration provides an HTTP client for the ILM Core platform registration API.
package registration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	defaultTimeout = 30 * time.Second

	// maxErrorBody bounds, in bytes, how much of an error answer is read, and how much of the rest is drained.
	maxErrorBody = 64 << 10

	invalidURL = "creating request: invalid platform URL"
)

// Client is an HTTP client for the ILM Core platform API.
type Client struct {
	baseURL    string
	httpClient *http.Client

	// answered is the request the last answer belongs to, the final one after redirects.
	answered *http.Request
}

// Error represents an error returned by the platform API.
type Error struct {
	StatusCode int
	Message    string
	Retryable  bool

	// reason is the text the platform gave, unfiltered. It can repeat request material.
	reason string
}

// Error implements the error interface.
func (e *Error) Error() string {
	retryable := ""
	if e.Retryable {
		retryable = " (retryable)"
	}
	return fmt.Sprintf("platform error %d: %s%s", e.StatusCode, e.Message, retryable)
}

// NewClient creates a new platform API client with default settings.
func NewClient(baseURL string) *Client {
	return &Client{
		baseURL: baseURL,
		httpClient: &http.Client{
			Timeout: defaultTimeout,
		},
	}
}

// requestURL composes the absolute request URL for a path relative to the client's base URL.
//
// spec.registration.platformUrl is the platform's BASE API URL — it already carries the /api
// prefix (see RegistrationSpec.PlatformURL) — so this deliberately does NOT inject, rewrite or
// de-duplicate any path segment. It only JOINS. url.URL.JoinPath keeps the base's own path
// exactly once and cleans the result, so a trailing slash on the base can no longer produce the
// "//v2/..." that Core does not route.
//
// A base URL that does not PARSE falls back to concatenation, so an invalid platformUrl still
// fails inside http.NewRequestWithContext with the same "creating request" error it has always
// produced (TestPostInvalidURL) rather than a new, differently-worded one.
//
// SECURITY: the URL is never placed in an error, condition or log line — Core's host/port must
// not leak out of this package (the same reason Post's transport error is a fixed phrase).
func (c *Client) requestURL(path string) string {
	u, err := url.Parse(c.baseURL)
	if err != nil {
		return c.baseURL + path
	}
	return u.JoinPath(path).String() //nolint:gosec // G125: path is a constant API path, not user input
}

// Post sends a JSON POST request to the given path. The body is JSON-encoded
// and the result (if non-nil) is decoded from the response body.
// Returns a *Error for HTTP errors. 5xx and network errors are retryable; 4xx are not.
func (c *Client) Post(ctx context.Context, path string, body any, result any) error {
	jsonBody, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("marshalling request body: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.requestURL(path), bytes.NewReader(jsonBody))
	if err != nil {
		// The cause quotes the URL, so it is not wrapped.
		return errors.New(invalidURL)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return transportError()
	}
	defer func() { _ = resp.Body.Close() }()
	c.answered = resp.Request

	if resp.StatusCode >= 400 {
		return responseError(resp, "registration")
	}

	// Success path: the body is the operator's own expected response shape (not error
	// material), so reading it to decode the result is safe.
	if result != nil {
		respBody, err := io.ReadAll(resp.Body)
		if err != nil {
			return &Error{
				StatusCode: resp.StatusCode,
				Message:    "reading response body",
				Retryable:  true,
			}
		}
		if len(respBody) > 0 {
			if err := json.Unmarshal(respBody, result); err != nil {
				return &Error{
					StatusCode: resp.StatusCode,
					Message:    "decoding response body",
					Retryable:  true,
				}
			}
		}
	}

	return nil
}

// issuer returns the base URL of the platform that answered the last Post to path: the client's own,
// or the one a redirect led to. It is empty when the redirect did not keep the method and the path,
// because the answer then is not one to a POST to path.
func (c *Client) issuer(path string) string {
	if c.answered.Response == nil {
		return c.baseURL
	}
	base, found := strings.CutSuffix(c.answered.URL.Path, path)
	if !found || c.answered.Method != http.MethodPost {
		return ""
	}
	return (&url.URL{Scheme: c.answered.URL.Scheme, Host: c.answered.URL.Host, Path: base}).String()
}

// transportError is retryable. It leaves the cause out, which may include the request URL and thus
// Core's host.
func transportError() *Error {
	return &Error{
		StatusCode: 0,
		Message:    "transport error contacting platform",
		Retryable:  true,
	}
}

// responseError describes an answer that refuses action.
//
// SECURITY: the body may echo request material, so it goes only into reason, which stays out of
// Error(). An unreadable body leaves reason empty. A limited rest is drained so the connection can be
// reused.
func responseError(resp *http.Response, action string) *Error {
	errorBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBody))
	return &Error{
		StatusCode: resp.StatusCode,
		Message:    fmt.Sprintf("%s failed with status %d", action, resp.StatusCode),
		Retryable:  retryableStatus(resp.StatusCode),
		reason:     errorReason(errorBody),
	}
}

// retryableStatus marks an answer a later attempt can change: a server error, a timeout or a rate limit.
func retryableStatus(code int) bool {
	return code >= http.StatusInternalServerError || code == http.StatusRequestTimeout || code == http.StatusTooManyRequests
}

// errorReason extracts the text of an error answer: an object with a message, or a list of messages.
// Any other body gives none.
func errorReason(body []byte) string {
	var object struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &object) == nil {
		return object.Message
	}
	var messages []string
	if json.Unmarshal(body, &messages) != nil {
		return ""
	}
	return strings.Join(messages, "; ")
}
