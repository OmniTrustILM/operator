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
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testQueue    = "core"
	routedBody   = `{"routed":true}`
	unroutedBody = `{"routed":false}`
	messageBody  = `[{"exchange":"ilm-proxy","routing_key":"proxymessage.p1","properties":{"headers":{"a":"b"}},` +
		`"payload":"aGVsbG8=","payload_encoding":"base64"}]`
)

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
		{name: "DeclareExchange", call: func(ctx context.Context, a BrokerAdmin) error {
			return a.DeclareExchange(ctx, vhost, testExchange, "fanout")
		}},
		{name: "DeclareQueue", call: func(ctx context.Context, a BrokerAdmin) error {
			return a.DeclareQueue(ctx, vhost, testQueue, nil)
		}},
		{name: "PutPolicy", call: func(ctx context.Context, a BrokerAdmin) error {
			return a.PutPolicy(ctx, vhost, "p", Policy{Pattern: "^x$", ApplyTo: "exchanges"})
		}},
		{name: "PeekMessage", call: func(ctx context.Context, a BrokerAdmin) error {
			_, err := a.PeekMessage(ctx, vhost, testQueue)
			return err
		}},
		{name: "DropMessage", call: func(ctx context.Context, a BrokerAdmin) error {
			return a.DropMessage(ctx, vhost, testQueue)
		}},
		{name: "Publish", call: func(ctx context.Context, a BrokerAdmin) error {
			_, err := a.Publish(ctx, vhost, testExchange, Message{RoutingKey: "k"})
			return err
		}},
		{name: "DeleteQueue", call: func(ctx context.Context, a BrokerAdmin) error {
			return a.DeleteQueue(ctx, vhost, testQueue, true)
		}},
		{name: "DeleteExchange", call: func(ctx context.Context, a BrokerAdmin) error {
			return a.DeleteExchange(ctx, vhost, testExchange)
		}},
		{name: "DeletePolicy", call: func(ctx context.Context, a BrokerAdmin) error {
			return a.DeletePolicy(ctx, vhost, "p")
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
	assert.NoError(t, client.DeleteExchange(ctx, defaultVhost, testExchange))
	assert.NoError(t, client.DeletePolicy(ctx, defaultVhost, "p"))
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
		{"DeclareExchange", func(c *Client) error {
			return c.DeclareExchange(ctx, defaultVhost, "hold", "fanout")
		}, "PUT /api/exchanges/%2F/hold", map[string]any{"type": "fanout", "durable": true}},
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
		{"PutPolicy", func(c *Client) error {
			return c.PutPolicy(ctx, defaultVhost, "hold", Policy{Pattern: "^ilm$", ApplyTo: "exchanges", Priority: 100,
				Definition: map[string]any{"alternate-exchange": "hold"}})
		}, "PUT /api/policies/%2F/hold", map[string]any{"pattern": "^ilm$", "apply-to": "exchanges", "priority": float64(100),
			"definition": map[string]any{"alternate-exchange": "hold"}}},
		{"DropMessage", func(c *Client) error {
			return c.DropMessage(ctx, defaultVhost, testQueue)
		}, "POST /api/queues/%2F/core/get", map[string]any{"count": float64(1), "ackmode": "ack_requeue_false", "encoding": "base64"}},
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

// TestPeekMessage returns the head message with its route, nil for an empty queue, and refuses a
// payload it cannot carry over verbatim.
func TestPeekMessage(t *testing.T) {
	ctx := context.Background()
	client, seen := topologyServer(t, http.StatusOK, messageBody)
	m, err := client.PeekMessage(ctx, defaultVhost, testQueue)
	require.NoError(t, err)
	assert.Equal(t, &Message{Exchange: "ilm-proxy", RoutingKey: "proxymessage.p1",
		Properties: map[string]any{"headers": map[string]any{"a": "b"}}, Payload: "aGVsbG8="}, m)
	assert.Equal(t, map[string]any{"count": float64(1), "ackmode": "ack_requeue_true", "encoding": "base64"}, seen()[0].body)

	empty, _ := topologyServer(t, http.StatusOK, `[]`)
	m, err = empty.PeekMessage(ctx, defaultVhost, testQueue)
	require.NoError(t, err)
	assert.Nil(t, m)

	plain, _ := topologyServer(t, http.StatusOK, strings.ReplaceAll(messageBody, `"base64"`, `"string"`))
	_, err = plain.PeekMessage(ctx, defaultVhost, testQueue)
	assert.Error(t, err)
}

// TestPublish publishes base64 with the given route, maps the default exchange onto its path name,
// and reports whether the broker routed the message.
func TestPublish(t *testing.T) {
	ctx := context.Background()
	client, seen := topologyServer(t, http.StatusOK, routedBody)
	routed, err := client.Publish(ctx, defaultVhost, "", Message{RoutingKey: "core", Payload: "aGVsbG8="})
	require.NoError(t, err)
	assert.True(t, routed)
	assert.Equal(t, "POST /api/exchanges/%2F/amq.default/publish", seen()[0].line)
	assert.Equal(t, map[string]any{"properties": map[string]any{}, "routing_key": "core", "payload": "aGVsbG8=",
		"payload_encoding": "base64"}, seen()[0].body)

	dropped, _ := topologyServer(t, http.StatusOK, unroutedBody)
	routed, err = dropped.Publish(ctx, defaultVhost, "ilm", Message{RoutingKey: "nowhere"})
	require.NoError(t, err)
	assert.False(t, routed)

	silent, _ := topologyServer(t, http.StatusOK, `{}`)
	_, err = silent.Publish(ctx, defaultVhost, "ilm", Message{RoutingKey: "nowhere"})
	assert.Error(t, err, "an answer without the routed flag fails closed")
}
