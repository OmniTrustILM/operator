/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package rabbitmq

// topology.go holds the management API writes an in-place queue conversion needs: bindings and
// queues. Like the reads, every error is a leak-free *Error.

import (
	"context"
	"errors"
	"net/http"
)

// Operation labels for the topology writes.
const (
	opQueueBindings = "queue binding listing"
	opCreateBinding = "binding creation"
	opDeleteBinding = "binding deletion"
	opDeclareQueue  = "queue declaration"
	opDeleteQueue   = "queue deletion"
)

type queueBindingRepr struct {
	Source          string         `json:"source"`
	Destination     string         `json:"destination"`
	DestinationType string         `json:"destination_type"`
	RoutingKey      string         `json:"routing_key"`
	Arguments       map[string]any `json:"arguments"`
	PropertiesKey   string         `json:"properties_key"`
}

// QueueBindings implements BrokerAdmin: GET /api/queues/<vhost>/<queue>/bindings.
func (c *Client) QueueBindings(ctx context.Context, vhost, queue string) ([]Binding, error) {
	var reprs []queueBindingRepr
	if err := c.do(ctx, http.MethodGet, managementPath("queues", vhost, queue, "bindings"), opQueueBindings, &reprs); err != nil {
		return nil, err
	}
	bindings := make([]Binding, 0, len(reprs))
	for _, r := range reprs {
		if r.Destination == "" || r.DestinationType != destinationTypeQueue {
			return nil, incompleteErr(opQueueBindings)
		}
		bindings = append(bindings, Binding{
			Source: r.Source, Destination: r.Destination, RoutingKey: r.RoutingKey, Arguments: r.Arguments,
			PropertiesKey: r.PropertiesKey,
		})
	}
	return bindings, nil
}

// CreateBinding implements BrokerAdmin: POST /api/bindings/<vhost>/e/<source>/q/<destination>.
func (c *Client) CreateBinding(ctx context.Context, vhost string, b Binding) error {
	body := map[string]any{"routing_key": b.RoutingKey, "arguments": nonNil(b.Arguments)}
	return c.doWithBody(ctx, http.MethodPost, managementPath("bindings", vhost, "e", b.Source, "q", b.Destination),
		opCreateBinding, body, nil)
}

// DeleteBinding implements BrokerAdmin:
// DELETE /api/bindings/<vhost>/e/<source>/q/<destination>/<properties key>.
func (c *Client) DeleteBinding(ctx context.Context, vhost string, b Binding) error {
	path := managementPath("bindings", vhost, "e", b.Source, "q", b.Destination, b.PropertiesKey)
	return ignoreNotFound(c.do(ctx, http.MethodDelete, path, opDeleteBinding, nil))
}

// DeclareQueue implements BrokerAdmin: PUT /api/queues/<vhost>/<name>.
func (c *Client) DeclareQueue(ctx context.Context, vhost, name string, arguments map[string]any) error {
	body := map[string]any{"durable": true, "auto_delete": false, "arguments": nonNil(arguments)}
	return c.doWithBody(ctx, http.MethodPut, managementPath("queues", vhost, name), opDeclareQueue, body, nil)
}

// DeleteQueue implements BrokerAdmin: DELETE /api/queues/<vhost>/<name>, with if-empty=true when
// asked.
func (c *Client) DeleteQueue(ctx context.Context, vhost, name string, ifEmpty bool) error {
	path := managementPath("queues", vhost, name)
	if ifEmpty {
		path += "?if-empty=true"
	}
	return ignoreNotFound(c.do(ctx, http.MethodDelete, path, opDeleteQueue, nil))
}

// ignoreNotFound treats a 404 from a delete as success: the object is already gone.
func ignoreNotFound(err error) error {
	var bErr *Error
	if errors.As(err, &bErr) && bErr.StatusCode == http.StatusNotFound {
		return nil
	}
	return err
}

// nonNil returns an empty map for nil, so the broker receives {} rather than null.
func nonNil(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}
