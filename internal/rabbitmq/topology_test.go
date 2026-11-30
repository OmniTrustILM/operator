/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package rabbitmq

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testQueue = "core"

// seenRequest is one request a topology test server received.
type seenRequest struct {
	line string
	body map[string]any
}

// topologyServer answers with the given status and body and records every request with its JSON
// body.
func topologyServer(t *testing.T, status int, body string) (*Client, func() []seenRequest) {
	t.Helper()
	var (
		mu   sync.Mutex
		seen []seenRequest
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		_ = json.Unmarshal(raw, &decoded)
		mu.Lock()
		seen = append(seen, seenRequest{line: r.Method + " " + r.RequestURI, body: decoded})
		mu.Unlock()
		w.Header().Set(contentTypeHeader, contentTypeJSON)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return NewClient(srv.URL, testUser, testPassword), func() []seenRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]seenRequest(nil), seen...)
	}
}

// topologyCalls runs every topology write against an admin, for the shared error-path tables.
func topologyCalls(vhost string) []brokerCall {
	return []brokerCall{
		{name: "QueueBindings", call: func(ctx context.Context, a BrokerAdmin) error {
			_, err := a.QueueBindings(ctx, vhost, testQueue)
			return err
		}},
		{name: "CreateBinding", call: func(ctx context.Context, a BrokerAdmin) error {
			return a.CreateBinding(ctx, vhost, Binding{Source: testExchange, Destination: testQueue, RoutingKey: "k"})
		}},
		{name: "DeleteBinding", call: func(ctx context.Context, a BrokerAdmin) error {
			return a.DeleteBinding(ctx, vhost, Binding{Source: testExchange, Destination: testQueue, PropertiesKey: "k"})
		}},
		{name: "DeclareQueue", call: func(ctx context.Context, a BrokerAdmin) error {
			return a.DeclareQueue(ctx, vhost, testQueue, nil)
		}},
		{name: "DeleteQueue", call: func(ctx context.Context, a BrokerAdmin) error {
			return a.DeleteQueue(ctx, vhost, testQueue, true)
		}},
	}
}

// TestTopologyWritesFailClosedWithoutLeaking: every write surfaces a broker failure as an error
// that names neither the vhost nor the credentials.
func TestTopologyWritesFailClosedWithoutLeaking(t *testing.T) {
	client, _ := topologyServer(t, http.StatusInternalServerError, `{"reason":"`+sensitiveVhost+`"}`)
	for _, c := range topologyCalls(sensitiveVhost) {
		t.Run(c.name, func(t *testing.T) {
			err := c.call(context.Background(), client)
			require.Error(t, err)
			for _, secret := range []string{sensitiveVhost, testUser, testPassword} {
				assert.NotContains(t, err.Error(), secret)
			}
		})
	}
}

// TestTopologyDeletesTolerateAbsence: deleting something already gone is success.
func TestTopologyDeletesTolerateAbsence(t *testing.T) {
	client, _ := topologyServer(t, http.StatusNotFound, `{}`)
	ctx := context.Background()
	assert.NoError(t, client.DeleteQueue(ctx, defaultVhost, testQueue, false))
	assert.NoError(t, client.DeleteBinding(ctx, defaultVhost, Binding{Source: "ilm-proxy", Destination: testQueue, PropertiesKey: "k"}))
}

// TestTopologyWriteRequests pins each write's method, path (the "/" vhost as %2F) and body.
func TestTopologyWriteRequests(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name     string
		call     func(*Client) error
		wantLine string
		wantBody map[string]any
	}{
		{"CreateBinding", func(c *Client) error {
			return c.CreateBinding(ctx, defaultVhost, Binding{Source: "ilm-proxy", Destination: testQueue, RoutingKey: "proxymessage.p1"})
		}, "POST /api/bindings/%2F/e/ilm-proxy/q/core", map[string]any{"routing_key": "proxymessage.p1", "arguments": map[string]any{}}},
		{"DeleteBinding", func(c *Client) error {
			return c.DeleteBinding(ctx, defaultVhost, Binding{Source: "ilm-proxy", Destination: testQueue, PropertiesKey: "proxymessage.p1"})
		}, "DELETE /api/bindings/%2F/e/ilm-proxy/q/core/proxymessage.p1", nil},
		{"DeclareQueue", func(c *Client) error {
			return c.DeclareQueue(ctx, defaultVhost, "p1", map[string]any{"x-queue-type": "quorum"})
		}, "PUT /api/queues/%2F/p1", map[string]any{"durable": true, "auto_delete": false,
			"arguments": map[string]any{"x-queue-type": "quorum"}}},
		{"DeleteQueue if empty", func(c *Client) error {
			return c.DeleteQueue(ctx, defaultVhost, "hold", true)
		}, "DELETE /api/queues/%2F/hold?if-empty=true", nil},
		{"DeleteQueue", func(c *Client) error {
			return c.DeleteQueue(ctx, defaultVhost, "core-0", false)
		}, "DELETE /api/queues/%2F/core-0", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			client, seen := topologyServer(t, http.StatusOK, `[]`)
			require.NoError(t, c.call(client))
			require.Len(t, seen(), 1)
			assert.Equal(t, c.wantLine, seen()[0].line)
			assert.Equal(t, c.wantBody, seen()[0].body)
		})
	}
}

// TestQueueBindingsDecodes reads a queue's bindings, the default exchange's included.
func TestQueueBindingsDecodes(t *testing.T) {
	client, seen := topologyServer(t, http.StatusOK, `[
		{"source":"","destination":"core","destination_type":"queue","routing_key":"core","arguments":{}},
		{"source":"ilm-proxy","destination":"core","destination_type":"queue","routing_key":"proxymessage.p1","arguments":{"x":"y"},"properties_key":"pk"}]`)
	got, err := client.QueueBindings(context.Background(), defaultVhost, testQueue)
	require.NoError(t, err)
	assert.Equal(t, "GET /api/queues/%2F/core/bindings", seen()[0].line)
	assert.Equal(t, []Binding{
		{Source: "", Destination: "core", RoutingKey: "core", Arguments: map[string]any{}},
		{Source: "ilm-proxy", Destination: "core", RoutingKey: "proxymessage.p1", Arguments: map[string]any{"x": "y"}, PropertiesKey: "pk"},
	}, got)

	broken, _ := topologyServer(t, http.StatusOK, `[{"source":"x","destination":"","destination_type":"queue"}]`)
	_, err = broken.QueueBindings(context.Background(), defaultVhost, testQueue)
	assert.Error(t, err, "an incomplete binding fails closed")
}

// TestQueuesReportsType: the listing carries each queue's type.
func TestQueuesReportsType(t *testing.T) {
	client, _ := topologyServer(t, http.StatusOK,
		`[{"name":"core","type":"quorum","messages_ready":0,"messages_unacknowledged":0,"consumers":2,"arguments":{"x-expires":5}}]`)
	got, err := client.Queues(context.Background(), defaultVhost)
	require.NoError(t, err)
	assert.Equal(t, []QueueState{{Name: "core", Type: "quorum", Consumers: 2, Arguments: map[string]any{"x-expires": float64(5)}}}, got)
}
